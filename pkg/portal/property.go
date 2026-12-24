package portal

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/config"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/db"
	dbgen "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/generated"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/puzzle"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/session"
)

const (
	createPropertyTemplate                = "property-wizard/new.html"
	createOrgFormTemplate                 = "org-wizard/form.html"
	propertyDashboardTemplate             = "property/dashboard.html"
	propertyDashboardReportsTemplate      = "property/reports.html"
	propertyDashboardSettingsTemplate     = "property/settings.html"
	propertySettingsBasicFormTemplate     = "property/settings-basic-form.html"
	propertySettingsEdgeFormTemplate      = "property/settings-edge-form.html"
	propertyDashboardIntegrationsTemplate = "property/integrations.html"
	propertyDashboardAuditLogsTemplate    = "property/auditlogs.html"
	propertyDashboardRulesTemplate        = "property/rules.html"
	propertyWizardTemplate                = "property-wizard/wizard.html"
	propertyWizardClientSetupTemplate     = "property-wizard/client-setup.html"
	propertyWizardServerSetupTemplate     = "property-wizard/server-setup.html"
	propertySettingsPropertyID            = "371d58d2-f8b9-44e2-ac2e-e61253274bae"
	// Property tab indices
	propertyReportsTabIndex            = 0
	propertyIntegrationsTabIndex       = 1
	propertySettingsTabIndex           = 2
	propertyRulesTabIndex              = 3
	propertyAuditLogsTabIndex          = 4
	activeSubscriptionForPropertyError = "You need an active subscription to create new properties."
	// Period endpoint constants
	PeriodEndpointToday = "24h"
	PeriodEndpointWeek  = "7d"
	PeriodEndpointMonth = "30d"
	PeriodEndpointYear  = "1y"
)

type difficultyLevelsRenderContext struct {
	EasyLevel   int
	NormalLevel int
	HardLevel   int
}

type propertyWizardRenderContext struct {
	CsrfRenderContext
	AlertRenderContext
	Name           string
	Domain         string
	NameError      string
	DomainError    string
	CurrentOrg     *UserOrg
	Step           int
	FromOnboarding bool
}

type UserProperty struct {
	ID                        string
	OrgID                     string
	OrgOwnerID                string
	Name                      string
	Domain                    string
	Sitekey                   string
	Level                     int
	Growth                    int
	Challenge                 string
	ValidityInterval          int
	EdgeTokenValidityInterval int
	MaxReplayCount            int
	HasDomain                 bool
	AllowSubdomains           bool
	AllowLocalhost            bool
	AllowReplay               bool
	Enabled                   bool
	EdgeEnabled               bool
}

type orgPropertiesRenderContext struct {
	CsrfRenderContext
	PaginationRenderContext
	Properties  []*UserProperty
	CurrentOrg  *UserOrg
	Sort        db.OrgPropertiesSort
	SortOptions []orgPropertiesSortOption
}

type propertyDashboardRenderContext struct {
	AlertRenderContext
	CsrfRenderContext
	// scripts.html is shared so captcha context has to be shared too
	CaptchaRenderContext
	Property     *UserProperty
	Org          *UserOrg
	NameError    string
	Tab          int
	CanEdit      bool
	IncludeRules bool
}

type propertySettingsRenderContext struct {
	propertyDashboardRenderContext
	difficultyLevelsRenderContext
	EdgeWidgetStartMode string
	Orgs                []*UserOrg
	MinLevel            int
	MaxLevel            int
	CanMove             bool
}

func newPropertySettingsRenderContext(dashboardCtx *propertyDashboardRenderContext) *propertySettingsRenderContext {
	renderCtx := &propertySettingsRenderContext{
		propertyDashboardRenderContext: *dashboardCtx,
		difficultyLevelsRenderContext:  createDifficultyLevelsRenderContext(),
		Orgs:                           []*UserOrg{},
		EdgeWidgetStartMode:            string(dbgen.EdgeWidgetStartModeClick),
	}
	renderCtx.Tab = propertySettingsTabIndex
	renderCtx.UpdateLevels()
	return renderCtx
}

func (pc *propertySettingsRenderContext) UpdateLevels() {
	const epsilon = common.DifficultyDelta

	pc.MinLevel = max(int(common.MinDifficultyLevel), pc.EasyLevel-epsilon)
	pc.MaxLevel = min(int(common.MaxDifficultyLevel), pc.HardLevel+epsilon)

	pc.Property.Level = max(pc.MinLevel, min(pc.MaxLevel, pc.Property.Level))
}

type propertyIntegrationsRenderContext struct {
	propertyDashboardRenderContext
	Sitekey string
	// OnboardingToken is short-lived, signed proof that the session and organization passed eligibility checks
	// before this property was created. Creation invalidates the property caches, so server setup needs this proof.
	OnboardingToken string
	APIKeySecret    string
}

type propertyAuditLogsRenderContext struct {
	propertyDashboardRenderContext
	AuditLogsRenderContext
	AlertRenderContext
	CanView bool
}

type PropertyRulesRenderContext struct {
	propertyDashboardRenderContext
	rulesRenderContext
}

func canEditProperty(user *dbgen.User, org *dbgen.Organization, property *dbgen.Property) bool {
	return user != nil && org != nil && property != nil &&
		((org.UserID.Valid && user.ID == org.UserID.Int32) || (property.CreatorID.Valid && user.ID == property.CreatorID.Int32))
}

func createDifficultyLevelsRenderContext() difficultyLevelsRenderContext {
	return difficultyLevelsRenderContext{
		EasyLevel:   int(common.DifficultyLevelSmall),
		NormalLevel: int(common.DifficultyLevelMedium),
		HardLevel:   int(common.DifficultyLevelHigh),
	}
}

