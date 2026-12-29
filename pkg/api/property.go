//go:build enterprise

package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/config"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/db"
	dbgen "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/generated"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/puzzle"

	"github.com/jpillora/backoff"
)

const (
	maxPropertiesBatchSize    = 128
	createPropertiesHandlerID = "api-create-properties"
	deletePropertiesHandlerID = "api-delete-properties"
	updatePropertiesHandlerID = "api-update-properties"

	// asyncTaskScheduleBuffer is how far in the future a bulk task is
	// scheduled, leaving room for the immediate attempt to run first.
	asyncTaskScheduleBuffer = 5 * time.Minute
	// asyncTaskImmediateTimeout is the deadline for the immediate attempt
	// goroutine. It is intentionally shorter than asyncTaskScheduleBuffer so
	// the immediate attempt finishes (and writes its result) before the
	// worker becomes eligible to select the same task, preventing the
	// worker from racing on a task the immediate attempt is still running.
	asyncTaskImmediateTimeout = asyncTaskScheduleBuffer - 1*time.Minute
)

type asyncTaskCreateProperties struct {
	Properties []*apiCreatePropertyInput `json:"properties"`
	OrgID      int32                     `json:"org_id"`
	asyncTaskRequesterIP
}

type asyncTaskDeleteProperties struct {
	PropertyIDs  []int32 `json:"property_ids"`
	AllowedOrgID int32   `json:"allowed_org_id,omitempty"`
	asyncTaskRequesterIP
}

type asyncTaskUpdateProperties struct {
	AllowedOrgID int32                     `json:"allowed_org_id,omitempty"`
	Properties   []*apiUpdatePropertyInput `json:"properties"`
	asyncTaskRequesterIP
}

type asyncTaskRequesterIP struct {
	RequesterIP string `json:"requester_ip,omitempty"`
}

func newAsyncTaskRequesterIP(ctx context.Context) asyncTaskRequesterIP {
	if ip, ok := ctx.Value(common.RateLimitKeyContextKey).(netip.Addr); ok && ip.IsValid() {
		return asyncTaskRequesterIP{RequesterIP: ip.String()}
	}
	return asyncTaskRequesterIP{}
}

func fillAsyncTaskRequesterIP(ctx context.Context, ipStr string) context.Context {
	if len(ipStr) == 0 {
		return ctx
	}

	ip, err := netip.ParseAddr(ipStr)
	if err != nil {
		slog.DebugContext(ctx, "Ignoring invalid requester IP in async task", "ip", ipStr, common.ErrAttr(err))
		return ctx
	}

	return context.WithValue(ctx, common.RateLimitKeyContextKey, ip)
}

func (p *apiPropertySettings) Normalize() {
	p.Name = strings.TrimSpace(p.Name)
	switch dbgen.ChallengeType(p.Challenge) {
	case dbgen.ChallengeTypeBlake2b, dbgen.ChallengeTypeArgon2ID:
	default:
		p.Challenge = ""
	}

	const (
		minDifficultyLevel = int(common.DifficultyLevelSmall - common.DifficultyDelta)
		maxDifficultyLevel = int(common.MaxDifficultyLevel)
	)
	if p.Level != nil {
		v := max(minDifficultyLevel, min(maxDifficultyLevel, *p.Level))
		p.Level = &v
	}

	const (
		maxMaxReplayValue = 1_000_000
		minMaxReplayValue = 1
	)
	if p.MaxReplayCount != nil {
		v := max(minMaxReplayValue, min(*p.MaxReplayCount, maxMaxReplayValue))
		p.MaxReplayCount = &v
	}
	if p.EdgeTokenValiditySeconds != nil {
		seconds := max(0, min(*p.EdgeTokenValiditySeconds, int(maxEdgeTokenTTL/time.Second)))
		if index := db.EdgeTokenValidityIndex(time.Duration(seconds) * time.Second); index > 0 {
			seconds = int(puzzle.ValidityDurations[index-1].Seconds())
		}
		p.EdgeTokenValiditySeconds = &seconds
	}

	if p.Growth != nil {
		switch *p.Growth {
		case string(dbgen.DifficultyGrowthConstant),
			string(dbgen.DifficultyGrowthFast),
			string(dbgen.DifficultyGrowthMedium),
			string(dbgen.DifficultyGrowthSlow):
		default:
			v := string(dbgen.DifficultyGrowthMedium)
			p.Growth = &v
		}
	}

	if p.ValiditySeconds != nil {
		if *p.ValiditySeconds > 0 {
			validitySeconds := min(*p.ValiditySeconds, int(puzzle.MaxValidityPeriod/time.Second))
			validity := time.Duration(validitySeconds) * time.Second
			if index := db.EdgeTokenValidityIndex(validity); index > 0 {
				v := int(puzzle.ValidityDurations[index-1].Seconds())
				p.ValiditySeconds = &v
			}
		} else {
			const defaultValidityPeriod = 6 * time.Hour
			v := int(defaultValidityPeriod.Seconds())
			p.ValiditySeconds = &v
		}
	}
}

// applyCreateDefaults fills omitted (nil) settings with the values used when
// creating a new property. It is a no-op for fields the caller supplied so
// that explicit values keep their normalized form. This must be called after
// Normalize so that the update path can reuse Normalize without forcing
// defaults onto omitted fields.
func (p *apiPropertySettings) applyCreateDefaults() {
	if p.Level == nil {
		v := int(common.DifficultyLevelSmall - common.DifficultyDelta)
		p.Level = &v
	}
	if p.Growth == nil {
		v := string(dbgen.DifficultyGrowthMedium)
		p.Growth = &v
	}
	if p.ValiditySeconds == nil {
		v := int((6 * time.Hour).Seconds())
		p.ValiditySeconds = &v
	}
	if p.MaxReplayCount == nil {
		v := 1
		p.MaxReplayCount = &v
	}
	if p.AllowSubdomains == nil {
		v := false
		p.AllowSubdomains = &v
	}
	if p.AllowLocalhost == nil {
		v := false
		p.AllowLocalhost = &v
	}
}

func ptrIntOr(p *int, def int) int {
	if p != nil {
		return *p
	}
	return def
}

func ptrStringOr(p *string, def string) string {
	if p != nil {
		return *p
	}
	return def
}

func ptrBoolOr(p *bool, def bool) bool {
	if p != nil {
		return *p
	}
	return def
}

func (s *Server) canUseArgon2ID(ctx context.Context, userID, orgID *int32) bool {
	return config.Argon2IDMemoryBudgetKiB(ctx, s.Verifier.Argon2IDMemoryBudgetKey, int64(puzzle.Argon2IDMemoryKiB)) > 0 &&
		s.FeatureFlags.Enabled(ctx, common.FeatureArgon2ID, userID, orgID)
}

