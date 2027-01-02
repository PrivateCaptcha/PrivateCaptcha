package portal

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/db"
	dbgen "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/generated"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/email"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/session"
	"github.com/jackc/pgx/v5/pgtype"
)

const (
	// Content-specific template names
	settingsGeneralTemplatePrefix       = "settings-general/"
	settingsAPIKeysTemplatePrefix       = "settings-apikeys/"
	settingsUsageTemplatePrefix         = "settings-usage/"
	settingsNotificationsTemplatePrefix = "settings-notifications/"

	// Other templates
	settingsGeneralFormTemplate       = "settings-general/form.html"
	settingsAPIKeysContentTemplate    = "settings-apikeys/content.html"
	apiKeyRowTemplate                 = "settings-apikeys/key.html"
	settingsNotificationsFormTemplate = "settings-notifications/form.html"

	recentExpiredAPIKeysLimit = 5

	// notifications
	apiKeyExpirationNotificationDays = 14
	apiKeyNeverExpireDays            = 36500 // ~100 years

	// API key read flags
	apiKeyReadWriteSuffix = "_read_write"
	apiKeyReadOnlySuffix  = "_read_only"

	apiKeyScopePuzzle = "captcha"
	apiKeyScopePortal = "portal"

	unknownOrgNameFormat = "Unknown Organization #%d"

	apiKeyEmailUTM                      = "utm_medium=email&utm_source=apikey"
	emailChangeAttemptsExhaustedMessage = "Too many failed attempts. Please sign out and sign in again to retry."
)

var (
	errNoTabs             = errors.New("no settings tabs configured")
	errInvalidAPIKeyScope = errors.New("invalid API key scope")
)

type SettingsTab struct {
	ID             string
	Name           string
	TemplatePrefix string
	ModelHandler   ViewModelHandler
}

// SettingsTabViewModel is used for rendering the navigation in templates
type SettingsTabViewModel struct {
	ID           string
	Name         string
	IconTemplate string
	IsActive     bool
}

type SettingsCommonRenderContext struct {
	AlertRenderContext
	CsrfRenderContext

	// For navigation and content rendering
	Tabs        []*SettingsTabViewModel
	ActiveTabID string
	Email       string
	UserID      int32
}

type settingsUsageRenderContext struct {
	SettingsCommonRenderContext
	PropertiesCount         int
	OrgsCount               int
	FormsCount              int
	IncludedPropertiesCount int
	IncludedOrgsCount       int
	IncludedFormsCount      int
	Limit                   int64
	OrganizationStats       []*organizationUsageStats
}

type organizationUsageStats struct {
	ID         string
	Name       string
	Members    int
	Properties int
	Forms      int
	Rules      int
}

type settingsGeneralRenderContext struct {
	SettingsCommonRenderContext
	Name           string
	NameError      string
	EmailError     string
	TwoFactorError string
	TwoFactorEmail string
	EditEmail      bool
	VerifyNewEmail bool
}

type userAPIKey struct {
	ID                string
	Name              string
	ExpiresAt         string
	Secret            string
	Scope             string
	RequestsPerMinute int
	OrgName           string
	ExpiresSoon       bool
	NeverExpires      bool
	ReadOnly          bool
	LastUsedAt        string
	Expired           bool
}

type settingsAPIKeysRenderContext struct {
	SettingsCommonRenderContext
	Name                   string
	NameError              string
	OrgError               string
	Keys                   []*userAPIKey
	ExpiredKeys            []*userAPIKey
	Orgs                   []*UserOrg
	CreateOpen             bool
	CanCreatePortalAPIKeys bool
}

type settingsNotificationsRenderContext struct {
	SettingsCommonRenderContext
	ReportEmail   string
	UserEmail     string
	EmailError    string
	WeeklyReport  bool
	MonthlyReport bool
}

func apiKeyScopeName(scope dbgen.ApiKeyScope) string {
	switch scope {
	case dbgen.ApiKeyScopePortal:
		return apiKeyScopePortal
	case dbgen.ApiKeyScopePuzzle:
		return apiKeyScopePuzzle
	default:
		return ""
	}
}

func formatAPIKeyDate(date pgtype.Timestamptz) string {
	if !date.Valid {
		return ""
	}
	return date.Time.Format("02 Jan 2006")
}

func apiKeyToUserAPIKey(key *dbgen.APIKey, tnow time.Time, hasher common.IdentifierHasher) *userAPIKey {
	// in terms of "leaky bucket" logic
	capacity := float64(key.RequestsBurst)
	requestsPerSecond := key.RequestsPerSecond

	if math.Abs(requestsPerSecond) < 1e-6 {
		requestsPerSecond = 1.0
	}
	leakInterval := float64(time.Second) / requestsPerSecond
	// {period} during which we can consume (or restore) {capacity}
	period := capacity * leakInterval
	periodsPerMinute := float64(time.Minute) / period
	requestsPerMinute := capacity * periodsPerMinute

	neverExpires := isAPIKeyNeverExpires(key.Period)
	expiresAt := formatAPIKeyDate(key.ExpiresAt)
	if neverExpires {
		expiresAt = "Never"
	}

	return &userAPIKey{
		ID:                hasher.Encrypt(int(key.ID)),
		Name:              key.Name,
		ExpiresAt:         expiresAt,
		ExpiresSoon:       !neverExpires && key.ExpiresAt.Time.Sub(tnow) <= apiKeyExpirationNotificationDays*24*time.Hour,
		NeverExpires:      neverExpires,
		RequestsPerMinute: int(requestsPerMinute),
		Scope:             apiKeyScopeName(key.Scope),
		ReadOnly:          key.Readonly,
		LastUsedAt:        formatAPIKeyDate(key.LastUsedAt),
	}
}

func (s *Server) getSettings(w http.ResponseWriter, r *http.Request) (*ViewModel, error) {
	ctx := r.Context()

	tabParam := r.URL.Query().Get(common.ParamTab)
	slog.Log(ctx, common.LevelTrace, "Settings tab was requested", "tab", tabParam)

	tab, err := s.findTab(ctx, tabParam)
	if err != nil {
		return nil, err
	}

	modelView, err := tab.ModelHandler(w, r)
	if err != nil {
		return nil, err
	}

	modelView.View = tab.TemplatePrefix + "page.html"
	modelView.IsNew = true

	return modelView, nil
}