func propertyToUserProperty(p *dbgen.Property, hasher common.IdentifierHasher) *UserProperty {
	up := &UserProperty{
		ID:                        hasher.Encrypt(int(p.ID)),
		OrgID:                     hasher.Encrypt(int(p.OrgID.Int32)),
		OrgOwnerID:                hasher.Encrypt(int(p.OrgOwnerID.Int32)),
		Name:                      p.Name,
		Domain:                    common.DisplayPropertyDomain(p.Domain, p.AllowSubdomains),
		HasDomain:                 len(p.Domain) > 0,
		Level:                     int(p.Level.Int16),
		Growth:                    growthLevelToIndex(p.Growth),
		Challenge:                 string(p.Challenge),
		Sitekey:                   db.UUIDToSiteKey(p.ExternalID),
		ValidityInterval:          puzzle.ValidityIntervalToIndex(p.ValidityInterval),
		EdgeTokenValidityInterval: db.EdgeTokenValidityIndex(p.EdgeTokenValidityInterval),
		AllowReplay:               (p.MaxReplayCount > 1),
		MaxReplayCount:            max(1, int(p.MaxReplayCount)),
		AllowSubdomains:           p.AllowSubdomains,
		AllowLocalhost:            p.AllowLocalhost,
		Enabled:                   p.Enabled,
		EdgeEnabled:               p.EdgeTokenValidityInterval > 0,
	}

	return up
}

func edgeTokenValidityFromIndex(value string) (time.Duration, error) {
	if value == "0" {
		return 0, nil
	}
	index, err := strconv.Atoi(value)
	if err != nil || index < 1 || index > len(puzzle.ValidityDurations) {
		return 0, ErrInvalidRequestArg
	}
	return puzzle.ValidityDurations[index-1], nil
}

func propertiesToUserProperties(ctx context.Context, properties []*dbgen.Property, hasher common.IdentifierHasher) []*UserProperty {
	result := make([]*UserProperty, 0, len(properties))

	for _, p := range properties {
		if p == nil {
			continue
		}

		if p.DeletedAt.Valid {
			slog.WarnContext(ctx, "Skipping soft-deleted property", "propID", p.ID, "orgID", p.OrgID, "deletedAt", p.DeletedAt)
			continue
		}

		result = append(result, propertyToUserProperty(p, hasher))
	}

	return result
}

func growthLevelToIndex(level dbgen.DifficultyGrowth) int {
	switch level {
	case dbgen.DifficultyGrowthConstant:
		return 0
	case dbgen.DifficultyGrowthSlow:
		return 1
	case dbgen.DifficultyGrowthMedium:
		return 2
	case dbgen.DifficultyGrowthFast:
		return 3
	default:
		return 2
	}
}

func growthLevelFromIndex(i int) dbgen.DifficultyGrowth {
	switch i {
	case 0:
		return dbgen.DifficultyGrowthConstant
	case 1:
		return dbgen.DifficultyGrowthSlow
	case 2:
		return dbgen.DifficultyGrowthMedium
	case 3:
		return dbgen.DifficultyGrowthFast
	default:
		return dbgen.DifficultyGrowthMedium
	}
}

func growthLevelFromValue(ctx context.Context, index string) dbgen.DifficultyGrowth {
	i, err := strconv.Atoi(index)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to convert growth level", "value", index, common.ErrAttr(err))
		return dbgen.DifficultyGrowthMedium
	}

	return growthLevelFromIndex(i)
}

func parseMaxReplayCount(ctx context.Context, value string) int32 {
	i, err := strconv.ParseInt(value, 10, 32)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to parse max replay count", "value", value, common.ErrAttr(err))
		return 1
	}

	const maxValue = 1_000_000
	const minValue = 1

	if (i < minValue) || (i > maxValue) {
		slog.ErrorContext(ctx, "Invalid value of max replay count", "value", value)
	}

	return max(minValue, min(int32(i), maxValue))
}

func difficultyLevelFromValue(ctx context.Context, value string, minLevel, maxLevel int) common.DifficultyLevel {
	i, err := strconv.Atoi(value)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to convert difficulty level", "value", value, common.ErrAttr(err))
		return common.DifficultyLevelMedium
	}

	if (i < int(common.MinDifficultyLevel)) || (i > int(common.MaxDifficultyLevel)) {
		return common.DifficultyLevelMedium
	}

	return common.DifficultyLevel(max(minLevel, min(maxLevel, i)))
}

func (s *Server) getNewOrgProperty(w http.ResponseWriter, r *http.Request) (*ViewModel, error) {
	ctx := r.Context()
	user, err := s.SessionUser(ctx, s.Session(w, r))
	if err != nil {
		return nil, err
	}

	org, _, err := s.Org(user, r)
	if err != nil {
		return nil, err
	}

	data := &propertyWizardRenderContext{
		CsrfRenderContext: s.CreateCsrfContext(user),
		FromOnboarding:    common.ParseBoolean(r.URL.Query().Get(common.ParamOnboarding)),
		CurrentOrg: &UserOrg{
			Name:  org.Name,
			ID:    s.IDHasher.Encrypt(int(org.ID)),
			Level: "",
		},
	}

	// this is a quick check, longer check is done in POST
	if isUserOrgOwner := org.UserID.Int32 == user.ID; isUserOrgOwner && !user.SubscriptionID.Valid {
		data.ErrorMessage = activeSubscriptionForPropertyError
	}

	return &ViewModel{Model: data, View: propertyWizardTemplate, IsNew: true}, nil
}