func (s *Server) readCreatePropertiesRequest(ctx context.Context, r *http.Request, userID, orgID int32) ([]*apiCreatePropertyInput, common.StatusCode, error) {
	if r.Header.Get(common.HeaderContentType) != common.ContentTypeJSON {
		return nil, 0, db.ErrInvalidInput
	}

	namesMap := make(map[string]struct{}, maxPropertiesBatchSize/2)

	// NOTE: by design those are (potentially) limited set (max first page) of org properties
	if properties, err := s.BusinessDB.Impl().GetCachedOrgProperties(ctx, orgID); err == nil {
		slog.DebugContext(ctx, "Fetched cached org properties", "count", len(properties))
		for _, property := range properties {
			namesMap[property.Name] = struct{}{}
		}
	}

	var inputs []*apiCreatePropertyInput
	decoder := json.NewDecoder(r.Body)

	if t, err := decoder.Token(); err != nil || t != json.Delim('[') {
		if err != io.EOF {
			slog.WarnContext(ctx, "Failed to parse new properties request: expected '['", common.ErrAttr(err))
		}
		return nil, 0, db.ErrInvalidInput
	}

	canUseArgon2ID := s.canUseArgon2ID(ctx, &userID, &orgID)
	canUseEmptyDomains := s.FeatureFlags.Enabled(ctx, common.FeatureEmptyDomains, &userID, &orgID)
	for decoder.More() {
		if len(inputs) >= maxPropertiesBatchSize {
			slog.WarnContext(ctx, "Too many properties in a batch", "count", len(inputs), "max", maxPropertiesBatchSize)
			return nil, common.StatusPropertiesTooManyError, nil
		}

		var input apiCreatePropertyInput
		if err := decoder.Decode(&input); err != nil {
			if err != io.EOF {
				slog.WarnContext(ctx, "Failed to parse new properties request", common.ErrAttr(err))
			}
			return nil, 0, db.ErrInvalidInput
		}

		ilog := slog.With("index", len(inputs), "domain", input.Domain, "name", input.Name)
		if !canUseArgon2ID && input.Challenge == string(dbgen.ChallengeTypeArgon2ID) {
			ilog.WarnContext(ctx, "Property challenge is not supported", "challenge", input.Challenge)
			return nil, common.StatusPropertyChallengeUnsupportedError, nil
		}

		name := strings.TrimSpace(input.Name)
		if _, ok := namesMap[name]; ok {
			ilog.WarnContext(ctx, "Property name duplicate found")
			return nil, common.StatusPropertyNameDuplicateError, nil
		}

		if nameStatus := s.BusinessDB.Impl().ValidatePropertyName(ctx, name, nil /*org*/); !nameStatus.Success() {
			ilog.WarnContext(ctx, "Property name failed validation", "reason", nameStatus.String())
			return nil, nameStatus, nil
		}

		namesMap[name] = struct{}{}

		domain := ""
		if len(input.Domain) > 0 {
			parsed, err := common.ParseDomainHost(input.Domain)
			if err != nil && !errors.Is(err, common.ErrEmptyDomain) {
				ilog.WarnContext(ctx, "Failed to parse domain name", common.ErrAttr(err))
				return nil, common.StatusPropertyDomainFormatError, nil
			}
			if err == nil {
				domain = parsed
				if common.IsLocalhost(domain) {
					ilog.WarnContext(ctx, "Property domain name is localhost")
					return nil, common.StatusPropertyDomainLocalhostError, nil
				}
				if common.IsIPAddress(domain) {
					ilog.WarnContext(ctx, "Property domain name is IP")
					return nil, common.StatusPropertyDomainIPAddrError, nil
				}
				ascii, ok := db.CanonicalPropertyDomain(ctx, domain)
				if !ok {
					return nil, common.StatusPropertyDomainNameInvalidError, nil
				}
				if common.IsLocalhost(ascii) {
					return nil, common.StatusPropertyDomainLocalhostError, nil
				}
				if common.IsIPAddress(ascii) {
					return nil, common.StatusPropertyDomainIPAddrError, nil
				}
				domain = db.PropertyDomainForStorage(domain)
			}
			// err == ErrEmptyDomain: a non-empty raw input parsed to empty;
			// leave domain == "" so the feature-flag gate below decides it.
		}

		if (len(domain) == 0) && !canUseEmptyDomains {
			ilog.WarnContext(ctx, "Property domain is empty")
			return nil, common.StatusPropertyDomainEmptyError, nil
		}

		input.Domain = domain
		inputs = append(inputs, &input)
	}

	if t, err := decoder.Token(); err != nil || t != json.Delim(']') {
		if err != io.EOF {
			slog.WarnContext(ctx, "Failed to parse new properties request: expected ']'", common.ErrAttr(err))
		}
		return nil, 0, db.ErrInvalidInput
	}

	if len(inputs) == 0 {
		slog.WarnContext(ctx, "Empty create properties list")
		return nil, 0, db.ErrInvalidInput
	}

	return inputs, common.StatusOK, nil
}

