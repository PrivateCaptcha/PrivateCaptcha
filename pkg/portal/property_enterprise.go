//go:build enterprise

package portal

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/db"
	dbgen "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/generated"
)

func (s *Server) moveProperty(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	err := r.ParseForm()
	if err != nil {
		slog.ErrorContext(ctx, "Failed to read request body", common.ErrAttr(err))
		s.RedirectError(http.StatusBadRequest, w, r)
		return
	}

	newOrgParam := strings.TrimSpace(r.FormValue(common.ParamOrg))
	newOrgID, err := s.IDHasher.Decrypt(newOrgParam)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to parse new org ID", "value", newOrgParam, common.ErrAttr(err))
		s.RedirectError(http.StatusBadRequest, w, r)
		return
	}

	user, err := s.SessionUser(ctx, s.Session(w, r))
	if err != nil {
		s.RedirectError(http.StatusUnauthorized, w, r)
		return
	}

	org, level, err := s.Org(user, r)
	if err != nil {
		s.RedirectError(http.StatusInternalServerError, w, r)
		return
	}

	if level.Valid && level.AccessLevel == dbgen.AccessLevelInvited {
		slog.WarnContext(ctx, "User is only invited, not a member of this org", "orgID", org.ID, "userID", user.ID)
		w.WriteHeader(http.StatusForbidden)
		return
	}

	if org.ID == int32(newOrgID) {
		// this shouldn't happen as we don't expose such option in FE
		slog.ErrorContext(ctx, "Attempt to move property to the same org", "orgID", newOrgID)
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	property, err := s.Property(org, r)
	if err != nil {
		s.RedirectError(http.StatusBadRequest, w, r)
		return
	}

	// we can only move properties that we created
	canMove := (user.ID == property.CreatorID.Int32) || (user.ID == property.OrgOwnerID.Int32)
	if !canMove {
		slog.ErrorContext(ctx, "Not enough permissions to move property", "userID", user.ID,
			"orgUserID", org.UserID.Int32, "propertyUserID", property.CreatorID.Int32)
		w.WriteHeader(http.StatusForbidden)
		return
	}

	orgs, err := s.Store.Impl().RetrieveUserOrganizations(ctx, user.ID)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to retrieve user orgs", common.ErrAttr(err))
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	idx := slices.IndexFunc(orgs, func(o *dbgen.GetUserOrganizationsRow) bool {
		return (o.Organization.ID == int32(newOrgID)) && (o.Level == dbgen.AccessLevelOwner)
	})
	if idx == -1 {
		slog.ErrorContext(ctx, "Org is not found in user owned orgs", "orgID", newOrgID, "userID", user.ID)
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	// TODO: Show user success message after property is moved to new org
	// can put it in the session
	if updatedProperty, auditEvent, err := s.Store.Impl().MoveProperty(ctx, user, property, orgs[idx]); err == nil {
		propertyDashboardURL := s.PartsURL(common.OrgEndpoint, s.IDHasher.Encrypt(int(updatedProperty.OrgID.Int32)), common.PropertyEndpoint, s.IDHasher.Encrypt(int(updatedProperty.ID)))
		common.Redirect(propertyDashboardURL, http.StatusOK, w, r)
		s.Store.AuditLog().RecordEvent(ctx, auditEvent, common.AuditLogSourcePortal)
	} else if errors.Is(err, db.ErrPropertyAttachedToForm) {
		slog.WarnContext(ctx, "Move property blocked: attached to form", "propID", property.ID)
		w.WriteHeader(http.StatusConflict)
	} else {
		slog.ErrorContext(ctx, "Failed to move property", "propID", property.ID, common.ErrAttr(err))
		w.WriteHeader(http.StatusInternalServerError)
	}
}

func (s *Server) getPropertyAuditLogs(w http.ResponseWriter, r *http.Request) (*propertyAuditLogsRenderContext, *common.AuditLogEvent, error) {
	dashboardCtx, property, err := s.getOrgProperty(w, r)
	if err != nil {
		return nil, nil, err
	}

	ctx := r.Context()

	user, err := s.SessionUser(ctx, s.Session(w, r))
	if err != nil {
		return nil, nil, err
	}

	renderCtx := &propertyAuditLogsRenderContext{
		propertyDashboardRenderContext: *dashboardCtx,
		AuditLogsRenderContext: AuditLogsRenderContext{
			AuditLogs: []*UserAuditLog{},
			SeeMore:   true,
		},
		CanView: (property.CreatorID.Int32 == user.ID) || (property.OrgOwnerID.Int32 == user.ID),
	}

	renderCtx.Tab = propertyAuditLogsTabIndex

	if !renderCtx.CanView {
		renderCtx.WarningMessage = "You do not have permissions to view audit logs of this property."
		return renderCtx, nil, nil
	}

	auditEvent := newAccessAuditLogEvent(user, db.TableNameProperties, int64(property.ID), property.Name, common.AuditLogsEndpoint)

	const maxPropertyAuditLogs = 5
	logs, err := s.Store.Impl().RetrievePropertyAuditLogs(ctx, property, maxPropertyAuditLogs)
	if err != nil {
		renderCtx.ErrorMessage = "Failed to retrieve property audit logs. Please try again later."
		return renderCtx, auditEvent, nil
	}
	renderCtx.AuditLogs = s.newPropertyAuditLogs(ctx, user, logs)
	renderCtx.PerPage = perPageEventLogs
	renderCtx.Count = len(renderCtx.AuditLogs)
	renderCtx.Page = 0

	return renderCtx, auditEvent, nil
}

func (s *Server) CreatePropertyRulesContext(w http.ResponseWriter, r *http.Request) (*PropertyRulesRenderContext, *common.AuditLogEvent, error) {
	dashboardCtx, property, err := s.getOrgProperty(w, r)
	if err != nil {
		return nil, nil, err
	}

	ctx := r.Context()
	user, err := s.SessionUser(ctx, s.Session(w, r))
	if err != nil {
		return nil, nil, err
	}

	org, level, err := s.Org(user, r)
	if err != nil {
		return nil, nil, err
	}

	if level.Valid && level.AccessLevel == dbgen.AccessLevelInvited {
		slog.WarnContext(ctx, "User is only invited, not a member of this org", "orgID", org.ID, "userID", user.ID)
		return nil, nil, db.ErrPermissions
	}

	renderCtx := &PropertyRulesRenderContext{
		propertyDashboardRenderContext: *dashboardCtx,
		rulesRenderContext: rulesRenderContext{
			Rules:     []*DifficultyRuleModel{},
			CanAddNew: canEditProperty(user, org, property),
		},
	}

	renderCtx.Tab = propertyRulesTabIndex

	// Check for cached org rules and show info message if they exist
	if orgRules, err := s.Store.Impl().GetCachedOrgRules(ctx, org.ID); err == nil && len(orgRules) > 0 {
		if len(orgRules) == 1 {
			renderCtx.InfoMessage = "1 organization rule is also applied to this property (evaluated after property rules)."
		} else {
			renderCtx.InfoMessage = fmt.Sprintf("%d organization rules are also applied to this property (evaluated after property rules).", len(orgRules))
		}
	}

	batch := map[int32]uint{property.ID: 1}
	rulesMap, err := s.Store.Impl().RetrieveDifficultyRulesByPropertyIDs(ctx, batch)
	if err != nil {
		renderCtx.ErrorMessage = "Failed to retrieve difficulty rules. Please try again later."
		return renderCtx, nil, nil
	}

	rules := rulesMap[property.ID]
	for _, rule := range rules {
		canEdit := canEditRule(user, org, rule)
		renderCtx.Rules = append(renderCtx.Rules, DifficultyRuleToDisplay(rule, canEdit, s.IDHasher, s.Rules))
	}

	return renderCtx, nil, nil
}

func (s *Server) shouldIncludeRulesChart(ctx context.Context, org *dbgen.Organization, property *dbgen.Property) bool {
	// Check for cached property rules
	if propRules, err := s.Store.Impl().GetCachedPropertyRules(ctx, property.ID); err == nil && len(propRules) > 0 {
		return true
	}

	// Check for cached org rules
	if orgRules, err := s.Store.Impl().GetCachedOrgRules(ctx, org.ID); err == nil && len(orgRules) > 0 {
		return true
	}

	return false
}

func (s *Server) getPropertyRuleStats(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	user, err := s.SessionUser(ctx, s.Session(w, r))
	if err != nil {
		http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
		return
	}

	// we fetch full org and property to verify parameters as they should be cached anyways, if correct
	org, level, err := s.Org(user, r)
	if err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}

	if level.Valid && level.AccessLevel == dbgen.AccessLevelInvited {
		http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
		return
	}

	property, err := s.Property(org, r)
	if err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}

	periodStr := r.PathValue(common.ParamPeriod)
	var period common.TimePeriod
	switch periodStr {
	case PeriodEndpointWeek:
		period = common.TimePeriodWeek
	case PeriodEndpointMonth:
		period = common.TimePeriodMonth
	default:
		slog.ErrorContext(ctx, "Incorrect period argument for rule stats", "period", periodStr)
		period = common.TimePeriodWeek
	}

	points, err := s.TimeSeries.RetrievePropertyRuleStatsByPeriod(ctx, property.OrgOwnerID.Int32, org.ID, property.ID, period)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to retrieve property rule stats", common.ErrAttr(err))
		status := http.StatusInternalServerError
		if errors.Is(err, db.ErrMaintenance) {
			status = http.StatusServiceUnavailable
		}
		http.Error(w, http.StatusText(status), status)
		return
	}
	response := s.buildPropertyRuleStatsResponse(ctx, org, property, period, points)
	common.SendJSONResponse(ctx, w, response, common.NoCacheHeaders)
}