func (s *Server) validateDomainName(ctx context.Context, domain string, ignoreResolveError bool) common.StatusCode {
	if status, ok := validateDomainBasics(ctx, domain); !ok {
		return status
	}

	ascii, ok := db.CanonicalPropertyDomain(ctx, domain)
	if !ok {
		if ascii == "" {
			return common.StatusPropertyDomainEmptyError
		}
		return common.StatusPropertyDomainNameInvalidError
	}

	if status, ok := validateDomainBasics(ctx, ascii); !ok {
		return status
	}

	if ignoreResolveError {
		slog.WarnContext(ctx, "Skipping resolving domain name", "domain", ascii)
		return common.StatusOK
	}

	const timeout = 3 * time.Second
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var r net.Resolver
	names, err := r.LookupIPAddr(rctx, ascii)
	if err == nil && len(names) > 0 {
		anyNonLocal := false
		for _, n := range names {
			if !n.IP.IsLoopback() {
				anyNonLocal = true
				break
			}
		}

		if !anyNonLocal {
			slog.WarnContext(ctx, "Only loopback IPs are resolved", "domain", ascii, "first", names[0])
			return common.StatusPropertyDomainLocalhostError
		}

		slog.DebugContext(ctx, "Resolved domain name", "domain", ascii, "ips", len(names), "first", names[0])
		return common.StatusOK
	}

	if err != nil {
		slog.ErrorContext(ctx, "Failed to resolve domain name", "domain", ascii, common.ErrAttr(err))
	}

	return common.StatusPropertyDomainResolveError
}

// validateDomainBasics performs the basic domain validation checks (non-empty,
// not localhost, not an IP address) shared between the raw and IDNA-normalized
// inputs. It returns the failing status and false when the domain is invalid.
func validateDomainBasics(ctx context.Context, domain string) (common.StatusCode, bool) {
	if len(domain) == 0 {
		slog.WarnContext(ctx, "Domain name is empty")
		return common.StatusPropertyDomainEmptyError, false
	}

	if common.IsLocalhost(domain) {
		slog.WarnContext(ctx, "Domain name is localhost", "domain", domain)
		return common.StatusPropertyDomainLocalhostError, false
	}

	if common.IsIPAddress(domain) {
		slog.WarnContext(ctx, "Domain name is IP address", "domain", domain)
		return common.StatusPropertyDomainIPAddrError, false
	}

	return common.StatusOK, true
}

func (s *Server) validatePropertiesLimit(ctx context.Context, org *dbgen.Organization, sessUser *dbgen.User) (isTrialing bool, message string) {
	owner, subscr, err := s.Store.Impl().RetrieveOrgOwnerWithSubscription(ctx, org, sessUser, false /*skip cache*/)
	if err != nil {
		return false, "Failed to check subscription. Please try again later."
	}

	isOrgOwner := org.UserID.Int32 == sessUser.ID

	ok, extra, err := s.SubscriptionLimits.CheckPropertiesLimit(ctx, owner.ID, subscr)
	if err != nil {
		if err == db.ErrNoActiveSubscription {
			if isOrgOwner {
				return false, activeSubscriptionForPropertyError
			}

			return false, "Organization owner needs an active subscription to create new properties."
		}
		return false, "Failed to check subscription. Please try again later."
	}

	if !ok {
		slog.WarnContext(ctx, "Properties limit check failed", "extra", extra, "userID", owner.ID, "subscriptionID", subscr.ID,
			"orgOwner", isOrgOwner, "internal", db.IsInternalSubscription(subscr.Source))

		if isOrgOwner {
			return false, common.StatusSubscriptionPropertyLimitError.String()
		}

		return false, "Properties limit reached for this organization's owner, contact them to upgrade."
	}

	return s.PlanService.IsSubscriptionTrialing(subscr.Status), ""
}

func (s *Server) echoPuzzle(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	var level common.DifficultyLevel
	if difficultyParam, err := common.StrPathArg(r, common.ParamDifficulty); err == nil {
		level = difficultyLevelFromValue(ctx, difficultyParam, int(common.DifficultyLevelSmall), int(common.MaxDifficultyLevel))
	} else {
		slog.ErrorContext(ctx, "Failed to retrieve difficulty argument", common.ErrAttr(err))
		level = common.DifficultyLevelSmall
	}

	// Echo puzzles are used only by the in-portal widget demo. They are signed with the
	// deployment puzzle salt, so the property must never be chosen by the caller: a puzzle
	// minted for a real property sitekey would otherwise be accepted as a valid captcha
	// solution for that property by every verification endpoint.
	sitekey := strings.ReplaceAll(propertySettingsPropertyID, "-", "")
	uuid := db.UUIDFromSiteKey(sitekey)

	p := puzzle.NewComputePuzzle(0 /*puzzle ID*/, uuid.Bytes, uint8(level))
	if err := p.Init(puzzle.DefaultValidityPeriod); err != nil {
		http.Error(w, "", http.StatusInternalServerError)
		return
	}

	if err := s.PuzzleEngine.Write(ctx, p, nil /*extra salt*/, w); err != nil {
		slog.ErrorContext(ctx, "Failed to write echo puzzle", common.ErrAttr(err))
		http.Error(w, "", http.StatusInternalServerError)
		return
	}
}