func (s *Server) postNewProperties(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	user, apiKey, err := s.requestUserEx(ctx, false /*read-only*/, false /*requiresSubscription*/)
	if err != nil {
		s.sendHTTPErrorResponse(err, w)
		return
	}

	org, level, err := s.requestOrg(user, r, false /*only owner*/, &apiKey.OrgID)
	if err != nil {
		if err == db.ErrInvalidInput {
			s.sendAPIErrorResponse(ctx, common.StatusOrgIDInvalidError, r, w)
		} else {
			s.sendHTTPErrorResponse(err, w)
		}
		return
	}

	// Invited users cannot create properties - must join the org first
	if level.Valid && level.AccessLevel == dbgen.AccessLevelInvited {
		slog.WarnContext(ctx, "User is only invited, not a member of this org", "orgID", org.ID, "userID", user.ID)
		s.sendHTTPErrorResponse(db.ErrPermissions, w)
		return
	}

	inputs, status, err := s.readCreatePropertiesRequest(ctx, r, user.ID, org.ID)
	if err != nil {
		s.sendHTTPErrorResponse(err, w)
		return
	}
	if status != common.StatusOK {
		s.sendAPIErrorResponse(ctx, status, r, w)
		return
	}

	owner, subscr, err := s.BusinessDB.Impl().RetrieveOrgOwnerWithSubscription(ctx, org, user, false /*skip cache*/)
	if err != nil {
		s.sendAPIErrorResponse(ctx, common.StatusFailure, r, w)
		return
	}

	// extra == (count - plan.limit()) so negative "extra" means we have left (-extra) space for new properties
	// if we have any allowance left, we will sort out the rest inside the background task
	if ok, extra, err := s.SubscriptionLimits.CheckPropertiesLimit(ctx, owner.ID, subscr); (err != nil) || !ok || (extra > 0) {
		slog.WarnContext(ctx, "User hit subscription limits", "count", len(inputs), "ok", ok, "extra", extra, common.ErrAttr(err))
		s.sendAPIErrorResponse(ctx, common.StatusSubscriptionPropertyLimitError, r, w)
		return
	}

	referenceID := db.UUIDToSecret(apiKey.ExternalID)
	request := &asyncTaskCreateProperties{
		Properties:           inputs,
		OrgID:                org.ID,
		asyncTaskRequesterIP: newAsyncTaskRequesterIP(ctx),
	}

	buffer := asyncTaskScheduleBuffer
	// we schedule it for later, making "room" for immediate attempt first
	scheduledAt := time.Now().UTC().Add(buffer)
	task, err := s.BusinessDB.Impl().CreateNewAsyncTask(ctx, request, createPropertiesHandlerID, user, scheduledAt, referenceID)
	if err != nil {
		s.sendAPIErrorResponse(ctx, common.StatusFailure, r, w)
		return
	}

	output := &apiAsyncTaskOutput{
		ID: db.UUIDToString(task.ID),
	}

	s.sendAPISuccessResponse(ctx, output, w)

	go func(bctx context.Context) {
		handlerCtx, cancel := context.WithTimeout(bctx, asyncTaskImmediateTimeout)
		defer cancel()
		if err := s.AsyncTasks.Execute(handlerCtx, task); err != nil {
			slog.ErrorContext(bctx, "Failed to execute async task", "taskID", output.ID, common.ErrAttr(err))
		}
	}(common.CopyTraceID(ctx, context.Background()))
}

func (s *Server) handleCreateProperties(ctx context.Context, task *dbgen.AsyncTask) ([]byte, error) {
	taskID := db.UUIDToString(task.ID)
	tlog := slog.With("taskID", taskID)

	tlog.DebugContext(ctx, "Processing create properties task")

	params := &asyncTaskCreateProperties{}
	if err := json.Unmarshal(task.Input, params); err != nil {

		tlog.ErrorContext(ctx, "Failed to unmarshal create properties async task input", common.ErrAttr(err))
		return nil, err
	}
	ctx = fillAsyncTaskRequesterIP(ctx, params.RequesterIP)

	user, err := s.BusinessDB.Impl().RetrieveUser(ctx, task.UserID.Int32)
	if err != nil {
		tlog.ErrorContext(ctx, "Failed to retrieve user", "userID", task.UserID.Int32, common.ErrAttr(err))
		return nil, err
	}

	results, err := s.doCreateProperties(ctx, tlog, user, params)
	if err != nil {
		tlog.ErrorContext(ctx, "Failed to create properties", common.ErrAttr(err))
		return nil, err
	}

	data, err := json.Marshal(results)
	if err != nil {
		tlog.ErrorContext(ctx, "Failed to serialize results", common.ErrAttr(err))
		data = nil
	}

	return data, nil
}

func addLimitResults(results []*operationResult, count int) []*operationResult {
	for len(results) < count {
		results = append(results, &operationResult{Code: common.StatusSubscriptionPropertyLimitError})
	}
	return results
}

func (s *Server) doCreateProperties(ctx context.Context, tlog *slog.Logger, user *dbgen.User, params *asyncTaskCreateProperties) ([]*operationResult, error) {
	org, _, err := s.BusinessDB.Impl().RetrieveUserOrganization(ctx, user, params.OrgID)
	if err != nil {
		tlog.ErrorContext(ctx, "Failed to retrieve org", common.ErrAttr(err))
		return nil, err
	}

	owner, subscr, err := s.BusinessDB.Impl().RetrieveOrgOwnerWithSubscription(ctx, org, user, true /*skip cache*/)
	if err != nil {
		tlog.ErrorContext(ctx, "Failed to retrieve org owner with subscription", common.ErrAttr(err))
		return nil, err
	}

	if ok, extra, err := s.SubscriptionLimits.CheckPropertiesLimit(ctx, owner.ID, subscr); (err != nil) || !ok || (len(params.Properties) > (-extra)) {
		if err != nil {
			tlog.ErrorContext(ctx, "Failed to check properties limits", common.ErrAttr(err))
			return nil, err
		}
		results := addLimitResults(make([]*operationResult, 0, len(params.Properties)), len(params.Properties))
		return results, nil
	}

	b := &backoff.Backoff{
		Min:    200 * time.Millisecond,
		Max:    1 * time.Second,
		Factor: 1.1,
		Jitter: true,
	}

	results := make([]*operationResult, 0, len(params.Properties))
	limitCheckIndex := 1
	canUseArgon2ID := s.canUseArgon2ID(ctx, &user.ID, &org.ID)
	canUseEmptyDomains := s.FeatureFlags.Enabled(ctx, common.FeatureEmptyDomains, &user.ID, &org.ID)
	isTrialing := s.Auth.PlanService.IsSubscriptionTrialing(subscr.Status)

	for i, property := range params.Properties {
		if i > 0 {
			select {
			case <-ctx.Done():
				return results, ctx.Err()
			case <-time.After(b.Duration()):
			}
		}

		// TODO: Create properties in batches instead of one by one
		// the only reason why it's not done is that it's not clear if this is a bottleneck right now AND
		// maybe it will not be the most popular API
		var status common.StatusCode
		if !canUseArgon2ID && property.Challenge == string(dbgen.ChallengeTypeArgon2ID) {
			tlog.WarnContext(ctx, "Property challenge is not supported", "index", i, "challenge", property.Challenge)
			status = common.StatusPropertyChallengeUnsupportedError
		} else if !canUseEmptyDomains && (len(property.Domain) == 0) {
			tlog.WarnContext(ctx, "Property domain is empty", "index", i)
			status = common.StatusPropertyDomainEmptyError
		} else {
			status = s.doCreateProperty(ctx, tlog.With("index", i), property, user, org, canUseEmptyDomains, isTrialing)
		}
		results = append(results, &operationResult{Code: status})

		// check user limits with a logarithmic step to make less DB round trips
		if i == limitCheckIndex {
			limitCheckIndex *= 2

			if ok, _, err := s.SubscriptionLimits.CheckPropertiesLimit(ctx, owner.ID, subscr); (err != nil) || !ok {
				tlog.WarnContext(ctx, "Skipping property creation due to subscription limit", "subscrID", subscr.ID)
				break
			}
		}
	}

	results = addLimitResults(results, len(params.Properties))

	return results, nil
}