func (s *Server) getSettingsTab(w http.ResponseWriter, r *http.Request) (*ViewModel, error) {
	ctx := r.Context()

	tabID, err := common.StrPathArg(r, common.ParamTab)
	if err != nil {
		slog.ErrorContext(ctx, "Cannot retrieve tab from path", common.ErrAttr(err))
		// NOTE: we don't quit intentionally as this is a "soft" error
	}

	tab, err := s.findTab(ctx, tabID)
	if err != nil {
		return nil, err
	}

	modelView, err := tab.ModelHandler(w, r)
	if err != nil {
		return nil, err
	}

	modelView.View = tab.TemplatePrefix + "tab.html"
	modelView.IsNew = true

	return modelView, nil
}

func (s *Server) findTab(ctx context.Context, tabID string) (*SettingsTab, error) {
	var tab *SettingsTab

	if len(tabID) > 0 && len(s.SettingsTabs) > 0 {
		for _, t := range s.SettingsTabs {
			if t.ID == tabID {
				tab = t
				break
			}
		}

		if tab == nil {
			slog.ErrorContext(ctx, "Unknown or no active tab found", "tab", tabID)
		}
	}

	if tab == nil {
		if len(s.SettingsTabs) > 0 {
			tab = s.SettingsTabs[0]
		} else {
			slog.ErrorContext(ctx, "Configuration error", common.ErrAttr(errNoTabs))
			return nil, errNoTabs
		}
	}

	return tab, nil
}

func CreateTabViewModels(activeTabID string, tabs []*SettingsTab) []*SettingsTabViewModel {
	viewModels := make([]*SettingsTabViewModel, 0, len(tabs))
	for _, tab := range tabs {
		viewModels = append(viewModels, &SettingsTabViewModel{
			ID:           tab.ID,
			Name:         tab.Name,
			IsActive:     tab.ID == activeTabID,
			IconTemplate: tab.TemplatePrefix + "icon.html",
		})
	}
	return viewModels
}

func (s *Server) CreateSettingsCommonRenderContext(activeTabID string, user *dbgen.User) SettingsCommonRenderContext {
	viewModels := CreateTabViewModels(activeTabID, s.SettingsTabs)

	return SettingsCommonRenderContext{
		CsrfRenderContext: s.CreateCsrfContext(user),
		ActiveTabID:       activeTabID,
		Tabs:              viewModels,
		Email:             user.Email,
		UserID:            user.ID,
	}
}

func (s *Server) createGeneralSettingsModel(ctx context.Context, user *dbgen.User) *settingsGeneralRenderContext {
	return &settingsGeneralRenderContext{
		SettingsCommonRenderContext: s.CreateSettingsCommonRenderContext(common.GeneralEndpoint, user),
		Name:                        user.Name,
	}
}

func (s *Server) getGeneralSettings(w http.ResponseWriter, r *http.Request) (*ViewModel, error) {
	ctx := r.Context()
	user, err := s.SessionUser(ctx, s.Session(w, r))
	if err != nil {
		return nil, err
	}

	renderCtx := s.createGeneralSettingsModel(ctx, user)

	return &ViewModel{
		Model:       renderCtx,
		View:        "",
		AuditEvents: singleAuditEvents(newAccessAuditLogEvent(user, db.TableNameUsers, int64(user.ID), user.Name, common.SettingsEndpoint)),
	}, nil
}

func (s *Server) editEmail(w http.ResponseWriter, r *http.Request) (*ViewModel, error) {
	ctx := r.Context()
	sess := s.Session(w, r)
	user, err := s.SessionUser(ctx, sess)
	if err != nil {
		return nil, err
	}

	renderCtx := s.createGeneralSettingsModel(ctx, user)
	renderCtx.EditEmail = true
	renderCtx.Email = ""
	renderCtx.TwoFactorEmail = common.MaskEmail(user.Email, '*')

	code := twoFactorCode()
	location := r.Header.Get(s.CountryCodeHeader.Value())

	result, err := s.Sessions.IssueEmailChangeChallenge(ctx, sess, code, s.TwoFactorDuration, maxFailedAttempts)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to issue email-change challenge", common.ErrAttr(err))
		renderCtx.ErrorMessage = "Failed to start email verification. Please try again."
	} else if result != nil && result.Outcome == session.TransitionAttemptsExhausted {
		renderCtx.ErrorMessage = emailChangeAttemptsExhaustedMessage
	} else if issuedAuthority, ok := challengeResultAuthority(result, session.ChallengeKindEmailChange); !ok {
		renderCtx.ErrorMessage = "Failed to start email verification. Please try again."
	} else if err := s.Mailer.SendTwoFactor(ctx, issuedAuthority.ChallengeEmail, code, r.UserAgent(), location, false); err != nil {
		slog.ErrorContext(ctx, "Failed to send email message", common.ErrAttr(err))
		renderCtx.ErrorMessage = "Failed to send verification code. Please try again."
	} else {
		renderCtx.TwoFactorEmail = common.MaskEmail(issuedAuthority.ChallengeEmail, '*')
	}

	return &ViewModel{Model: renderCtx, View: settingsGeneralFormTemplate, IsNew: false}, nil
}