func (s *Server) postNewOrgProperty(w http.ResponseWriter, r *http.Request) (*ViewModel, error) {
	ctx := r.Context()
	sess := s.Session(w, r)
	user, err := s.SessionUser(ctx, sess)
	if err != nil {
		return nil, err
	}

	err = r.ParseForm()
	if err != nil {
		slog.ErrorContext(ctx, "Failed to read request body", common.ErrAttr(err))
		return nil, db.ErrInvalidInput
	}

	org, level, err := s.Org(user, r)
	if err != nil {
		return nil, err
	}

	// Invited users cannot create properties - must join the org first
	if level.Valid && level.AccessLevel == dbgen.AccessLevelInvited {
		slog.WarnContext(ctx, "User is only invited, not a member of this org", "orgID", org.ID, "userID", user.ID)
		return nil, db.ErrPermissions
	}

	renderCtx := &propertyWizardRenderContext{
		CsrfRenderContext:  s.CreateCsrfContext(user),
		AlertRenderContext: AlertRenderContext{},
		CurrentOrg:         orgToUserOrg(org, user.ID, s.IDHasher),
		FromOnboarding:     common.ParseBoolean(r.PostForm.Get(common.ParamOnboarding)),
	}

	renderCtx.Name = strings.TrimSpace(r.FormValue(common.ParamName))
	if nameStatus := s.Store.Impl().ValidatePropertyName(ctx, renderCtx.Name, org); !nameStatus.Success() {
		renderCtx.NameError = nameStatus.String()
		return &ViewModel{Model: renderCtx, View: createPropertyTemplate, IsNew: false}, nil
	}

	renderCtx.Domain = strings.TrimSpace(r.FormValue(common.ParamDomain))
	domain, err := common.ParseDomainHost(renderCtx.Domain)
	if err != nil {
		slog.WarnContext(ctx, "Failed to parse domain name", "domain", renderCtx.Domain, common.ErrAttr(err))
		renderCtx.DomainError = common.StatusPropertyDomainFormatError.String()
		return &ViewModel{Model: renderCtx, View: createPropertyTemplate, IsNew: false}, nil
	}

	_, ignoreError := r.Form[common.ParamIgnoreError]
	if domainStatus := s.validateDomainName(ctx, domain, ignoreError); !domainStatus.Success() {
		renderCtx.DomainError = domainStatus.String()
		return &ViewModel{Model: renderCtx, View: createPropertyTemplate, IsNew: false}, nil
	}

	isTrialing, limitError := s.validatePropertiesLimit(ctx, org, user)
	if len(limitError) > 0 {
		renderCtx.ErrorMessage = limitError
		return &ViewModel{Model: renderCtx, View: createPropertyTemplate, IsNew: false}, nil
	}
	if status := s.Store.Impl().ValidatePropertyDomain(ctx, domain, user.ID, org.ID, isTrialing); !status.Success() {
		renderCtx.ErrorMessage = status.String()
		return &ViewModel{Model: renderCtx, View: createPropertyTemplate, IsNew: false}, nil
	}

	// Creating the property invalidates these caches, so check before the write.
	firstSession, _ := sess.Get(ctx, session.KeyFirstSession).(bool)
	// Community has no onboarding popup, so its wizard does not send the flag.
	onboardingEligible := firstSession && (renderCtx.FromOnboarding || !s.isEnterprise()) && org.UserID == db.Int(user.ID) &&
		s.Store.Impl().GetCachedOnboardingAPIKeyEligibility(ctx, user.ID, org.ID, 0)
	params := db.NewDefaultPropertyParams(renderCtx.Name, domain, user.ID)
	property, auditEvent, err := s.Store.Impl().CreateNewProperty(ctx, params, org)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to create the property", common.ErrAttr(err))
		renderCtx.ErrorMessage = "Failed to create the property. Please try again later."
		return &ViewModel{Model: renderCtx, View: createPropertyTemplate, IsNew: false}, nil
	}

	integrationsCtx := &propertyIntegrationsRenderContext{
		propertyDashboardRenderContext: propertyDashboardRenderContext{
			CsrfRenderContext:    s.CreateCsrfContext(user),
			CaptchaRenderContext: s.createDemoCaptchaRenderContext(strings.ReplaceAll(propertySettingsPropertyID, "-", "")),
			Property:             propertyToUserProperty(property, s.IDHasher),
			Org:                  orgToUserOrg(org, user.ID, s.IDHasher),
			CanEdit:              true,
			IncludeRules:         false,
		},
		Sitekey: db.UUIDToSiteKey(property.ExternalID),
	}
	integrationsCtx.Tab = -1
	if onboardingEligible {
		integrationsCtx.OnboardingToken = s.XSRF.Token(onboardingAPIKeyTokenScope(sess, property))
	}

	return &ViewModel{Model: integrationsCtx, View: propertyWizardClientSetupTemplate, AuditEvents: singleAuditEvents(auditEvent), IsNew: true}, nil
}

func (s *Server) getPropertyWizardClientStep(w http.ResponseWriter, r *http.Request) (*ViewModel, error) {
	ctx, err := s.getPropertyIntegrations(w, r)
	if err != nil {
		return nil, err
	}

	return &ViewModel{Model: ctx, View: propertyWizardClientSetupTemplate, IsNew: true}, nil
}

func (s *Server) getPropertyWizardServerStep(w http.ResponseWriter, r *http.Request) (*ViewModel, error) {
	dashboard, property, err := s.getOrgProperty(w, r)
	if err != nil {
		return nil, err
	}

	renderCtx := newPropertyIntegrationsContext(dashboard, property)
	vm := &ViewModel{Model: renderCtx, View: propertyWizardServerSetupTemplate, IsNew: true}
	if r.Method == http.MethodPost {
		common.WriteHeaders(w, common.NoCacheHeaders)
		renderCtx.APIKeySecret, vm.AuditEvents = s.maybeCreateOnboardingAPIKey(s.Session(w, r), r, property)
	}
	return vm, nil
}

func onboardingAPIKeyTokenScope(sess *session.Session, property *dbgen.Property) string {
	return fmt.Sprintf("onboarding-api-key:%s:%d:%d", sess.ID(), property.OrgID.Int32, property.ID)
}