func (s *Server) doCreateProperty(
	ctx context.Context,
	tlog *slog.Logger,
	property *apiCreatePropertyInput,
	user *dbgen.User,
	org *dbgen.Organization,
	canUseEmptyDomain, isTrialing bool,
) common.StatusCode {
	// this should have been filtered out when we validated user request
	// but we repeat this here because we save to DB _exact_ user request
	domain := ""
	if len(property.Domain) > 0 {
		var err error
		domain, err = common.ParseDomainHost(property.Domain)
		if err != nil && !errors.Is(err, common.ErrEmptyDomain) {
			tlog.WarnContext(ctx, "Failed to parse domain name", "domain", property.Domain, common.ErrAttr(err))
			return common.StatusPropertyDomainFormatError
		}
	}

	if (len(domain) == 0) && !canUseEmptyDomain {
		tlog.WarnContext(ctx, "Property domain is empty")
		return common.StatusPropertyDomainEmptyError
	}

	// NOTE: we do NOT validate property name "for real" (against other org properties) due to too many DB roundtrips.
	// This will be validated anyways during INSERT query below the only user impact is returning StatusFailure
	// instead of StatusPropertyNameDuplicateError

	property.Normalize()
	property.applyCreateDefaults()
	var edgeTTL time.Duration
	if property.EdgeTokenValiditySeconds != nil {
		edgeTTL = time.Duration(*property.EdgeTokenValiditySeconds) * time.Second
	}
	if err := s.EdgeTokens.ValidateLifetime(ctx, edgeTTL); err != nil {
		return common.StatusPropertyEdgeIntervalError
	}
	if err := s.EdgeTokens.ValidateProperty(ctx, domain, edgeTTL); err != nil {
		return common.StatusPropertyEdgeDomainError
	}
	if status := s.BusinessDB.Impl().ValidatePropertyDomain(ctx, domain, user.ID, org.ID, isTrialing); !status.Success() {
		return status
	}

	_, auditEvent, err := s.BusinessDB.Impl().CreateNewProperty(ctx, &dbgen.CreatePropertyParams{
		Name:                      property.Name,
		CreatorID:                 db.Int(user.ID),
		Domain:                    domain,
		Level:                     db.Int2(int16(*property.Level)),
		Growth:                    dbgen.DifficultyGrowth(*property.Growth),
		ValidityInterval:          time.Duration(*property.ValiditySeconds) * time.Second,
		EdgeTokenValidityInterval: edgeTTL,
		AllowSubdomains:           *property.AllowSubdomains,
		AllowLocalhost:            *property.AllowLocalhost,
		MaxReplayCount:            int32(*property.MaxReplayCount),
		Challenge:                 dbgen.NullChallengeType{ChallengeType: dbgen.ChallengeType(property.Challenge), Valid: property.Challenge != ""},
	}, org)
	if err != nil {
		tlog.ErrorContext(ctx, "Failed to create the property", common.ErrAttr(err))
		return common.StatusFailure
	}

	s.BusinessDB.AuditLog().RecordEvent(ctx, auditEvent, common.AuditLogSourceAPI)

	return common.StatusOK
}

func (s *Server) readDeletePropertiesRequest(ctx context.Context, r *http.Request) ([]int32, common.StatusCode, error) {
	if r.Header.Get(common.HeaderContentType) != common.ContentTypeJSON {
		return nil, 0, db.ErrInvalidInput
	}

	decoder := json.NewDecoder(r.Body)

	if t, err := decoder.Token(); err != nil || t != json.Delim('[') {
		if err != io.EOF {
			slog.WarnContext(ctx, "Failed to parse delete properties request: expected '['", common.ErrAttr(err))
		}
		return nil, 0, db.ErrInvalidInput
	}

	idsToDelete := make(map[int]struct{}, maxPropertiesBatchSize/2)
	var propertyIDs []int32

	for decoder.More() {
		if len(propertyIDs) >= maxPropertiesBatchSize {
			slog.WarnContext(ctx, "Too many properties in a batch", "count", len(propertyIDs), "max", maxPropertiesBatchSize)
			return nil, common.StatusPropertiesTooManyError, nil
		}

		var encID string
		if err := decoder.Decode(&encID); err != nil {
			if err != io.EOF {
				slog.WarnContext(ctx, "Failed to parse delete properties request", common.ErrAttr(err))
			}
			return nil, 0, db.ErrInvalidInput
		}

		id, err := s.IDHasher.Decrypt(encID)
		if err != nil {
			slog.WarnContext(ctx, "Failed to decode property ID", "id", encID, common.ErrAttr(err))
			return nil, 0, db.ErrInvalidInput
		}

		if _, ok := idsToDelete[id]; ok {
			slog.WarnContext(ctx, "Duplicate property ID found", "id", encID)
			continue
		}

		idsToDelete[id] = struct{}{}
		propertyIDs = append(propertyIDs, int32(id))
	}

	if t, err := decoder.Token(); err != nil || t != json.Delim(']') {
		if err != io.EOF {
			slog.WarnContext(ctx, "Failed to parse delete properties request: expected ']'", common.ErrAttr(err))
		}
		return nil, 0, db.ErrInvalidInput
	}

	if len(propertyIDs) == 0 {
		slog.WarnContext(ctx, "Empty delete properties list")
		return nil, 0, db.ErrInvalidInput
	}

	return propertyIDs, common.StatusOK, nil
}

func (s *Server) deleteProperties(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	user, apiKey, err := s.requestUserEx(ctx, false /*read-only*/, false /*requires subscription*/)
	if err != nil {
		s.sendHTTPErrorResponse(err, w)
		return
	}

	propertyIDs, status, err := s.readDeletePropertiesRequest(ctx, r)
	if err != nil {
		s.sendHTTPErrorResponse(err, w)
		return
	}
	if status != common.StatusOK {
		s.sendAPIErrorResponse(ctx, status, r, w)
		return
	}

	referenceID := db.UUIDToSecret(apiKey.ExternalID)
	request := &asyncTaskDeleteProperties{
		PropertyIDs:          propertyIDs,
		asyncTaskRequesterIP: newAsyncTaskRequesterIP(ctx),
	}

	if apiKey.OrgID.Valid {
		request.AllowedOrgID = apiKey.OrgID.Int32
	}

	buffer := asyncTaskScheduleBuffer
	// we schedule it for later, making "room" for immediate attempt first
	scheduledAt := time.Now().UTC().Add(buffer)
	task, err := s.BusinessDB.Impl().CreateNewAsyncTask(ctx, request, deletePropertiesHandlerID, user, scheduledAt, referenceID)
	if err != nil {
		s.sendAPIErrorResponse(ctx, common.StatusFailure, r, w)
		return
	}

	output := &apiAsyncTaskOutput{
		ID: db.UUIDToString(task.ID),
	}

	s.sendAPISuccessResponse(ctx, output, w)

	go func(bctx context.Context) {
		handlerCtx, cancel := context.WithTimeout(bctx, asyncTaskImmediateTimeout)
		defer cancel()
		if err := s.AsyncTasks.Execute(handlerCtx, task); err != nil {
			slog.ErrorContext(bctx, "Failed to execute async task", "taskID", output.ID, common.ErrAttr(err))
		}
	}(common.CopyTraceID(ctx, context.Background()))
}