func (s *Server) putGeneralSettings(w http.ResponseWriter, r *http.Request) (*ViewModel, error) {
	ctx := r.Context()
	sess := s.Session(w, r)
	user, err := s.SessionUser(ctx, sess)
	if err != nil {
		return nil, err
	}

	err = r.ParseForm()
	if err != nil {
		slog.ErrorContext(ctx, "Failed to read request body", common.ErrAttr(err))
		return nil, ErrInvalidRequestArg
	}

	formName := strings.TrimSpace(r.FormValue(common.ParamName))
	formEmail := r.FormValue(common.ParamEmail)

	renderCtx := s.createGeneralSettingsModel(ctx, user)
	renderCtx.VerifyNewEmail = r.FormValue(common.ParamVerifyNewEmail) == "true"
	if !renderCtx.VerifyNewEmail {
		formEmail = strings.TrimSpace(formEmail)
	}
	renderCtx.EditEmail = renderCtx.VerifyNewEmail || ((len(formEmail) > 0) && (formEmail != user.Email) && ((len(formName) == 0) || (formName == user.Name)))

	anyChange := false

	if renderCtx.EditEmail {
		renderCtx.Email = formEmail
		renderCtx.TwoFactorEmail = common.MaskEmail(user.Email, '*')
		if renderCtx.VerifyNewEmail {
			renderCtx.TwoFactorEmail = common.MaskEmail(formEmail, '*')
		}

		if !renderCtx.VerifyNewEmail {
			if err := s.EmailVerifier.VerifyEmail(ctx, formEmail); err != nil {
				slog.WarnContext(ctx, "Failed to validate email format", common.ErrAttr(err))
				renderCtx.EmailError = "Email address is not valid."
				return &ViewModel{Model: renderCtx, View: settingsGeneralFormTemplate, IsNew: false}, nil
			}
		}

		code := strings.TrimSpace(r.FormValue(common.ParamVerificationCode))
		var result *session.ChallengeResult
		var newCode string
		if renderCtx.VerifyNewEmail {
			result, err = s.Sessions.ConsumeEmailChangeChallenge(ctx, sess, code, formEmail, maxFailedAttempts)
		} else {
			newCode = twoFactorCode()
			for newCode == code {
				newCode = twoFactorCode()
			}
			result, err = s.Sessions.AdvanceEmailChangeChallenge(ctx, sess, code, formEmail, newCode, s.TwoFactorDuration, maxFailedAttempts)
		}
		if err != nil {
			return nil, err
		}
		if result != nil && result.Outcome == session.TransitionCancelled {
			slog.WarnContext(ctx, "Cancelled email change with modified destination", "userID", user.ID)
			renderCtx = s.createGeneralSettingsModel(ctx, user)
			renderCtx.ErrorMessage = "Email change cancelled. Please start again."
			return &ViewModel{Model: renderCtx, View: settingsGeneralFormTemplate, IsNew: false}, nil
		}
		if result == nil || result.Outcome != session.TransitionSucceeded || result.Session == nil {
			if result != nil && result.Authority.ChallengeEmail != "" {
				renderCtx.TwoFactorEmail = common.MaskEmail(result.Authority.ChallengeEmail, '*')
			}
			if result != nil && result.Outcome == session.TransitionAttemptsExhausted {
				renderCtx.TwoFactorError = emailChangeAttemptsExhaustedMessage
			} else if result != nil && result.Outcome == session.TransitionExpired {
				renderCtx.TwoFactorError = "Code has expired. Cancel and start the email change again."
			} else {
				renderCtx.TwoFactorError = "Code is not valid."
			}
			return &ViewModel{Model: renderCtx, View: settingsGeneralFormTemplate, IsNew: false}, nil
		}
		sess = result.Session
		if !renderCtx.VerifyNewEmail {
			authority, ok := challengeResultAuthority(result, session.ChallengeKindEmailChangeNew)
			if !ok {
				return nil, session.ErrInvalidTransitionResult
			}
			renderCtx.VerifyNewEmail = true
			renderCtx.Email = authority.ChallengeEmail
			renderCtx.TwoFactorEmail = common.MaskEmail(authority.ChallengeEmail, '*')
			location := r.Header.Get(s.CountryCodeHeader.Value())
			if err := s.Mailer.SendTwoFactor(ctx, authority.ChallengeEmail, newCode, r.UserAgent(), location, false); err != nil {
				slog.ErrorContext(ctx, "Failed to send new-email verification code", common.ErrAttr(err))
				renderCtx.ErrorMessage = "Failed to send verification code. Cancel and start the email change again."
			}
			return &ViewModel{Model: renderCtx, View: settingsGeneralFormTemplate, IsNew: false}, nil
		}
		if result.Email == "" {
			return nil, session.ErrInvalidTransitionResult
		}
		formEmail = result.Email

		anyChange = (len(formEmail) > 0) && (formEmail != user.Email)
	} else /*edit name only*/ {
		renderCtx.Name = formName

		if formName != user.Name {
			if (len(formName) > 0) && (len(formName) < 3) {
				renderCtx.NameError = "Please use a longer name."
				return &ViewModel{Model: renderCtx, View: settingsGeneralFormTemplate, IsNew: false}, nil
			}

			if !isUserNameValid(formName) {
				renderCtx.NameError = userNameErrorMessage
				return &ViewModel{Model: renderCtx, View: settingsGeneralFormTemplate, IsNew: false}, nil
			}
		}

		anyChange = (len(formName) > 0) && (formName != user.Name)
	}

	var auditEvent *common.AuditLogEvent
	if anyChange {
		emailToUpdate := user.Email
		if renderCtx.EditEmail {
			emailToUpdate = formEmail
		}
		if auditEvent, err = s.Store.Impl().UpdateUser(ctx, user, renderCtx.Name, emailToUpdate, user.Email); err == nil {
			renderCtx.SuccessMessage = "Settings were updated."
			renderCtx.EditEmail = false
			renderCtx.VerifyNewEmail = false
			_ = sess.Set(ctx, session.KeyUserName, renderCtx.Name)
			if emailToUpdate != user.Email {
				renderCtx.Email = emailToUpdate
			}
		} else {
			renderCtx.ErrorMessage = "Failed to update settings. Please try again."
		}
	}

	return &ViewModel{Model: renderCtx, View: settingsGeneralFormTemplate, AuditEvents: singleAuditEvents(auditEvent), IsNew: false}, nil
}

func (s *Server) deleteAccount(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	user, err := s.SessionUser(ctx, s.Session(w, r))
	if err != nil {
		s.RedirectError(http.StatusUnauthorized, w, r)
		return
	}

	if (s.AdminEmail != nil) && strings.EqualFold(s.AdminEmail.Value(), user.Email) {
		slog.WarnContext(ctx, "Cannot delete admin user", "userID", user.ID, "email", user.Email)
		s.RedirectError(http.StatusForbidden, w, r)
		return
	}

	const (
		scheduleBuffer   = 5 * time.Minute
		immediateTimeout = scheduleBuffer - 1*time.Minute
	)
	request := &AsyncTaskDeleteAccount{}
	if ip, ok := ctx.Value(common.RateLimitKeyContextKey).(netip.Addr); ok && ip.IsValid() {
		request.RequesterIP = common.MaskIPAddress(ip).String()
	}
	if hash, ok := ctx.Value(common.SessionHashContextKey).(common.SessionHash); ok {
		request.SessionHash = hash.String()
	}
	task, err := s.Store.Impl().CreateNewAsyncTask(ctx, request, DeleteAccountHandlerID, user, time.Now().UTC().Add(scheduleBuffer), "")
	if err != nil {
		slog.ErrorContext(ctx, "Failed to create account deletion task", "userID", user.ID, common.ErrAttr(err))
		s.RedirectError(http.StatusInternalServerError, w, r)
		return
	}

	s.Sessions.ClearCookie(w, r)
	common.Redirect(s.RelURL(common.LoginEndpoint), http.StatusOK, w, r)

	go func(bctx context.Context) {
		handlerCtx, cancel := context.WithTimeout(bctx, immediateTimeout)
		defer cancel()
		if err := s.AsyncTasks.Execute(handlerCtx, task); err != nil {
			slog.ErrorContext(bctx, "Failed to execute account deletion task", "taskID", db.UUIDToString(task.ID), common.ErrAttr(err))
		}
	}(common.CopyTraceID(ctx, context.Background()))
}