func (s *Server) maybeCreateOnboardingAPIKey(sess *session.Session, r *http.Request, property *dbgen.Property) (string, []*common.AuditLogEvent) {
	ctx := r.Context()
	firstSession, _ := sess.Get(ctx, session.KeyFirstSession).(bool)
	if !firstSession || r.ParseForm() != nil || !s.XSRF.VerifyToken(r.PostForm.Get(common.ParamOnboarding), onboardingAPIKeyTokenScope(sess, property)) {
		return "", nil
	}
	user, err := s.SessionUser(ctx, sess)
	if err != nil || property.OrgOwnerID != db.Int(user.ID) || property.CreatorID != db.Int(user.ID) ||
		!s.Store.Impl().GetCachedOnboardingAPIKeyEligibility(ctx, user.ID, property.OrgID.Int32, property.ID) {
		return "", nil
	}

	const period = 365 * 24 * time.Hour
	tnow := time.Now().UTC()
	rate, burst := s.apiKeyRateLimits(ctx, user, dbgen.ApiKeyScopePuzzle)
	var key *dbgen.APIKey
	auditEvents, err := s.Store.WithTx(ctx, func(impl *db.BusinessStoreImpl) ([]*common.AuditLogEvent, error) {
		// CreateAPIKey invalidates the user's key list. Keep a claim in the same
		// transaction as the key so a cold cache or concurrent retry cannot create another.
		claim := fmt.Sprintf("onboarding-api-key:%d", user.ID)
		if _, err := impl.AcquireLock(ctx, claim, nil, tnow.Add(period)); err != nil {
			return nil, err
		}
		created, event, err := impl.CreateAPIKey(ctx, user, &dbgen.CreateAPIKeyParams{
			Name:              "Quickstart API key",
			OrgID:             property.OrgID,
			Scope:             dbgen.ApiKeyScopePuzzle,
			Period:            period,
			ExpiresAt:         db.Timestampz(tnow.Add(period)),
			RequestsPerSecond: rate,
			RequestsBurst:     burst,
		})
		key = created
		return singleAuditEvents(event), err
	})
	if err != nil {
		if !errors.Is(err, db.ErrLocked) {
			slog.ErrorContext(ctx, "Failed to create onboarding API key", "userID", user.ID, "propertyID", property.ID, common.ErrAttr(err))
		}
		return "", nil
	}

	secret := db.UUIDToSecret(key.ExternalID)
	go common.RunAdHocFunc(common.CopyTraceID(ctx, context.Background()), func(bctx context.Context) error {
		return s.createAPIKeyExpiryNotifications(bctx, key, &userAPIKey{
			Secret: secret,
		})
	})
	return secret, auditEvents
}

func (s *Server) propertyStatsScope(w http.ResponseWriter, r *http.Request) (*dbgen.Organization, *dbgen.Property, common.TimePeriod) {
	ctx := r.Context()

	user, err := s.SessionUser(ctx, s.Session(w, r))
	if err != nil {
		http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
		return nil, nil, 0
	}

	// we fetch full org and property to verify parameters as they should be cached anyways, if correct
	org, level, err := s.Org(user, r)
	if err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return nil, nil, 0
	}

	if level.Valid && level.AccessLevel == dbgen.AccessLevelInvited {
		slog.WarnContext(ctx, "User is only invited, not a member of this org", "orgID", org.ID, "userID", user.ID)
		http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
		return nil, nil, 0
	}

	property, err := s.Property(org, r)
	if err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return nil, nil, 0
	}

	return org, property, periodFromPath(ctx, r)
}

func hasPropertyStatsData(stats []*common.TimePeriodStat) bool {
	return slices.ContainsFunc(stats, func(st *common.TimePeriodStat) bool {
		return st.RequestsCount > 0 || st.VerifiesCount > 0 || st.FailedVerifiesCount > 0
	})
}

func (s *Server) getPropertyStats(w http.ResponseWriter, r *http.Request) {
	_, property, period := s.propertyStatsScope(w, r)
	if property == nil {
		return
	}
	ctx := r.Context()
	stats, err := s.TimeSeries.RetrievePropertyStatsByPeriod(ctx, property.OrgID.Int32, property.ID, period)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to retrieve property stats", common.ErrAttr(err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}

	if !hasPropertyStatsData(stats) {
		stats = nil
	}
	response := PropertyStatsResponse{
		Requested: make([]*PropertyStatsPoint, len(stats)),
		Verified:  make([]*PropertyStatsPoint, len(stats)),
		Failed:    make([]*PropertyStatsPoint, len(stats)),
	}
	for i, st := range stats {
		date := st.Timestamp.Unix()
		response.Requested[i] = &PropertyStatsPoint{
			Date:  date,
			Value: st.RequestsCount,
		}
		response.Verified[i] = &PropertyStatsPoint{
			Date:  date,
			Value: st.VerifiesCount,
		}
		response.Failed[i] = &PropertyStatsPoint{
			Date:  date,
			Value: st.FailedVerifiesCount,
		}
	}

	common.SendJSONResponse(ctx, w, response, common.NoCacheHeaders)
}

func (s *Server) getPropertyUserAgentStats(w http.ResponseWriter, r *http.Request) {
	_, property, period := s.propertyStatsScope(w, r)
	if property == nil {
		return
	}
	ctx := r.Context()
	orgID := property.OrgID.Int32
	// NOTE: it is possible that on cache miss we will return something and then on cached entry we will hit this if
	// (this is reconciled on client-side that hides user-agent data if the main data is empty)
	// In any case this is a very special edge-case due to absent hourly aggregate table in ClickHouse (details below)
	if points, ok := s.TimeSeries.GetCachedPropertyStatsByPeriod(ctx, orgID, property.ID, period); ok && !hasPropertyStatsData(points) {
		common.SendJSONResponse(ctx, w, PropertyUserAgentStatsResponse{
			Browsers: []common.UserAgentCount{},
			OSes:     []common.UserAgentCount{},
			Devices:  []common.UserAgentCount{},
		}, common.NoCacheHeaders)
		return
	}

	// The 24-hour breakdown can include older requests because it uses UTC puzzle expiration dates.
	// The main chart's hourly request totals do not retain browser, OS, or device data.
	stats, err := s.TimeSeries.RetrievePropertyUserAgentStats(ctx, orgID, property.ID, period)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to retrieve property user agent stats", "orgID", orgID, "propertyID", property.ID, common.ErrAttr(err))
		status := http.StatusInternalServerError
		if errors.Is(err, db.ErrMaintenance) {
			status = http.StatusServiceUnavailable
		}
		http.Error(w, http.StatusText(status), status)
		return
	}
	response := PropertyUserAgentStatsResponse{
		Browsers:      stats.Browsers,
		OSes:          stats.OSes,
		Devices:       stats.Devices,
		UniqueClients: stats.UniqueClients,
	}
	common.SendJSONResponse(ctx, w, response, common.NoCacheHeaders)
}