func (s *Server) handleDeleteProperties(ctx context.Context, task *dbgen.AsyncTask) ([]byte, error) {
	taskID := db.UUIDToString(task.ID)
	tlog := slog.With("taskID", taskID)

	tlog.DebugContext(ctx, "Processing delete properties task")

	params := &asyncTaskDeleteProperties{}
	if err := json.Unmarshal(task.Input, params); err != nil {
		tlog.ErrorContext(ctx, "Failed to unmarshal delete properties async task input", common.ErrAttr(err))
		return nil, err
	}
	ctx = fillAsyncTaskRequesterIP(ctx, params.RequesterIP)

	user, err := s.BusinessDB.Impl().RetrieveUser(ctx, task.UserID.Int32)
	if err != nil {
		tlog.ErrorContext(ctx, "Failed to retrieve user", "userID", task.UserID.Int32, common.ErrAttr(err))
		return nil, err
	}

	results, err := s.doDeleteProperties(ctx, tlog, user, params)
	if err != nil {
		tlog.ErrorContext(ctx, "Failed to delete properties", common.ErrAttr(err))
		return nil, err
	}

	data, err := json.Marshal(results)
	if err != nil {
		tlog.ErrorContext(ctx, "Failed to serialize results", common.ErrAttr(err))
		data = nil
	}

	return data, nil
}

func (s *Server) doDeleteProperties(ctx context.Context, tlog *slog.Logger, user *dbgen.User, params *asyncTaskDeleteProperties) ([]*operationResult, error) {
	var org *dbgen.Organization
	var violationSet map[int32]struct{}
	var idsToProcess []int32

	if params.AllowedOrgID != 0 {
		slog.DebugContext(ctx, "Delete task is scoped for org", "orgID", params.AllowedOrgID)
		var err error
		var level dbgen.NullAccessLevel
		if org, level, err = s.BusinessDB.Impl().RetrieveUserOrganization(ctx, user, params.AllowedOrgID); err != nil {
			return nil, err
		}
		if level.Valid && level.AccessLevel == dbgen.AccessLevelInvited {
			tlog.WarnContext(ctx, "User is only invited, not a member of this org", "orgID", params.AllowedOrgID, "userID", user.ID)
			return nil, db.ErrPermissions
		}
		idsToProcess = params.PropertyIDs
	} else {
		var err error
		violationSet, err = s.BusinessDB.Impl().RetrievePropertyAccessViolations(ctx, params.PropertyIDs, user)
		if err != nil {
			return nil, err
		}
		if len(violationSet) > 0 {
			tlog.WarnContext(ctx, "Property edit violations detected", "count", len(violationSet))
			for _, id := range params.PropertyIDs {
				if _, ok := violationSet[id]; !ok {
					idsToProcess = append(idsToProcess, id)
				}
			}
		} else {
			idsToProcess = params.PropertyIDs
		}
	}

	deletedIDs, auditEvents, err := s.BusinessDB.Impl().SoftDeleteProperties(ctx, idsToProcess, user, org)
	if err != nil {
		tlog.ErrorContext(ctx, "Failed to soft delete properties", common.ErrAttr(err))
		return nil, err
	}

	s.BusinessDB.AuditLog().RecordEvents(ctx, auditEvents, common.AuditLogSourceAPI)

	results := make([]*operationResult, 0, len(params.PropertyIDs))

	for i, propertyID := range params.PropertyIDs {
		result := &operationResult{Code: common.StatusOK}
		if _, ok := deletedIDs[propertyID]; !ok {
			tlog.WarnContext(ctx, "Property was not deleted", "index", i, "propertyID", propertyID)
			if _, ok := violationSet[propertyID]; ok {
				result.Code = common.StatusPropertyPermissionsError
			} else {
				result.Code = common.StatusFailure
			}
		}
		results = append(results, result)
	}

	return results, nil
}

func (s *Server) readUpdatePropertiesRequest(ctx context.Context, r *http.Request, userID int32, orgID *int32) ([]*apiUpdatePropertyInput, common.StatusCode, error) {
	if r.Header.Get(common.HeaderContentType) != common.ContentTypeJSON {
		return nil, 0, db.ErrInvalidInput
	}

	decoder := json.NewDecoder(r.Body)

	if t, err := decoder.Token(); err != nil || t != json.Delim('[') {
		if err != io.EOF {
			slog.WarnContext(ctx, "Failed to parse update properties request: expected '['", common.ErrAttr(err))
		}
		return nil, 0, db.ErrInvalidInput
	}

	var inputs []*apiUpdatePropertyInput
	idsMap := make(map[string]struct{}, maxPropertiesBatchSize/2)
	nameMap := make(map[string]struct{}, maxPropertiesBatchSize/2)
	canUseArgon2ID := s.canUseArgon2ID(ctx, &userID, orgID)

	for decoder.More() {
		if len(inputs) >= maxPropertiesBatchSize {
			slog.WarnContext(ctx, "Too many properties in a batch", "count", len(inputs), "max", maxPropertiesBatchSize)
			return nil, common.StatusPropertiesTooManyError, nil
		}

		var input apiUpdatePropertyInput
		if err := decoder.Decode(&input); err != nil {
			if err != io.EOF {
				slog.WarnContext(ctx, "Failed to parse update properties request", common.ErrAttr(err))
			}
			return nil, 0, db.ErrInvalidInput
		}

		ilog := slog.With("index", len(inputs), "id", input.ID, "name", input.Name)
		if !canUseArgon2ID && input.Challenge == string(dbgen.ChallengeTypeArgon2ID) {
			ilog.WarnContext(ctx, "Property challenge is not supported", "challenge", input.Challenge)
			return nil, common.StatusPropertyChallengeUnsupportedError, nil
		}

		if len(input.ID) == 0 {
			ilog.WarnContext(ctx, "Property ID is empty")
			return nil, common.StatusPropertyIDEmptyError, nil
		}

		if _, err := s.IDHasher.Decrypt(input.ID); err != nil {
			ilog.WarnContext(ctx, "Failed to decrypt property ID", "id", input.ID, common.ErrAttr(err))
			return nil, common.StatusPropertyIDInvalidError, nil
		}

		if _, ok := idsMap[input.ID]; ok {
			ilog.WarnContext(ctx, "Property ID duplicate found")
			return nil, common.StatusPropertyIDDuplicateError, nil
		}

		idsMap[input.ID] = struct{}{}

		name := strings.TrimSpace(input.Name)
		if _, ok := nameMap[name]; ok {
			ilog.WarnContext(ctx, "Property name duplicate found")
			return nil, common.StatusPropertyNameDuplicateError, nil
		}

		if nameStatus := s.BusinessDB.Impl().ValidatePropertyName(ctx, name, nil /*org*/); !nameStatus.Success() {
			ilog.WarnContext(ctx, "Property name failed validation", "reason", nameStatus.String())
			return nil, nameStatus, nil
		}

		nameMap[name] = struct{}{}

		inputs = append(inputs, &input)
	}

	if t, err := decoder.Token(); err != nil || t != json.Delim(']') {
		if err != io.EOF {
			slog.WarnContext(ctx, "Failed to parse update properties request: expected ']'", common.ErrAttr(err))
		}
		return nil, 0, db.ErrInvalidInput
	}

	if len(inputs) == 0 {
		slog.WarnContext(ctx, "Empty update properties list")
		return nil, 0, db.ErrInvalidInput
	}

	return inputs, common.StatusOK, nil
}