func (s *Server) createAPIKeysSettingsModel(ctx context.Context, user *dbgen.User, limits apiKeyLimits) *settingsAPIKeysRenderContext {
	commonCtx := s.CreateSettingsCommonRenderContext(common.APIKeysEndpoint, user)

	keys, expiredKeys, err := s.Store.Impl().RetrieveUserAPIKeysWithExpired(ctx, user.ID, recentExpiredAPIKeysLimit)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to retrieve user API keys", common.ErrAttr(err))
		commonCtx.ErrorMessage = "Could not load API keys."
	}

	renderCtx := &settingsAPIKeysRenderContext{
		SettingsCommonRenderContext: commonCtx,
		CanCreatePortalAPIKeys:      limits.canCreatePortalAPIKeys,
		Keys:                        make([]*userAPIKey, 0, len(keys)),
		ExpiredKeys:                 make([]*userAPIKey, 0, len(expiredKeys)),
	}

	var orgNames map[int32]string
	if orgs, err := s.Store.Impl().RetrieveUserOrganizations(ctx, user.ID); err == nil {
		renderCtx.Orgs = orgsToUserOrgs(orgs, s.IDHasher)
		orgNames = make(map[int32]string, len(orgs))
		for _, org := range orgs {
			orgNames[org.Organization.ID] = org.Organization.Name
		}
	}

	s.populateAPIKeysSettings(ctx, renderCtx, keys, expiredKeys, orgNames, time.Now().UTC())
	return renderCtx
}

func (s *Server) populateAPIKeysSettings(ctx context.Context, renderCtx *settingsAPIKeysRenderContext, keys, expiredKeys []*dbgen.APIKey, orgNames map[int32]string, now time.Time) {
	var newlyExpired []*dbgen.APIKey
	for _, key := range keys {
		if !key.Enabled.Bool || !key.ExpiresAt.Valid {
			continue
		}
		if !key.ExpiresAt.Time.After(now) {
			if key.ExpiresAt.InfinityModifier == pgtype.Finite {
				newlyExpired = append(newlyExpired, key)
			}
			continue
		}
		userKey := apiKeyToUserAPIKey(key, now, s.IDHasher)
		userKey.OrgName = orgNames[key.OrgID.Int32]
		if orgNames != nil && key.OrgID.Valid && userKey.OrgName == "" {
			slog.ErrorContext(ctx, "Organization name not found for API key", "keyID", key.ID, "orgID", key.OrgID.Int32)
		}
		renderCtx.Keys = append(renderCtx.Keys, userKey)
	}

	// Both lists arrive newest first, and keys that expired during the request are newer than the existing history.
	history := append(newlyExpired, expiredKeys...)
	for _, key := range history[:min(len(history), recentExpiredAPIKeysLimit)] {
		renderCtx.ExpiredKeys = append(renderCtx.ExpiredKeys, &userAPIKey{
			Name:       key.Name,
			Scope:      apiKeyScopeName(key.Scope),
			ReadOnly:   key.Readonly,
			OrgName:    orgNames[key.OrgID.Int32],
			LastUsedAt: formatAPIKeyDate(key.LastUsedAt),
			Expired:    true,
			ExpiresAt:  formatAPIKeyDate(key.ExpiresAt),
		})
	}
}

func (s *Server) getAPIKeysSettings(w http.ResponseWriter, r *http.Request) (*ViewModel, error) {
	ctx := r.Context()
	user, err := s.SessionUser(ctx, s.Session(w, r))
	if err != nil {
		return nil, err
	}

	limits := s.apiKeyLimits(ctx, user, false /*skip cache*/)
	renderCtx := s.createAPIKeysSettingsModel(ctx, user, limits)

	return &ViewModel{
		Model:       renderCtx,
		AuditEvents: singleAuditEvents(newAccessAuditLogEvent(user, db.TableNameAPIKeys, int64(user.ID), user.Name, common.SettingsEndpoint)),
	}, nil
}

func apiKeyDaysFromParam(ctx context.Context, param string) int {
	param = strings.ToLower(strings.TrimSpace(param))
	if param == common.ParamNever {
		return apiKeyNeverExpireDays
	}

	i, err := strconv.Atoi(param)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to convert days", "value", param, common.ErrAttr(err))
		return 30
	}

	switch i {
	case 1, 30, 90, 180, 365:
		return i
	default:
		return 30
	}
}

func isAPIKeyNeverExpires(period time.Duration) bool {
	return period >= time.Duration(apiKeyNeverExpireDays)*24*time.Hour
}

// NOTE: ReferenceID logic should stay the same forever for correct deduplication in DB
func apiKeyExpirationReference(id int32) string {
	return fmt.Sprintf("apikey/%v/expiration", id)
}

func createAPIKeyExpirationNotification(key *dbgen.APIKey, userKey *userAPIKey) *common.ScheduledNotification {
	prefixLen := 4 + len(db.APIKeyPrefix)

	return &common.ScheduledNotification{
		ReferenceID: apiKeyExpirationReference(key.ID),
		UserID:      key.UserID.Int32,
		Subject:     fmt.Sprintf("[%s] Your API key will expire soon", common.PrivateCaptcha),
		Data: &email.APIKeyExpirationContext{
			APIKeyContext: email.APIKeyContext{
				APIKeyName:         key.Name,
				APIKeyPrefix:       userKey.Secret[0:min(prefixLen, len(userKey.Secret))],
				APIKeySettingsPath: fmt.Sprintf("%s?%s=%s&%s", common.SettingsEndpoint, common.ParamTab, common.APIKeysEndpoint, apiKeyEmailUTM),
				UTM:                apiKeyEmailUTM,
			},
			ExpireDays: apiKeyExpirationNotificationDays,
		},
		DateTime:     key.ExpiresAt.Time.AddDate(0, 0, -apiKeyExpirationNotificationDays),
		TemplateHash: email.APIKeyExpirationTemplate.Hash(),
		Condition:    common.NotificationWithSubscription,
	}
}

// NOTE: ReferenceID logic should stay the same forever for correct deduplication in DB
func apiKeyExpiredReference(id int32) string {
	return fmt.Sprintf("apikey/%v/expired", id)
}