func (s *Server) getPropertyRequesterStats(w http.ResponseWriter, r *http.Request) {
	switch r.PathValue(common.ParamPeriod) {
	case PeriodEndpointToday, PeriodEndpointWeek, PeriodEndpointMonth, PeriodEndpointYear:
	default:
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	_, property, period := s.propertyStatsScope(w, r)
	if property == nil {
		return
	}
	ctx := r.Context()
	rows, err := s.TimeSeries.RetrievePropertyRequesterStats(ctx, property.OrgOwnerID.Int32, property.OrgID.Int32, property.ID, period)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to retrieve property requester stats", "propertyID", property.ID, common.ErrAttr(err))
		status := http.StatusInternalServerError
		if errors.Is(err, db.ErrMaintenance) {
			status = http.StatusServiceUnavailable
		}
		http.Error(w, http.StatusText(status), status)
		return
	}
	response := PropertyRequesterStatsResponse{Requesters: rows}
	for _, row := range rows {
		if row.Network == "" {
			response.UniqueClients = row.GroupCount
		} else {
			response.UniqueNetworks = row.GroupCount
		}
	}
	common.SendJSONResponse(ctx, w, response, common.NoCacheHeaders)
}

func (s *Server) getOrgProperty(w http.ResponseWriter, r *http.Request) (*propertyDashboardRenderContext, *dbgen.Property, error) {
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

	property, err := s.Property(org, r)
	if err != nil {
		return nil, nil, err
	}

	if !property.Enabled {
		slog.WarnContext(ctx, "Property is disabled", "propID", property.ID, "domain", property.Domain)
		return nil, nil, db.ErrDisabled
	}

	renderCtx := &propertyDashboardRenderContext{
		CsrfRenderContext:    s.CreateCsrfContext(user),
		CaptchaRenderContext: s.createDemoCaptchaRenderContext(strings.ReplaceAll(propertySettingsPropertyID, "-", "")),
		Property:             propertyToUserProperty(property, s.IDHasher),
		Org:                  orgToUserOrg(org, user.ID, s.IDHasher),
		CanEdit:              canEditProperty(user, org, property),
		IncludeRules:         s.shouldIncludeRulesChart(ctx, org, property),
	}

	return renderCtx, property, nil
}

func (s *Server) getOrgPropertySettings(w http.ResponseWriter, r *http.Request) (*propertySettingsRenderContext, *common.AuditLogEvent, error) {
	ctx := r.Context()

	propertyRenderCtx, property, err := s.getOrgProperty(w, r)
	if err != nil {
		return nil, nil, err
	}

	renderCtx := newPropertySettingsRenderContext(propertyRenderCtx)
	if renderCtx.EdgeWidgetStartMode, err = s.retrieveEdgeWidgetStartMode(ctx, property); err != nil {
		return nil, nil, err
	}

	user, err := s.SessionUser(ctx, s.Session(w, r))
	if err != nil {
		return nil, nil, err
	}

	// the org owner (distinct from the property creator) is also allowed to move it
	if (user.ID == property.CreatorID.Int32) || (user.ID == property.OrgOwnerID.Int32) {
		if orgs, err := s.Store.Impl().RetrieveUserOrganizations(ctx, user.ID); err == nil {
			renderCtx.Orgs = orgsToUserOrgs(orgs, s.IDHasher)

			for _, org := range orgs {
				if (org.Organization.ID != property.OrgID.Int32) && (org.Level == dbgen.AccessLevelOwner) {
					slog.DebugContext(ctx, "Found at least one other user-owned org", "orgID", org.Organization.ID, "orgName", org.Organization.Name)
					renderCtx.CanMove = true
					break
				}
			}
		}
	}

	auditEvent := newAccessAuditLogEvent(user, db.TableNameProperties, int64(property.ID), property.Name, common.SettingsEndpoint)

	return renderCtx, auditEvent, nil
}

func (s *Server) getPropertyDashboard(w http.ResponseWriter, r *http.Request) (*ViewModel, error) {
	ctx := r.Context()
	tabParam := r.URL.Query().Get(common.ParamTab)
	slog.Log(ctx, common.LevelTrace, "Property tab was requested", "tab", tabParam)
	var model Model
	var derr error
	var event *common.AuditLogEvent
	switch tabParam {
	case common.IntegrationsEndpoint:
		if integrationsCtx, err := s.getPropertyIntegrations(w, r); err == nil {
			model = integrationsCtx
		} else {
			derr = err
		}
	case common.SettingsEndpoint:
		if renderCtx, ae, err := s.getOrgPropertySettings(w, r); err == nil {
			model = renderCtx
			event = ae
		} else {
			derr = err
		}
	case common.EventsEndpoint:
		if auditLogsCtx, ae, err := s.getPropertyAuditLogs(w, r); err == nil {
			model = auditLogsCtx
			event = ae
		} else {
			derr = err
		}
	case common.RulesEndpoint:
		if rulesCtx, ae, err := s.PropertyRulesFunc(w, r); err == nil {
			model = rulesCtx
			event = ae
		} else {
			derr = err
		}
	default:
		if (tabParam != common.ReportsEndpoint) && (tabParam != "") {
			slog.ErrorContext(ctx, "Unknown tab requested", "tab", tabParam)
		}
		if renderCtx, _, err := s.getOrgProperty(w, r); err == nil {
			renderCtx.Tab = 0
			model = renderCtx
		} else {
			derr = err
		}
	}

	if derr != nil {
		return nil, derr
	}

	return &ViewModel{Model: model, View: propertyDashboardTemplate, AuditEvents: singleAuditEvents(event), IsNew: true}, nil
}