func (s *Server) updateProperties(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	user, apiKey, err := s.requestUserEx(ctx, false /*read-only*/, false /*requires subscription*/)
	if err != nil {
		s.sendHTTPErrorResponse(err, w)
		return
	}

	var orgID *int32
	if apiKey.OrgID.Valid {
		orgID = &apiKey.OrgID.Int32
	}
	inputs, status, err := s.readUpdatePropertiesRequest(ctx, r, user.ID, orgID)
	if err != nil {
		s.sendHTTPErrorResponse(err, w)
		return
	}
	if status != common.StatusOK {
		s.sendAPIErrorResponse(ctx, status, r, w)
		return
	}

	referenceID := db.UUIDToSecret(apiKey.ExternalID)
	request := &asyncTaskUpdateProperties{
		Properties:           inputs,
		asyncTaskRequesterIP: newAsyncTaskRequesterIP(ctx),
	}

	if apiKey.OrgID.Valid {
		request.AllowedOrgID = apiKey.OrgID.Int32
	}

	buffer := asyncTaskScheduleBuffer
	// we schedule it for later, making "room" for immediate attempt first
	scheduledAt := time.Now().UTC().Add(buffer)
	task, err := s.BusinessDB.Impl().CreateNewAsyncTask(ctx, request, updatePropertiesHandlerID, user, scheduledAt, referenceID)
	if err != nil {
		s.sendAPIErrorResponse(ctx, common.StatusFailure, r, w)
		return
	}

	output := &apiAsyncTaskOutput{
		ID: db.UUIDToString(task.ID),
	}

	s.sendAPISuccessResponse(ctx, output, w)

	go func(bctx context.Context) {
		handlerCtx, cancel := context.WithTimeout(bctx, asyncTaskImmediateTimeout)
		defer cancel()
		if err := s.AsyncTasks.Execute(handlerCtx, task); err != nil {
			slog.ErrorContext(bctx, "Failed to execute async task", "taskID", output.ID, common.ErrAttr(err))
		}
	}(common.CopyTraceID(ctx, context.Background()))
}

func (s *Server) handleUpdateProperties(ctx context.Context, task *dbgen.AsyncTask) ([]byte, error) {
	taskID := db.UUIDToString(task.ID)
	tlog := slog.With("taskID", taskID)

	tlog.DebugContext(ctx, "Processing update properties task")

	params := &asyncTaskUpdateProperties{}
	if err := json.Unmarshal(task.Input, params); err != nil {
		tlog.ErrorContext(ctx, "Failed to unmarshal update properties async task input", common.ErrAttr(err))
		return nil, err
	}
	ctx = fillAsyncTaskRequesterIP(ctx, params.RequesterIP)

	user, err := s.BusinessDB.Impl().RetrieveUser(ctx, task.UserID.Int32)
	if err != nil {
		tlog.ErrorContext(ctx, "Failed to retrieve user", "userID", task.UserID.Int32, common.ErrAttr(err))
		return nil, err
	}

	results, err := s.doUpdateProperties(ctx, tlog, user, params)
	if err != nil {
		tlog.ErrorContext(ctx, "Failed to update properties", common.ErrAttr(err))
		return nil, err
	}

	data, err := json.Marshal(results)
	if err != nil {
		tlog.ErrorContext(ctx, "Failed to serialize results", common.ErrAttr(err))
		data = nil
	}

	return data, nil
}

func (s *Server) doUpdateProperties(ctx context.Context, tlog *slog.Logger, user *dbgen.User, params *asyncTaskUpdateProperties) ([]*operationResult, error) {
	b := &backoff.Backoff{
		Min:    200 * time.Millisecond,
		Max:    1 * time.Second,
		Factor: 1.1,
		Jitter: true,
	}

	results := make([]*operationResult, 0, len(params.Properties))

	var org *dbgen.Organization
	var violationSet map[int32]struct{}

	if params.AllowedOrgID != 0 {
		slog.DebugContext(ctx, "Update task is scoped for org", "orgID", params.AllowedOrgID)
		var err error
		var level dbgen.NullAccessLevel
		if org, level, err = s.BusinessDB.Impl().RetrieveUserOrganization(ctx, user, params.AllowedOrgID); err != nil {
			return nil, err
		}
		if level.Valid && level.AccessLevel == dbgen.AccessLevelInvited {
			tlog.WarnContext(ctx, "User is only invited, not a member of this org", "orgID", params.AllowedOrgID, "userID", user.ID)
			return nil, db.ErrPermissions
		}
	} else {
		var propertyIDs []int32
		for _, property := range params.Properties {
			propertyID, err := s.IDHasher.Decrypt(property.ID)
			if err != nil {
				continue // handled per property below
			}
			propertyIDs = append(propertyIDs, int32(propertyID))
		}
		if len(propertyIDs) > 0 {
			var err error
			violationSet, err = s.BusinessDB.Impl().RetrievePropertyAccessViolations(ctx, propertyIDs, user)
			if err != nil {
				return nil, err
			}
		}
	}

	var orgID *int32
	if org != nil {
		orgID = &org.ID
	}
	canUseArgon2ID := s.canUseArgon2ID(ctx, &user.ID, orgID)
	for i, property := range params.Properties {
		if i > 0 {
			select {
			case <-ctx.Done():
				return results, ctx.Err()
			case <-time.After(b.Duration()):
			}
		}

		if violationSet != nil {
			propertyID, err := s.IDHasher.Decrypt(property.ID)
			if err == nil {
				if _, ok := violationSet[int32(propertyID)]; ok {
					results = append(results, &operationResult{Code: common.StatusPropertyPermissionsError})
					continue
				}
			}
		}

		if !canUseArgon2ID && property.Challenge == string(dbgen.ChallengeTypeArgon2ID) {
			tlog.WarnContext(ctx, "Property challenge is not supported", "index", i, "challenge", property.Challenge)
			results = append(results, &operationResult{Code: common.StatusPropertyChallengeUnsupportedError})
			continue
		}

		status := s.doUpdateProperty(ctx, tlog.With("index", i), property, user, org)
		results = append(results, &operationResult{Code: status})
	}

	return results, nil
}