func createAPIKeyExpiredNotification(key *dbgen.APIKey, userKey *userAPIKey) *common.ScheduledNotification {
	prefixLen := 4 + len(db.APIKeyPrefix)

	return &common.ScheduledNotification{
		ReferenceID: apiKeyExpiredReference(key.ID),
		UserID:      key.UserID.Int32,
		Subject:     fmt.Sprintf("[%s] Your API key has expired", common.PrivateCaptcha),
		Data: email.APIKeyContext{
			APIKeyName:         key.Name,
			APIKeyPrefix:       userKey.Secret[0:min(prefixLen, len(userKey.Secret))],
			APIKeySettingsPath: fmt.Sprintf("%s?%s=%s&%s", common.SettingsEndpoint, common.ParamTab, common.APIKeysEndpoint, apiKeyEmailUTM),
			UTM:                apiKeyEmailUTM,
		},
		DateTime:     key.ExpiresAt.Time,
		TemplateHash: email.APIKeyExpiredTemplate.Hash(),
		Condition:    common.NotificationWithSubscription,
	}
}

func checkAPIKeyNameValid(ctx context.Context, name string) bool {
	const allowedPunctuation = "-_.()[]"

	for i, r := range name {
		switch {
		case unicode.IsLetter(r):
			continue
		case unicode.IsDigit(r):
			continue
		case unicode.IsSpace(r):
			continue
		case strings.ContainsRune(allowedPunctuation, r):
			continue
		default:
			slog.WarnContext(ctx, "Name contains invalid characters", "position", i, "rune", r)
			return false
		}
	}

	return true
}

func parseAPIKeyScope(scope string) (dbgen.ApiKeyScope, bool, error) {
	switch scope {
	case apiKeyScopePortal + apiKeyReadWriteSuffix:
		return dbgen.ApiKeyScopePortal, false, nil
	case apiKeyScopePortal + apiKeyReadOnlySuffix:
		return dbgen.ApiKeyScopePortal, true, nil
	case apiKeyScopePuzzle:
		return dbgen.ApiKeyScopePuzzle, false, nil
	default:
		return dbgen.ApiKeyScopePuzzle, false, errInvalidAPIKeyScope
	}
}

func (s *Server) postAPIKeySettings(w http.ResponseWriter, r *http.Request) (*ViewModel, error) {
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

	limits := s.apiKeyLimits(ctx, user, true /*skip cache*/)
	renderCtx := s.createAPIKeysSettingsModel(ctx, user, limits)

	formName := strings.TrimSpace(r.FormValue(common.ParamName))
	if len(formName) < 3 {
		renderCtx.NameError = "Name is too short."
		renderCtx.CreateOpen = true
		return &ViewModel{Model: renderCtx, View: settingsAPIKeysContentTemplate, IsNew: false}, nil
	}

	if !checkAPIKeyNameValid(ctx, formName) {
		renderCtx.NameError = "Name contains invalid characters."
		renderCtx.CreateOpen = true
		return &ViewModel{Model: renderCtx, View: settingsAPIKeysContentTemplate, IsNew: false}, nil
	}

	if _, err := s.Store.Impl().FindUserAPIKeyByName(ctx, user, formName); err == nil {
		renderCtx.NameError = "API key with such name already exists."
		renderCtx.CreateOpen = true
		return &ViewModel{Model: renderCtx, View: settingsAPIKeysContentTemplate, IsNew: false}, nil
	}

	scopeStr := strings.TrimSpace(r.FormValue(common.ParamScope))
	scope, readOnly, err := parseAPIKeyScope(scopeStr)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to parse API Key scope", "scope", scopeStr, common.ErrAttr(err))
		renderCtx.WarningMessage = "Failed to create API key with invalid scope."
		return &ViewModel{Model: renderCtx, View: settingsAPIKeysContentTemplate, IsNew: false}, nil
	}

	if scope == dbgen.ApiKeyScopePortal && !limits.canCreatePortalAPIKeys {
		renderCtx.WarningMessage = "Your current subscription does not allow creating Portal API keys."
		return &ViewModel{
			Model: renderCtx,
			View:  settingsAPIKeysContentTemplate,
		}, nil
	}

	daysParam := strings.ToLower(strings.TrimSpace(r.FormValue(common.ParamDays)))
	if scope != dbgen.ApiKeyScopePuzzle && daysParam == common.ParamNever {
		slog.ErrorContext(ctx, "Never expiration is not allowed for portal API keys", "scope", scopeStr)
		renderCtx.WarningMessage = "Never expiration is only allowed for captcha verification keys."
		renderCtx.CreateOpen = true
		return &ViewModel{Model: renderCtx, View: settingsAPIKeysContentTemplate, IsNew: false}, nil
	}

	pgOrgID := db.InvalidInt
	var orgName string
	orgIDStr := strings.TrimSpace(r.FormValue(common.ParamOrg))
	if (orgIDStr != common.All) && (len(orgIDStr) > 0) {
		var orgID int
		var oerr error
		if orgID, oerr = s.IDHasher.Decrypt(orgIDStr); oerr == nil {
			var org *dbgen.Organization
			if org, _, oerr = s.Store.Impl().RetrieveUserOrganization(ctx, user, int32(orgID)); oerr == nil {
				pgOrgID = db.Int(org.ID)
				orgName = org.Name
			}
		}
		if oerr != nil {
			slog.ErrorContext(ctx, "Failed to retrieve user org", "orgID", orgIDStr, common.ErrAttr(oerr))
			renderCtx.OrgError = "Selected organization does not exist."
			renderCtx.CreateOpen = true
			return &ViewModel{Model: renderCtx, View: settingsAPIKeysContentTemplate, IsNew: false}, nil
		}
	}

	// current logic is that initial values will be set per plan and adjusted manually in DB if requested by customer
	rate, burst := limits.rateLimits(scope)
	days := apiKeyDaysFromParam(ctx, r.FormValue(common.ParamDays))
	tnow := time.Now().UTC()
	period := time.Duration(days) * 24 * time.Hour
	params := &dbgen.CreateAPIKeyParams{
		Name:              formName,
		ExpiresAt:         db.Timestampz(tnow.Add(period)),
		RequestsPerSecond: rate,
		RequestsBurst:     burst,
		Period:            period,
		Scope:             scope,
		Readonly:          readOnly,
		OrgID:             pgOrgID,
	}
	newKey, auditEvent, err := s.Store.Impl().CreateAPIKey(ctx, user, params)
	if err == nil {
		userKey := apiKeyToUserAPIKey(newKey, tnow, s.IDHasher)
		userKey.OrgName = orgName
		userKey.Secret = db.UUIDToSecret(newKey.ExternalID)
		renderCtx.Keys = append(renderCtx.Keys, userKey)
		renderCtx.SuccessMessage = "API Key created successfully."

		go common.RunAdHocFunc(common.CopyTraceID(ctx, context.Background()), func(bctx context.Context) error {
			return s.createAPIKeyExpiryNotifications(bctx, newKey, userKey)
		})
	} else {
		slog.ErrorContext(ctx, "Failed to create API key", common.ErrAttr(err))
		renderCtx.ErrorMessage = "Failed to create API key. Please try again."
	}

	return &ViewModel{Model: renderCtx, View: settingsAPIKeysContentTemplate, AuditEvents: singleAuditEvents(auditEvent), IsNew: false}, nil
}