func (s *Server) getPropertyReportsTab(w http.ResponseWriter, r *http.Request) (*ViewModel, error) {
	renderCtx, _, err := s.getOrgProperty(w, r)
	if err != nil {
		return nil, err
	}

	return &ViewModel{Model: renderCtx, View: propertyDashboardReportsTemplate, IsNew: true}, nil
}

func (s *Server) getPropertySettingsTab(w http.ResponseWriter, r *http.Request) (*ViewModel, error) {
	renderCtx, auditEvent, err := s.getOrgPropertySettings(w, r)
	if err != nil {
		return nil, err
	}

	return &ViewModel{Model: renderCtx, View: propertyDashboardSettingsTemplate, AuditEvents: singleAuditEvents(auditEvent), IsNew: true}, nil
}

func (s *Server) getPropertyIntegrations(w http.ResponseWriter, r *http.Request) (*propertyIntegrationsRenderContext, error) {
	dashboardCtx, property, err := s.getOrgProperty(w, r)
	if err != nil {
		return nil, err
	}
	return newPropertyIntegrationsContext(dashboardCtx, property), nil
}

func newPropertyIntegrationsContext(dashboardCtx *propertyDashboardRenderContext, property *dbgen.Property) *propertyIntegrationsRenderContext {
	renderCtx := &propertyIntegrationsRenderContext{
		propertyDashboardRenderContext: *dashboardCtx,
		Sitekey:                        db.UUIDToSiteKey(property.ExternalID),
	}

	renderCtx.Tab = propertyIntegrationsTabIndex

	return renderCtx
}

func (s *Server) getPropertyIntegrationsTab(w http.ResponseWriter, r *http.Request) (*ViewModel, error) {
	ctx, err := s.getPropertyIntegrations(w, r)
	if err != nil {
		return nil, err
	}

	return &ViewModel{Model: ctx, View: propertyDashboardIntegrationsTemplate, IsNew: true}, nil
}

func (s *Server) newPropertyAuditLogs(ctx context.Context, user *dbgen.User, logs []*dbgen.GetPropertyAuditLogsRow) []*UserAuditLog {
	result := make([]*UserAuditLog, 0, len(logs))

	for _, log := range logs {
		if ul, err := s.NewUserAuditLog(ctx, &log.AuditLog); err == nil {
			if log.Name.Valid && log.Email.Valid {
				ul.UserName = log.Name.String
				ul.UserEmail = common.MaskEmail(log.Email.String, '*')
			} else {
				ul.UserName = "Unknown User"
				ul.UserEmail = "-"
			}

			result = append(result, ul)
		}
	}

	return result
}

func (s *Server) getPropertyAuditLogsTab(w http.ResponseWriter, r *http.Request) (*ViewModel, error) {
	ctx, auditEvent, err := s.getPropertyAuditLogs(w, r)
	if err != nil {
		return nil, err
	}

	return &ViewModel{Model: ctx, View: propertyDashboardAuditLogsTemplate, AuditEvents: singleAuditEvents(auditEvent), IsNew: true}, nil
}

func (s *Server) getPropertyRulesTab(w http.ResponseWriter, r *http.Request) (*ViewModel, error) {
	renderCtx, auditEvent, err := s.PropertyRulesFunc(w, r)
	if err != nil {
		return nil, err
	}

	return &ViewModel{Model: renderCtx, View: propertyDashboardRulesTemplate, AuditEvents: singleAuditEvents(auditEvent), IsNew: true}, nil
}