func (s *Server) doUpdateProperty(ctx context.Context, tlog *slog.Logger, propertyInput *apiUpdatePropertyInput, user *dbgen.User, org *dbgen.Organization) common.StatusCode {
	propertyID, err := s.IDHasher.Decrypt(propertyInput.ID)
	if err != nil {
		tlog.WarnContext(ctx, "Failed to decrypt property ID", "id", propertyInput.ID, common.ErrAttr(err))
		return common.StatusPropertyIDInvalidError
	}

	propertyInput.Normalize()
	var edgeTTL time.Duration
	if propertyInput.EdgeTokenValiditySeconds != nil {
		edgeTTL = time.Duration(*propertyInput.EdgeTokenValiditySeconds) * time.Second
	}
	if err := s.EdgeTokens.ValidateLifetime(ctx, edgeTTL); err != nil {
		return common.StatusPropertyEdgeIntervalError
	}
	if edgeTTL > 0 {
		if property, err := s.BusinessDB.Impl().GetCachedPropertyByID(ctx, int32(propertyID)); err == nil {
			if err := s.EdgeTokens.ValidateProperty(ctx, property.Domain, edgeTTL); err != nil {
				slog.ErrorContext(ctx, "Failed to validate property", "propID", property.ID, "domain", property.Domain, "ttl", edgeTTL, common.ErrAttr(err))
				return common.StatusPropertyEdgeDomainError
			}
		}
	}
	// TODO: Validate the existing property domain before enabling edge tokens on update.

	params := &dbgen.UpdatePropertyParams{
		ID:                        int32(propertyID),
		Name:                      propertyInput.Name,
		Level:                     db.Int2(int16(ptrIntOr(propertyInput.Level, int(common.DifficultyLevelSmall-common.DifficultyDelta)))),
		PreserveLevel:             propertyInput.Level == nil,
		Growth:                    dbgen.DifficultyGrowth(ptrStringOr(propertyInput.Growth, string(dbgen.DifficultyGrowthMedium))),
		PreserveGrowth:            propertyInput.Growth == nil,
		ValidityInterval:          time.Duration(ptrIntOr(propertyInput.ValiditySeconds, int((6*time.Hour).Seconds()))) * time.Second,
		PreserveValidityInterval:  propertyInput.ValiditySeconds == nil,
		EdgeTokenValidityInterval: edgeTTL,
		PreserveEdgeTokenValidity: propertyInput.EdgeTokenValiditySeconds == nil,
		AllowSubdomains:           ptrBoolOr(propertyInput.AllowSubdomains, false),
		PreserveAllowSubdomains:   propertyInput.AllowSubdomains == nil,
		AllowLocalhost:            ptrBoolOr(propertyInput.AllowLocalhost, false),
		PreserveAllowLocalhost:    propertyInput.AllowLocalhost == nil,
		MaxReplayCount:            int32(ptrIntOr(propertyInput.MaxReplayCount, 1)),
		PreserveMaxReplayCount:    propertyInput.MaxReplayCount == nil,
		Challenge:                 dbgen.NullChallengeType{ChallengeType: dbgen.ChallengeType(propertyInput.Challenge), Valid: propertyInput.Challenge != ""},
	}

	_, auditEvent, err := s.BusinessDB.Impl().UpdateProperty(ctx, org, user, params)
	if err != nil {
		if err == db.ErrPermissions {
			return common.StatusOrgPermissionsError
		}
		tlog.ErrorContext(ctx, "Failed to update the property", common.ErrAttr(err))
		return common.StatusFailure
	}

	s.BusinessDB.AuditLog().RecordEvent(ctx, auditEvent, common.AuditLogSourceAPI)

	return common.StatusOK
}

func propertyToApiOrgProperty(property *dbgen.Property, hasher common.IdentifierHasher) *apiOrgPropertyOutput {
	return &apiOrgPropertyOutput{
		ID:      hasher.Encrypt(int(property.ID)),
		Name:    property.Name,
		Sitekey: db.UUIDToSiteKey(property.ExternalID),
	}
}

func propertiesToApiOrgProperties(properties []*dbgen.Property, hasher common.IdentifierHasher) []*apiOrgPropertyOutput {
	result := make([]*apiOrgPropertyOutput, 0, len(properties))
	for _, property := range properties {
		result = append(result, propertyToApiOrgProperty(property, hasher))
	}
	return result
}