func (s *Server) buildPropertyRuleStatsResponse(
	ctx context.Context,
	org *dbgen.Organization,
	property *dbgen.Property,
	period common.TimePeriod,
	points []common.RuleTimeCount,
) *PropertyRuleStatsResponse {
	response := &PropertyRuleStatsResponse{
		Usage:  []*PropertyRuleStatsPoint{},
		Series: []*AccountStatsSeries{},
		Data:   []*AccountStatsPoint{},
	}
	if len(points) == 0 {
		return response
	}
	now := time.Now().UTC()
	from, err := db.PropertyRuleStatsStart(now, period)
	if err != nil {
		return response
	}
	until := now.Truncate(24*time.Hour).AddDate(0, 0, 1)
	inWindow := func(day time.Time) bool {
		return !day.Before(from) && day.Before(until)
	}

	const topRulesLimit = 5
	var hasOther bool
	totals := make(map[int32]uint64)
	for _, point := range points {
		if !inWindow(point.Timestamp) {
			continue
		}
		if point.RuleID == 0 {
			hasOther = true
		} else {
			totals[point.RuleID] += point.Count
		}
	}
	if len(totals) == 0 && !hasOther {
		return response
	}
	ruleIDs := slices.SortedFunc(maps.Keys(totals), func(a, b int32) int {
		return cmp.Or(cmp.Compare(totals[b], totals[a]), cmp.Compare(a, b))
	})
	if len(ruleIDs) > topRulesLimit {
		ruleIDs = ruleIDs[:topRulesLimit]
		hasOther = true
	}

	impl := s.Store.Impl()
	ruleNames := make(map[int32]string, len(ruleIDs))
	if rules, err := impl.GetCachedPropertyRules(ctx, property.ID); err == nil {
		for _, rule := range rules {
			if rule.PropertyID.Valid && rule.PropertyID.Int32 == property.ID {
				ruleNames[rule.ID] = rule.Name
			}
		}
	}
	if rules, err := impl.GetCachedOrgRules(ctx, org.ID); err == nil {
		for _, rule := range rules {
			if rule.OrgID.Valid && rule.OrgID.Int32 == org.ID {
				ruleNames[rule.ID] = rule.Name
			}
		}
	}

	const unknownRuleNameFormat = "Unknown Rule #%d"
	unknownCount := 0
	indexByRule := make(map[int32]int, len(ruleIDs))
	for index, id := range ruleIDs {
		name := ruleNames[id]
		if name == "" {
			if rule, err := impl.GetCachedDifficultyRule(ctx, id); err == nil &&
				((rule.PropertyID.Valid && rule.PropertyID.Int32 == property.ID) || (rule.OrgID.Valid && rule.OrgID.Int32 == org.ID)) {
				name = rule.Name
			}
		}
		if name == "" {
			unknownCount++
			name = fmt.Sprintf(unknownRuleNameFormat, unknownCount)
		}
		indexByRule[id] = index
		response.Series = append(response.Series, &AccountStatsSeries{
			Name:  name,
			Index: index,
		})
	}
	if hasOther {
		response.Series = append(response.Series, &AccountStatsSeries{
			Name:  "Other",
			Index: len(ruleIDs),
		})
	}

	type bucket struct {
		date  int64
		index int
	}
	counts := make(map[bucket]uint64)
	for _, point := range points {
		if !inWindow(point.Timestamp) {
			continue
		}
		index, ok := indexByRule[point.RuleID]
		if !ok {
			index = len(ruleIDs) // Other
		}
		counts[bucket{date: point.Timestamp.Unix(), index: index}] += point.Count
	}

	for day := from; day.Before(until); day = day.AddDate(0, 0, 1) {
		date := day.Unix()
		var total int
		for index := range response.Series {
			count := int(counts[bucket{date: date, index: index}])
			total += count
			response.Data = append(response.Data, &AccountStatsPoint{
				Date:   date,
				Value:  count,
				Series: index,
			})
		}
		response.Usage = append(response.Usage, &PropertyRuleStatsPoint{
			Date:  date,
			Value: total,
		})
	}
	return response
}