func (s *Server) putProperty(w http.ResponseWriter, r *http.Request) (*ViewModel, error) {
	ctx := r.Context()
	user, err := s.SessionUser(ctx, s.Session(w, r))
	if err != nil {
		return nil, err
	}

	err = r.ParseForm()
	if err != nil {
		slog.ErrorContext(ctx, "Failed to read request body", common.ErrAttr(err))
		return nil, ErrInvalidRequestArg
	}

	dashboardCtx, property, err := s.getOrgProperty(w, r)
	if err != nil {
		return nil, err
	}
	renderCtx := newPropertySettingsRenderContext(dashboardCtx)

	// should hit cache right away
	org, _, err := s.Org(user, r)
	if err != nil {
		return nil, err
	}

	if !renderCtx.CanEdit {
		slog.WarnContext(ctx, "Insufficient permissions to edit property", "userID", user.ID, "orgUserID", org.UserID.Int32,
			"propUserID", property.CreatorID.Int32)
		renderCtx.ErrorMessage = common.StatusPropertyPermissionsError.String()
		return &ViewModel{Model: renderCtx, View: propertySettingsBasicFormTemplate, IsNew: false}, nil
	}

	name := strings.TrimSpace(r.FormValue(common.ParamName))
	if name != property.Name {
		if nameStatus := s.Store.Impl().ValidatePropertyName(ctx, name, org); !nameStatus.Success() {
			renderCtx.NameError = nameStatus.String()
			renderCtx.Property.Name = name
			return &ViewModel{Model: renderCtx, View: propertySettingsBasicFormTemplate, IsNew: false}, nil
		}
	}

	difficulty := difficultyLevelFromValue(ctx, r.FormValue(common.ParamDifficulty), renderCtx.MinLevel, renderCtx.MaxLevel)
	growth := growthLevelFromValue(ctx, r.FormValue(common.ParamGrowth))
	validityInterval := puzzle.ValidityIntervalFromIndex(ctx, r.FormValue(common.ParamValidityInterval))
	edgeTokenValidity := property.EdgeTokenValidityInterval
	_, supplied := r.Form[common.ParamEdgeTokenValidityInterval]
	if supplied {
		edgeTokenValidity, err = edgeTokenValidityFromIndex(r.FormValue(common.ParamEdgeTokenValidityInterval))
		if err != nil {
			renderCtx.ErrorMessage = "Invalid edge token validity."
			return &ViewModel{Model: renderCtx, View: propertySettingsBasicFormTemplate, IsNew: false}, nil
		}
		if err := s.EdgeTokens.ValidateProperty(ctx, property.Domain, edgeTokenValidity); err != nil {
			renderCtx.ErrorMessage = "Edge token signing requires configured keys and a property domain."
			return &ViewModel{Model: renderCtx, View: propertySettingsBasicFormTemplate, IsNew: false}, nil
		}
	}
	challenge := dbgen.ChallengeType(r.FormValue(common.ParamChallenge))
	if challenge != dbgen.ChallengeTypeBlake2b && challenge != dbgen.ChallengeTypeArgon2ID {
		challenge = property.Challenge
	}
	if challenge == dbgen.ChallengeTypeArgon2ID && property.Challenge != dbgen.ChallengeTypeArgon2ID &&
		(config.Argon2IDMemoryBudgetKiB(ctx, s.Argon2IDMemoryBudget, int64(puzzle.Argon2IDMemoryKiB)) == 0 ||
			!s.FeatureFlags.Enabled(ctx, common.FeatureArgon2ID, &user.ID, &org.ID)) {
		challenge = property.Challenge
	}
	_, allowSubdomains := r.Form[common.ParamAllowSubdomains]
	_, allowLocalhost := r.Form[common.ParamAllowLocalhost]

	var maxReplayCount int32 = 1
	if _, allowReplay := r.Form[common.ParamAllowReplay]; allowReplay {
		maxReplayCount = parseMaxReplayCount(ctx, r.FormValue(common.ParamMaxReplayCount))
		// "Accept repeated solutions" expresses intent to enable replay; a count
		// of 1 means "replay disabled". The portal template bumps the count to 2 on
		// the client, but honor the checkbox intent server-side too: a checked box
		// must never persist a disabled count (see 1d62e7f1 for the integer model).
		if maxReplayCount <= 1 {
			maxReplayCount = 2
		}
	}

	var auditEvent *common.AuditLogEvent

	// The portal slider clamps the displayed level to [MinLevel, MaxLevel]. If the
	// stored level is outside that range (e.g. from schema migrations or the REST
	// API), the slider pegs at a boundary and the form resubmits that boundary
	// value even on an unrelated edit. Preserve the raw stored level unless the
	// submitted difficulty actually differs from the displayed (clamped) level.
	level := property.Level.Int16
	if int16(difficulty) != int16(renderCtx.Property.Level) {
		level = int16(difficulty)
	}

	if (name != property.Name) ||
		(level != property.Level.Int16) ||
		(growth != property.Growth) ||
		(challenge != property.Challenge) ||
		(validityInterval != property.ValidityInterval) ||
		(edgeTokenValidity != property.EdgeTokenValidityInterval) ||
		(maxReplayCount != property.MaxReplayCount) ||
		(allowSubdomains != property.AllowSubdomains) ||
		(allowLocalhost != property.AllowLocalhost) {
		params := &dbgen.UpdatePropertyParams{
			ID:                        property.ID,
			Name:                      name,
			Level:                     db.Int2(level),
			Growth:                    growth,
			Challenge:                 dbgen.NullChallengeType{ChallengeType: challenge, Valid: true},
			ValidityInterval:          validityInterval,
			EdgeTokenValidityInterval: edgeTokenValidity,
			PreserveEdgeTokenValidity: !supplied,
			AllowSubdomains:           allowSubdomains,
			AllowLocalhost:            allowLocalhost,
			MaxReplayCount:            maxReplayCount,
		}

		var updatedProperty *dbgen.Property
		if updatedProperty, auditEvent, err = s.Store.Impl().UpdateProperty(ctx, org, user, params); err != nil {
			renderCtx.ErrorMessage = "Failed to update settings. Please try again."
		} else {
			slog.InfoContext(ctx, "Edited property", "propID", property.ID, "orgID", org.ID)
			renderCtx.SuccessMessage = "Settings were updated"
			renderCtx.Property = propertyToUserProperty(updatedProperty, s.IDHasher)
		}
	}

	return &ViewModel{Model: renderCtx, View: propertySettingsBasicFormTemplate, AuditEvents: singleAuditEvents(auditEvent), IsNew: false}, nil
}

func (s *Server) deleteProperty(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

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

	property, err := s.Property(org, r)
	if err != nil {
		s.RedirectError(http.StatusBadRequest, w, r)
		return
	}

	canDelete := (user.ID == org.UserID.Int32) || (user.ID == property.CreatorID.Int32)
	if !canDelete {
		slog.ErrorContext(ctx, "Not enough permissions to delete property", "userID", user.ID,
			"orgUserID", org.UserID.Int32, "propertyUserID", property.CreatorID.Int32)
		w.WriteHeader(http.StatusForbidden)
		return
	}

	if auditEvent, err := s.Store.Impl().SoftDeleteProperty(ctx, property, org, user); err == nil {
		common.Redirect(s.PartsURL(common.OrgEndpoint, s.IDHasher.Encrypt(int(org.ID))), http.StatusOK, w, r)
		s.Store.AuditLog().RecordEvent(ctx, auditEvent, common.AuditLogSourcePortal)
	} else if errors.Is(err, db.ErrPropertyAttachedToForm) {
		slog.WarnContext(ctx, "Delete property blocked: attached to form", "propID", property.ID)
		w.WriteHeader(http.StatusConflict)
	} else {
		slog.ErrorContext(ctx, "Failed to delete property", "propID", property.ID, common.ErrAttr(err))
		w.WriteHeader(http.StatusInternalServerError)
	}
}