func (s *Server) getOrgProperties(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	user, apiKey, err := s.requestUser(ctx, true /*read-only*/)
	if err != nil {
		s.sendHTTPErrorResponse(err, w)
		return
	}

	org, _, err := s.requestOrg(user, r, true /*only owner*/, &apiKey.OrgID)
	if err != nil {
		if err == db.ErrInvalidInput {
			s.sendAPIErrorResponse(ctx, common.StatusOrgIDInvalidError, r, w)
		} else {
			s.sendHTTPErrorResponse(err, w)
		}
		return
	}

	pageParam := r.URL.Query().Get(common.ParamPage)
	page := 0
	if len(pageParam) > 0 {
		if page, err = strconv.Atoi(pageParam); err != nil {
			slog.ErrorContext(ctx, "Failed to convert page parameter", "page", pageParam, common.ErrAttr(err))
			page = 0
		}
		if page < 0 {
			s.sendHTTPErrorResponse(db.ErrInvalidInput, w)
			return
		}
	}

	perPageParam := r.URL.Query().Get(common.ParamPerPage)
	perPage := db.MaxOrgPropertiesPageSize
	if len(perPageParam) > 0 {
		if perPage, err = strconv.Atoi(perPageParam); err != nil {
			slog.ErrorContext(ctx, "Failed to convert per_page parameter", "perPage", perPageParam, common.ErrAttr(err))
			perPage = 0
		}
		if perPage <= 0 {
			s.sendHTTPErrorResponse(db.ErrInvalidInput, w)
			return
		}
	}

	validatedPerPage := min(db.MaxOrgPropertiesPageSize, max(perPage, 0))
	if page > math.MaxInt/validatedPerPage {
		s.sendHTTPErrorResponse(db.ErrInvalidInput, w)
		return
	}

	offset := page * validatedPerPage
	if offset > math.MaxInt32 {
		s.sendHTTPErrorResponse(db.ErrInvalidInput, w)
		return
	}

	sort := db.ParseOrgPropertiesSort(r.URL.Query().Get(common.ParamSort))

	// NOTE: we might need to add more things to etag like org.updated_at later
	etag := common.GenerateETag(strconv.Itoa(int(user.ID)), strconv.Itoa(int(org.ID)),
		strconv.Itoa(offset), strconv.Itoa(validatedPerPage), string(sort))
	if etagHeader := r.Header.Get(common.HeaderIfNoneMatch); len(etagHeader) > 0 && (etagHeader == etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	properties, hasMore, err := s.BusinessDB.Impl().RetrieveOrgProperties(ctx, org, sort, offset, validatedPerPage)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to retrieve org properties", common.ErrAttr(err))
		s.sendHTTPErrorResponse(err, w)
		return
	}

	slog.DebugContext(ctx, "Retrieved org properties", "sort", sort, "count", len(properties), "more", hasMore, "page", page, "perPage", validatedPerPage)

	response := &APIResponse{
		Data: propertiesToApiOrgProperties(properties, s.IDHasher),
		Pagination: &Pagination{
			Page:    page,
			PerPage: validatedPerPage,
			HasMore: hasMore,
		},
	}
	cacheHeaders := map[string][]string{
		common.HeaderETag:         []string{etag},
		common.HeaderCacheControl: common.PrivateCacheControl15s,
	}
	s.sendAPISuccessResponseEx(ctx, response, w, cacheHeaders)
}

func (s *Server) requestReadableProperty(w http.ResponseWriter, r *http.Request) *dbgen.Property {
	org := s.requestReadableOrg(w, r)
	if org == nil {
		return nil
	}

	property, err := s.requestProperty(org, r)
	if err != nil {
		if (err == db.ErrSoftDeleted) || (err == db.ErrInvalidInput) || (err == db.ErrDisabled) ||
			(err == db.ErrNegativeCacheHit) || (err == db.ErrRecordNotFound) {
			s.sendAPIErrorResponse(r.Context(), common.StatusPropertyIDInvalidError, r, w)
		} else {
			s.sendHTTPErrorResponse(err, w)
		}
		return nil
	}
	return property
}

func (s *Server) getOrgProperty(w http.ResponseWriter, r *http.Request) {
	property := s.requestReadableProperty(w, r)
	if property == nil {
		return
	}

	data := &apiPropertyOutput{
		ID:                       s.IDHasher.Encrypt(int(property.ID)),
		Name:                     property.Name,
		Challenge:                string(property.Challenge),
		Domain:                   property.Domain,
		Sitekey:                  db.UUIDToSiteKey(property.ExternalID),
		Level:                    int(property.Level.Int16),
		Growth:                   string(property.Growth),
		ValiditySeconds:          int(property.ValidityInterval.Seconds()),
		EdgeTokenValiditySeconds: int(property.EdgeTokenValidityInterval.Seconds()),
		AllowSubdomains:          property.AllowSubdomains,
		AllowLocalhost:           property.AllowLocalhost,
		MaxReplayCount:           int(property.MaxReplayCount),
	}

	s.sendAPISuccessResponse(r.Context(), data, w)
}

func (s *Server) getPropertyStats(w http.ResponseWriter, r *http.Request) {
	property := s.requestReadableProperty(w, r)
	if property == nil {
		return
	}
	period, ok := common.PeriodFromPath(r)
	if !ok {
		s.sendHTTPErrorResponse(db.ErrInvalidInput, w)
		return
	}

	ctx := r.Context()
	stats, err := s.TimeSeries.RetrievePropertyStatsByPeriod(ctx, property.OrgID.Int32, property.ID, period)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to retrieve property stats", "propertyID", property.ID, common.ErrAttr(err))
		s.sendHTTPErrorResponse(err, w)
		return
	}

	if !common.HasPropertyStatsData(stats) {
		stats = nil
	}
	data := apiPropertyStatsOutput{
		Requested: make([]apiStatsPoint, len(stats)),
		Verified:  make([]apiStatsPoint, len(stats)),
		Failed:    make([]apiStatsPoint, len(stats)),
	}
	for i, point := range stats {
		timestamp := point.Timestamp.UTC().Format(time.RFC3339)
		data.Requested[i] = apiStatsPoint{timestamp: point.RequestsCount}
		data.Verified[i] = apiStatsPoint{timestamp: point.VerifiesCount}
		data.Failed[i] = apiStatsPoint{timestamp: point.FailedVerifiesCount}
	}
	s.sendAPISuccessResponseEx(ctx, &APIResponse{Data: data}, w, common.NoCacheHeaders)
}

func (s *Server) getPropertyRequesterStats(w http.ResponseWriter, r *http.Request) {
	property := s.requestReadableProperty(w, r)
	if property == nil {
		return
	}
	period, ok := common.PeriodFromPath(r)
	if !ok {
		s.sendHTTPErrorResponse(db.ErrInvalidInput, w)
		return
	}

	ctx := r.Context()
	rows, err := s.TimeSeries.RetrievePropertyRequesterStats(ctx, property.OrgOwnerID.Int32, property.OrgID.Int32, property.ID, period)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to retrieve property requester stats", "propertyID", property.ID, common.ErrAttr(err))
		s.sendHTTPErrorResponse(err, w)
		return
	}

	if rows == nil {
		rows = []common.RequesterStat{}
	}
	clients, networks := common.RequesterGroupCounts(rows)
	data := apiPropertyRequesterStatsOutput{
		Requesters:     rows,
		UniqueClients:  clients,
		UniqueNetworks: networks,
	}
	s.sendAPISuccessResponseEx(ctx, &APIResponse{Data: data}, w, common.NoCacheHeaders)
}