type apiKeyLimits struct {
	requestsPerSecond      float64
	minBurst               int32
	canCreatePortalAPIKeys bool
}

func (s *Server) apiKeyLimits(ctx context.Context, user *dbgen.User, skipCache bool) apiKeyLimits {
	limits := apiKeyLimits{
		requestsPerSecond: 1,
		minBurst:          5,
	}
	if !user.SubscriptionID.Valid {
		return limits
	}

	limits.minBurst = 20
	subscription, err := s.Store.Impl().RetrieveSubscription(ctx, user.SubscriptionID.Int32, skipCache)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to retrieve user subscription", "userID", user.ID, common.ErrAttr(err))
		return limits
	}
	plan, err := s.PlanService.FindPlan(subscription.ExternalProductID, subscription.ExternalPriceID, s.Stage,
		db.IsInternalSubscription(subscription.Source))
	if err != nil {
		slog.ErrorContext(ctx, "Failed to find billing plan for subscription", "subscriptionID", subscription.ID, common.ErrAttr(err))
		return limits
	}

	trial := s.PlanService.IsSubscriptionTrialing(subscription.Status)
	limits.requestsPerSecond = plan.APIRequestsPerSecond(trial)
	limits.canCreatePortalAPIKeys = s.isEnterprise() && s.PlanService.IsSubscriptionActive(subscription.Status) &&
		plan.SupportsPortalAPIKeys(trial)
	return limits
}

func (limits apiKeyLimits) rateLimits(scope dbgen.ApiKeyScope) (float64, int32) {
	rate := limits.requestsPerSecond
	if scope != dbgen.ApiKeyScopePuzzle {
		rate = max(1.0, math.Ceil(math.Log(rate)))
	}
	return rate, max(limits.minBurst, int32(rate*5))
}

func (s *Server) createAPIKeyExpiryNotifications(ctx context.Context, key *dbgen.APIKey, userKey *userAPIKey) error {
	if isAPIKeyNeverExpires(key.Period) {
		return nil
	}

	var errs []error
	minNotificationDate := time.Now().UTC().AddDate(0, 0, apiKeyExpirationNotificationDays)
	if key.ExpiresAt.Valid && key.ExpiresAt.Time.After(minNotificationDate) {
		if _, err := s.Store.Impl().CreateUserNotification(ctx, createAPIKeyExpirationNotification(key, userKey)); err != nil && !errors.Is(err, db.ErrAlreadyExists) {
			errs = append(errs, err)
		}
	}

	if _, err := s.Store.Impl().CreateUserNotification(ctx, createAPIKeyExpiredNotification(key, userKey)); err != nil && !errors.Is(err, db.ErrAlreadyExists) {
		errs = append(errs, err)
	}

	if len(errs) == 0 {
		return nil
	}

	return errors.Join(errs...)
}

func (s *Server) rotateAPIKey(w http.ResponseWriter, r *http.Request) (*ViewModel, error) {
	ctx := r.Context()
	user, err := s.SessionUser(ctx, s.Session(w, r))
	if err != nil {
		return nil, err
	}

	keyID, value, err := common.IntPathArg(r, common.ParamKey, s.IDHasher)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to parse key path parameter", "value", value)
		return nil, ErrInvalidPathArg
	}

	key, auditEvent, err := s.Store.Impl().RotateAPIKey(ctx, user, keyID)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to rotate the API key", "keyID", keyID, common.ErrAttr(err))
		return nil, err
	}

	userKey := apiKeyToUserAPIKey(key, time.Now().UTC(), s.IDHasher)
	userKey.Secret = db.UUIDToSecret(key.ExternalID)

	if key.OrgID.Valid {
		if org, _, err := s.Store.Impl().RetrieveUserOrganization(ctx, user, key.OrgID.Int32); err == nil {
			userKey.OrgName = org.Name
		}
	}

	go common.RunAdHocFunc(common.CopyTraceID(ctx, context.Background()), func(bctx context.Context) error {
		var anyError error
		if err := s.deleteAPIKeyExpiryNotifications(bctx, user, keyID); err != nil {
			anyError = err
		}
		if err := s.createAPIKeyExpiryNotifications(bctx, key, userKey); err != nil {
			anyError = err
		}

		return anyError
	})

	return &ViewModel{Model: userKey, View: apiKeyRowTemplate, AuditEvents: singleAuditEvents(auditEvent), IsNew: false}, nil
}

func (s *Server) deleteAPIKey(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	user, err := s.SessionUser(ctx, s.Session(w, r))
	if err != nil {
		s.RedirectError(http.StatusUnauthorized, w, r)
		return
	}

	keyID, value, err := common.IntPathArg(r, common.ParamKey, s.IDHasher)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to parse key path parameter", "value", value, common.ErrAttr(err))
		s.RedirectError(http.StatusBadRequest, w, r)
		return
	}

	if auditEvent, err := s.Store.Impl().DeleteAPIKey(ctx, user, keyID); err != nil {
		slog.ErrorContext(ctx, "Failed to delete the API key", "keyID", keyID, common.ErrAttr(err))
		http.Error(w, "", http.StatusInternalServerError)
		return
	} else {
		s.Store.AuditLog().RecordEvent(ctx, auditEvent, common.AuditLogSourcePortal)
	}

	go common.RunAdHocFunc(common.CopyTraceID(ctx, context.Background()), func(bctx context.Context) error {
		return s.deleteAPIKeyExpiryNotifications(bctx, user, keyID)
	})

	w.WriteHeader(http.StatusOK)
}

func (s *Server) deleteAPIKeyExpiryNotifications(ctx context.Context, user *dbgen.User, keyID int32) error {
	var errs []error
	if err := s.Store.Impl().DeletePendingUserNotification(ctx, user, apiKeyExpirationReference(keyID)); err != nil {
		errs = append(errs, err)
	}
	if err := s.Store.Impl().DeletePendingUserNotification(ctx, user, apiKeyExpiredReference(keyID)); err != nil {
		errs = append(errs, err)
	}

	if len(errs) == 0 {
		return nil
	}

	return errors.Join(errs...)
}

func (s *Server) getAccountStats(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	user, err := s.SessionUser(ctx, s.Session(w, r))
	if err != nil {
		http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
		return
	}

	timeFrom := time.Now().UTC().AddDate(-1 /*years*/, 0 /*months*/, 0 /*days*/).Truncate(24 * time.Hour)

	response, err := s.BuildAccountStatsResponse(ctx, user.ID, timeFrom)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to retrieve account stats", common.ErrAttr(err))
	}

	if response == nil {
		response = &AccountStatsResponse{
			Series: []*AccountStatsSeries{},
			Data:   []*AccountStatsPoint{},
		}
	}

	common.SendJSONResponse(ctx, w, response, common.NoCacheHeaders)
}

func (s *Server) BuildAccountStatsResponse(ctx context.Context, userID int32, timeFrom time.Time) (*AccountStatsResponse, error) {
	stats, err := s.TimeSeries.RetrieveAccountStats(ctx, userID, timeFrom)
	if err != nil {
		return nil, err
	}
	return s.buildAccountStatsResponse(ctx, userID, stats), nil
}

func (s *Server) BuildAccountStatsResponseByPeriod(ctx context.Context, userID int32, timeFrom time.Time, period common.TimePeriod) (*AccountStatsResponse, error) {
	stats, err := s.TimeSeries.RetrieveAccountStatsByPeriod(ctx, userID, timeFrom, period)
	if err != nil {
		return nil, err
	}
	return s.buildAccountStatsResponse(ctx, userID, stats), nil
}

func (s *Server) buildAccountStatsResponse(ctx context.Context, userID int32, stats []*common.OrgTimeCount) *AccountStatsResponse {
	dataRaw := make([]*AccountStatsRawPoint, 0, len(stats))
	orgIDs := make(map[int32]struct{}, len(stats))

	anyNonZero := false
	for _, st := range stats {
		if st.Count > 0 {
			anyNonZero = true
		}
		dataRaw = append(dataRaw, &AccountStatsRawPoint{OrgID: st.OrgID, Date: st.Timestamp.Unix(), Value: int(st.Count)})
		orgIDs[st.OrgID] = struct{}{}
	}

	seriesIndex := make(map[int32]int, len(orgIDs))
	seriesList := make([]*AccountStatsSeries, 0, len(orgIDs))

	var orgNames map[int32]string
	if orgs, err := s.Store.Impl().RetrieveUserOrganizations(ctx, userID); err == nil {
		orgNames = make(map[int32]string, len(orgs))
		for _, org := range orgs {
			orgID := org.Organization.ID
			orgName := org.Organization.Name
			orgNames[orgID] = orgName
			if _, ok := orgIDs[orgID]; ok {
				index := len(seriesList)
				seriesIndex[orgID] = index
				seriesList = append(seriesList, &AccountStatsSeries{Name: orgName, Index: index})
			} else {
				slog.WarnContext(ctx, "Organization found in user data but missing from usage statistics", "orgID", orgID)
			}
		}
	} else {
		slog.ErrorContext(ctx, "Failed to retrieve user organizations for account stats", common.ErrAttr(err))
	}

	unknownCount := 0
	for orgID := range orgIDs {
		if _, ok := seriesIndex[orgID]; ok {
			continue
		}
		unknownCount++
		name := orgNames[orgID]
		if name == "" {
			name = fmt.Sprintf(unknownOrgNameFormat, unknownCount)
		}
		index := len(seriesList)
		seriesIndex[orgID] = index
		seriesList = append(seriesList, &AccountStatsSeries{Name: name, Index: index})
	}

	data := make([]*AccountStatsPoint, 0, len(dataRaw))
	for _, pt := range dataRaw {
		if index, ok := seriesIndex[pt.OrgID]; ok {
			data = append(data, &AccountStatsPoint{Date: pt.Date, Value: pt.Value, Series: index})
		} else {
			slog.WarnContext(ctx, "Skipping account stats point without series mapping", "orgID", pt.OrgID, "date", pt.Date, "value", pt.Value)
		}
	}

	// we want to show "No data available" on the client
	if !anyNonZero {
		data = []*AccountStatsPoint{}
		seriesList = []*AccountStatsSeries{}
	}

	return &AccountStatsResponse{
		Series: seriesList,
		Data:   data,
	}
}

func (s *Server) createUsageSettingsModel(ctx context.Context, user *dbgen.User, orgs []*dbgen.GetUserOrganizationsRow) *settingsUsageRenderContext {
	const maxUsageStatsOrganizations = 50

	renderCtx := &settingsUsageRenderContext{
		SettingsCommonRenderContext: s.CreateSettingsCommonRenderContext(common.UsageEndpoint, user),
	}

	count := 0
	for _, org := range orgs {
		if org.Level == dbgen.AccessLevelOwner {
			count++
		}
	}
	renderCtx.OrgsCount = count

	statsOrgs := orgs[:min(len(orgs), maxUsageStatsOrganizations)]
	orgIDs := make([]int32, 0, len(statsOrgs))
	for _, org := range statsOrgs {
		orgIDs = append(orgIDs, org.Organization.ID)
	}

	if stats, err := s.Store.Impl().RetrieveOrganizationStats(ctx, user.ID, orgIDs); err == nil {
		statsByOrgID := make(map[int32]*dbgen.GetOrganizationStatsRow, len(stats))
		for _, stat := range stats {
			statsByOrgID[stat.OrgID] = stat
		}
		renderCtx.OrganizationStats = make([]*organizationUsageStats, 0, len(statsOrgs))
		for _, org := range statsOrgs {
			if stat, ok := statsByOrgID[org.Organization.ID]; ok {
				renderCtx.OrganizationStats = append(renderCtx.OrganizationStats, &organizationUsageStats{
					ID:         s.IDHasher.Encrypt(int(org.Organization.ID)),
					Name:       org.Organization.Name,
					Members:    int(stat.Members),
					Properties: int(stat.Properties),
					Forms:      int(stat.Forms),
					Rules:      int(stat.Rules),
				})
			}
		}
	} else {
		slog.ErrorContext(ctx, "Failed to retrieve organization usage statistics", common.ErrAttr(err))
	}

	if count, err := s.Store.Impl().RetrieveUserPropertiesCount(ctx, user.ID); err == nil {
		renderCtx.PropertiesCount = int(count)
	}

	if count, err := s.Store.Impl().RetrieveUserFormsCount(ctx, user.ID); err == nil {
		renderCtx.FormsCount = int(count)
	}

	if user.SubscriptionID.Valid {
		subscription, err := s.Store.Impl().RetrieveSubscription(ctx, user.SubscriptionID.Int32, false /*skip cache*/)
		if err != nil {
			slog.ErrorContext(ctx, "Failed to retrieve user subscription for usage tab", common.ErrAttr(err))
			renderCtx.ErrorMessage = "Could not load subscription details for usage limits."
		} else {
			renderCtx.Limit, _ = s.SubscriptionLimits.RequestsLimit(ctx, subscription)
			renderCtx.IncludedPropertiesCount, _ = s.SubscriptionLimits.PropertiesLimit(ctx, subscription)
			renderCtx.IncludedOrgsCount, _ = s.SubscriptionLimits.OrgsLimit(ctx, subscription)
			renderCtx.IncludedFormsCount, _ = s.SubscriptionLimits.FormsLimit(ctx, subscription)
		}
	} else {
		slog.DebugContext(ctx, "User does not have a subscription", "tab", "usage", "userID", user.ID)
		renderCtx.WarningMessage = "You don't have an active subscription."
	}

	slog.DebugContext(ctx, "Retrieved user limits", "limit", renderCtx.Limit, "properties", renderCtx.IncludedPropertiesCount,
		"orgs", renderCtx.IncludedOrgsCount, "forms", renderCtx.IncludedFormsCount)

	if (renderCtx.Limit == 0) ||
		(renderCtx.IncludedOrgsCount == 0) ||
		(renderCtx.IncludedPropertiesCount == 0) ||
		(renderCtx.IncludedFormsCount == 0) {
		if len(renderCtx.WarningMessage) == 0 {
			renderCtx.WarningMessage = "Could not determine usage limits from your plan."
		}
	}

	if (s.LicenseService != nil) && !s.LicenseService.IsRegistered() && (len(renderCtx.WarningMessage) == 0) {
		renderCtx.WarningMessage = "This instance is running without a license."
	}

	return renderCtx
}

func (s *Server) getUsageSettings(w http.ResponseWriter, r *http.Request) (*ViewModel, error) {
	ctx := r.Context()

	user, err := s.SessionUser(ctx, s.Session(w, r))
	if err != nil {
		return nil, err
	}

	orgs, err := s.Store.Impl().RetrieveUserOrganizations(ctx, user.ID)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to retrieve user organizations for usage settings", common.ErrAttr(err))
	}
	ownedOrgs := make([]*dbgen.GetUserOrganizationsRow, 0, len(orgs))
	for _, org := range orgs {
		if org.Level == dbgen.AccessLevelOwner {
			ownedOrgs = append(ownedOrgs, org)
		}
	}
	renderCtx := s.createUsageSettingsModel(ctx, user, ownedOrgs)

	return &ViewModel{Model: renderCtx}, nil
}

func (s *Server) createNotificationsSettingsModel(ctx context.Context, user *dbgen.User) *settingsNotificationsRenderContext {
	renderCtx := &settingsNotificationsRenderContext{
		SettingsCommonRenderContext: s.CreateSettingsCommonRenderContext(common.NotificationsEndpoint, user),
		UserEmail:                   user.Email,
	}

	settings, err := s.Store.Impl().RetrieveUserSettings(ctx, user.ID)
	if err != nil {
		if !errors.Is(err, db.ErrRecordNotFound) && !errors.Is(err, db.ErrNegativeCacheHit) {
			slog.ErrorContext(ctx, "Failed to retrieve user settings", "userID", user.ID, common.ErrAttr(err))
			renderCtx.ErrorMessage = "Could not load notification settings. Please try again."
		}
		return renderCtx
	}

	renderCtx.WeeklyReport = settings.WeeklyReport
	renderCtx.MonthlyReport = settings.MonthlyReport

	if settings.NotificationsEmail.Valid {
		renderCtx.ReportEmail = settings.NotificationsEmail.String
	}

	return renderCtx
}

func (s *Server) getNotificationsSettings(w http.ResponseWriter, r *http.Request) (*ViewModel, error) {
	ctx := r.Context()

	user, err := s.SessionUser(ctx, s.Session(w, r))
	if err != nil {
		return nil, err
	}

	renderCtx := s.createNotificationsSettingsModel(ctx, user)

	return &ViewModel{Model: renderCtx}, nil
}

func (s *Server) putNotificationsSettings(w http.ResponseWriter, r *http.Request) (*ViewModel, error) {
	ctx := r.Context()
	user, err := s.SessionUser(ctx, s.Session(w, r))
	if err != nil {
		return nil, err
	}

	if err := r.ParseForm(); err != nil {
		slog.ErrorContext(ctx, "Failed to parse form data", common.ErrAttr(err))
		return nil, ErrInvalidRequestArg
	}

	_, weeklyReport := r.Form[common.ParamWeeklyReport]
	_, monthlyReport := r.Form[common.ParamMonthlyReport]
	reportEmail := strings.TrimSpace(r.FormValue(common.ParamEmail))

	renderCtx := &settingsNotificationsRenderContext{
		SettingsCommonRenderContext: s.CreateSettingsCommonRenderContext(common.NotificationsEndpoint, user),
		WeeklyReport:                weeklyReport,
		MonthlyReport:               monthlyReport,
		ReportEmail:                 reportEmail,
		UserEmail:                   user.Email,
	}

	if len(reportEmail) > 0 {
		if err := s.EmailVerifier.VerifyEmail(ctx, reportEmail); err != nil {
			slog.WarnContext(ctx, "Email verification failed for notification settings", "userID", user.ID, common.ErrAttr(err))
			renderCtx.EmailError = "Invalid email address."
			return &ViewModel{
				Model: renderCtx,
				View:  settingsNotificationsFormTemplate,
				IsNew: false,
			}, nil
		}
	}

	params := &dbgen.UpsertUserSettingsParams{
		UserID:             user.ID,
		WeeklyReport:       weeklyReport,
		MonthlyReport:      monthlyReport,
		NotificationsEmail: pgtype.Text{String: reportEmail, Valid: len(reportEmail) > 0},
	}

	_, auditEvent, err := s.Store.Impl().UpsertUserSettings(ctx, params)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to save notification settings", common.ErrAttr(err))
		renderCtx.ErrorMessage = "Failed to save notification settings."
		return &ViewModel{
			Model: renderCtx,
			View:  settingsNotificationsFormTemplate,
			IsNew: false,
		}, nil
	}

	renderCtx.SuccessMessage = "Notification settings saved."

	return &ViewModel{
		Model:       renderCtx,
		View:        settingsNotificationsFormTemplate,
		AuditEvents: singleAuditEvents(auditEvent),
		IsNew:       false,
	}, nil
}
