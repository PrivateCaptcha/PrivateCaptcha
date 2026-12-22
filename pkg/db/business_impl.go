package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	dbgen "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/generated"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/rules"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/session"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"golang.org/x/net/publicsuffix"
)

const (
	// NOTE: this is the time during which changes to difficulty will propagate when we have multiple API nodes
	propertyTTL              = 1 * time.Hour
	formTTL                  = 1 * time.Hour
	organizationStatsTTL     = 5 * time.Minute
	apiKeyTTL                = 12 * time.Hour
	asyncTaskTTL             = 1 * time.Minute
	SubscriptionRefresh      = 10 * time.Minute
	MaxOrgPropertiesPageSize = 50
	MaxOrgSearchPageSize     = 50
	orgFormsCacheKeyStr      = "0"
	maxPropertyNameLength    = 255
	maxPropertyDomainLength  = 255
	formPropertyNameSuffix   = " (form)"
	MaxFormURLLength         = 1024
	organizationStatsCacheID = "settings"
)

var (
	invalidPropertyID int32 = -1
	invalidFormID     int32 = -1
)

type OrgPropertiesSort string

const (
	OrgPropertiesSortDateAscending  OrgPropertiesSort = "date_asc"
	OrgPropertiesSortDateDescending OrgPropertiesSort = "date_desc"
	OrgPropertiesSortNameAscending  OrgPropertiesSort = "name_asc"
	OrgPropertiesSortNameDescending OrgPropertiesSort = "name_desc"
)

var orgPropertiesSorts = [...]OrgPropertiesSort{
	OrgPropertiesSortDateAscending,
	OrgPropertiesSortDateDescending,
	OrgPropertiesSortNameAscending,
	OrgPropertiesSortNameDescending,
}

func ParseOrgPropertiesSort(value string) OrgPropertiesSort {
	sort := OrgPropertiesSort(value)
	switch sort {
	case OrgPropertiesSortDateAscending,
		OrgPropertiesSortDateDescending,
		OrgPropertiesSortNameAscending,
		OrgPropertiesSortNameDescending:
		return sort
	default:
		return OrgPropertiesSortDateAscending
	}
}

func (impl *BusinessStoreImpl) invalidateOrganizationStatsCache(ctx context.Context, userID int32) {
	_ = impl.cache.Delete(ctx, organizationStatsCacheKey(userID))
}

// NOTE: we must pass propertyID pointer non-nil ONLY in "public" APIs
func (impl *BusinessStoreImpl) invalidateOrgPropertiesCache(ctx context.Context, orgID int32, propertyID *int32) {
	for _, sort := range orgPropertiesSorts {
		cacheKey := orgPropertiesCacheKey(orgID, sort)

		if propertyID == nil {
			if properties, err := FetchCachedArray[dbgen.Property](ctx, impl.cache, cacheKey); err == nil {
				for _, property := range properties {
					impl.invalidatePropertyCache(ctx, property)
				}
			}
		} else if *propertyID > 0 {
			if property, err := FetchCachedOne[dbgen.Property](ctx, impl.cache, PropertyByIDCacheKey(*propertyID)); err == nil {
				impl.invalidatePropertyCache(ctx, property)
			}
		}

		_ = impl.cache.Delete(ctx, cacheKey)
	}
}

// NOTE: we must pass formID pointer non-nil ONLY in "public" APIs
func (impl *BusinessStoreImpl) invalidateOrgFormsCache(ctx context.Context, orgID int32, formID *int32) {
	cacheKey := OrgFormsCacheKey(orgID, orgFormsCacheKeyStr)

	if formID == nil {
		if forms, err := FetchCachedArray[dbgen.Form](ctx, impl.cache, cacheKey); err == nil {
			for _, form := range forms {
				impl.invalidateFormCache(ctx, form)
			}
		}
	} else if *formID > 0 {
		if form, err := FetchCachedOne[dbgen.Form](ctx, impl.cache, formByIDCacheKey(*formID)); err == nil {
			impl.invalidateFormCache(ctx, form)
		}
	}

	_ = impl.cache.Delete(ctx, cacheKey)
}

var (
	errTransactionCache     = errors.New("cache is not supported during transaction")
	errRulesNeedRebalancing = errors.New("rules need rebalancing")
	// shortcuts for nullable access levels
	nullAccessLevelNull  = dbgen.NullAccessLevel{Valid: false}
	nullAccessLevelOwner = dbgen.NullAccessLevel{Valid: true, AccessLevel: dbgen.AccessLevelOwner}
)

type txCacheArg struct {
	item    any
	ttl     time.Duration
	refresh time.Duration
}

type TxCache struct {
	cache   common.Cache[CacheKey, any]
	set     map[CacheKey]*txCacheArg
	del     map[CacheKey]struct{}
	missing map[CacheKey]struct{}
}

func NewTxCache(cache common.Cache[CacheKey, any]) *TxCache {
	return &TxCache{
		cache:   cache,
		set:     make(map[CacheKey]*txCacheArg),
		del:     make(map[CacheKey]struct{}),
		missing: make(map[CacheKey]struct{}),
	}
}

var _ common.Cache[CacheKey, any] = (*TxCache)(nil)

func (c *TxCache) LoadFrom(context.Context, io.Reader, time.Duration) error { return nil }
func (c *TxCache) SaveTo(context.Context, io.Writer, int) error             { return nil }

func (c *TxCache) HitRatio() float64 { return 0.0 }
func (c *TxCache) Missing() any {
	if c.cache != nil {
		return c.cache.Missing()
	}
	return nil
}
func (c *TxCache) Clear() {
	c.set = make(map[CacheKey]*txCacheArg)
	c.del = make(map[CacheKey]struct{})
	c.missing = make(map[CacheKey]struct{})
}
func (c *TxCache) GetWithRefresh(_ context.Context, _ CacheKey) (any, bool, error) {
	return nil, false, errTransactionCache
}
func (c *TxCache) Get(ctx context.Context, key CacheKey) (any, error) {
	if c.cache != nil {
		return c.cache.Get(ctx, key)
	}

	return nil, errTransactionCache
}
func (c *TxCache) GetEx(ctx context.Context, key CacheKey, loader common.CacheLoader[CacheKey, any]) (any, error) {
	v, err := loader.Load(ctx, key)
	if err != nil {
		return nil, err
	}
	if (c.cache != nil) && (v == c.cache.Missing()) {
		_ = c.SetMissing(ctx, key)
		return nil, ErrNegativeCacheHit
	}
	return v, nil
}
func (c *TxCache) SetMissing(ctx context.Context, key CacheKey) error {
	c.missing[key] = struct{}{}
	return nil
}
func (c *TxCache) Set(ctx context.Context, key CacheKey, t any) error {
	c.set[key] = &txCacheArg{item: t}
	return nil
}
func (c *TxCache) SetEx(ctx context.Context, key CacheKey, t any, ttl, refresh time.Duration) error {
	c.set[key] = &txCacheArg{item: t, ttl: ttl, refresh: refresh}
	return nil
}
func (c *TxCache) SetTTL(ctx context.Context, key CacheKey, ttl time.Duration) error {
	if item, ok := c.set[key]; ok {
		item.ttl = ttl
		return nil
	}
	return ErrRecordNotFound
}
func (c *TxCache) SetIfAbsent(ctx context.Context, key CacheKey, t any) error {
	if _, ok := c.set[key]; !ok {
		c.set[key] = &txCacheArg{item: t}
		return nil
	}
	return ErrRecordNotFound
}
func (c *TxCache) SetRefresh(ctx context.Context, key CacheKey, refresh time.Duration) error {
	if item, ok := c.set[key]; ok {
		item.refresh = refresh
		return nil
	}
	return ErrRecordNotFound
}
func (c *TxCache) Delete(ctx context.Context, key CacheKey) bool {
	c.del[key] = struct{}{}
	return true
}

func (c *TxCache) Commit(ctx context.Context) {
	if c.cache == nil {
		return
	}

	for key := range c.del {
		if deleted := c.cache.Delete(ctx, key); !deleted {
			slog.WarnContext(ctx, "Cache item to delete was not found", "key", key)
		}
	}

	for key := range c.missing {
		if err := c.cache.SetMissing(ctx, key); err != nil {
			slog.ErrorContext(ctx, "Failed to set missing in cache", "key", key, common.ErrAttr(err))
		}
	}

	for key, value := range c.set {
		var err error
		if (value.ttl > 0) || (value.refresh > 0) {
			ttl := DefaultCacheTTL
			if value.ttl > 0 {
				ttl = value.ttl
			}
			refresh := defaultCacheRefresh
			if value.refresh > 0 {
				refresh = value.refresh
			}
			err = c.cache.SetEx(ctx, key, value.item, ttl, refresh)
		} else {
			err = c.cache.Set(ctx, key, value.item)
		}
		if err != nil {
			slog.ErrorContext(ctx, "Failed to set in cache", "key", key, common.ErrAttr(err))
		}
	}
}

type BusinessStoreImpl struct {
	querier        dbgen.Querier
	cache          common.Cache[CacheKey, any]
	serviceDomains []string
}

func storedSession(
	sessionID string,
	state dbgen.SessionState,
	version int32,
	userID pgtype.Int4,
	data []byte,
	expiresAt pgtype.Timestamptz,
	challengeKind dbgen.NullSessionChallengeKind,
	challengeEmail pgtype.Text,
	registrationRequiresVerification pgtype.Bool,
) *session.StoredSession {
	return &session.StoredSession{
		SessionID:          sessionID,
		State:              session.State(state),
		Version:            version,
		UserID:             userID.Int32,
		Payload:            data,
		ExpiresAt:          expiresAt.Time,
		ChallengeKind:      session.ChallengeKind(challengeKind.SessionChallengeKind),
		ChallengeEmail:     challengeEmail.String,
		VerifyRegistration: registrationRequiresVerification.Bool,
	}
}

func storedDBSession(record *dbgen.Session) *session.StoredSession {
	return storedSession(
		record.SessionID,
		record.State,
		record.Version,
		record.UserID,
		record.Data,
		record.ExpiresAt,
		record.ChallengeKind,
		record.ChallengeEmail,
		record.VerifyRegistration,
	)
}

func mutationOutcome(value string) (session.TransitionOutcome, error) {
	switch session.TransitionOutcome(value) {
	case session.TransitionSucceeded:
		return session.TransitionSucceeded, nil
	case session.TransitionInvalidCode:
		return session.TransitionInvalidCode, nil
	case session.TransitionCancelled:
		return session.TransitionCancelled, nil
	default:
		return "", fmt.Errorf("unexpected session transition outcome %q", value)
	}
}

func challengeKindMatches(record *dbgen.InspectSessionChallengeRow, kind session.ChallengeKind) bool {
	actualKind := session.ChallengeKind(record.ChallengeKind.SessionChallengeKind)
	if kind == "" {
		return record.State == dbgen.SessionStatePending &&
			(actualKind == session.ChallengeKindSignIn || actualKind == session.ChallengeKindRegistration)
	}
	expectedState := dbgen.SessionStatePending
	if kind == session.ChallengeKindEmailChange || kind == session.ChallengeKindEmailChangeNew {
		expectedState = dbgen.SessionStateAuthenticated
	}
	return record.State == expectedState && actualKind == kind
}

func challengeAttemptsExhausted(record *dbgen.InspectSessionChallengeRow, maxAttempts int32) bool {
	return maxAttempts > 0 && record.FailedAttempts >= maxAttempts
}

func (impl *BusinessStoreImpl) inspectChallengeMiss(
	ctx context.Context,
	sid string,
	kind session.ChallengeKind,
	maxAttempts int32,
) (session.TransitionOutcome, error) {
	record, err := impl.querier.InspectSessionChallenge(ctx, sid)
	if errors.Is(err, pgx.ErrNoRows) {
		return session.TransitionMissing, nil
	}
	if err != nil {
		slog.ErrorContext(ctx, "Failed to inspect session challenge", common.ErrAttr(err))
		return "", err
	}

	if kind != session.ChallengeKindEmailChange && kind != session.ChallengeKindEmailChangeNew &&
		challengeKindMatches(record, "") &&
		!record.SessionExpired && challengeAttemptsExhausted(record, maxAttempts) {
		return session.TransitionAttemptsExhausted, nil
	}
	if (kind == session.ChallengeKindEmailChange || kind == session.ChallengeKindEmailChangeNew) &&
		record.State == dbgen.SessionStateAuthenticated && !record.SessionExpired && challengeAttemptsExhausted(record, maxAttempts) {
		return session.TransitionAttemptsExhausted, nil
	}
	if !challengeKindMatches(record, kind) {
		return session.TransitionStale, nil
	}
	if record.SessionExpired || record.ChallengeExpired.Bool {
		return session.TransitionExpired, nil
	}
	if challengeAttemptsExhausted(record, maxAttempts) {
		return session.TransitionAttemptsExhausted, nil
	}
	if kind == session.ChallengeKindRegistration && record.VerifyRegistration.Bool {
		return session.TransitionVerificationRequired, nil
	}
	return session.TransitionStale, nil
}

func (impl *BusinessStoreImpl) RetrieveLiveSession(ctx context.Context, sid string) (*session.StoredSession, error) {
	if sid == "" {
		return nil, ErrInvalidInput
	}
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	record, err := impl.querier.GetLiveSession(ctx, sid)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrRecordNotFound
	}
	if err != nil {
		slog.ErrorContext(ctx, "Failed to retrieve live session", common.ErrAttr(err))
		return nil, err
	}

	return storedSession(
		record.SessionID,
		record.State,
		record.Version,
		record.UserID,
		record.Data,
		record.ExpiresAt,
		record.ChallengeKind,
		record.ChallengeEmail,
		record.VerifyRegistration,
	), nil
}

func (impl *BusinessStoreImpl) IssueSignInChallenge(ctx context.Context, params *dbgen.IssueSignInChallengeParams) (*session.ChallengeIssueResult, error) {
	if params == nil || params.SessionID == "" || params.UserID <= 0 || !params.ChallengeCode.Valid || params.ChallengeCode.String == "" || params.Data == nil || params.SessionTtl <= 0 ||
		params.ChallengeTtl <= 0 ||
		params.MaxAttempts <= 0 {
		return nil, ErrInvalidInput
	}
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	record, err := impl.querier.IssueSignInChallenge(ctx, params)
	if errors.Is(err, pgx.ErrNoRows) {
		outcome, inspectErr := impl.inspectChallengeMiss(ctx, params.SessionID, session.ChallengeKindSignIn, params.MaxAttempts)
		return &session.ChallengeIssueResult{Outcome: outcome}, inspectErr
	}
	if err != nil {
		slog.ErrorContext(ctx, "Failed to issue sign-in challenge", common.ErrAttr(err))
		return nil, err
	}
	return &session.ChallengeIssueResult{Outcome: session.TransitionSucceeded, Session: storedDBSession(record)}, nil
}

func (impl *BusinessStoreImpl) IssueRegistrationChallenge(ctx context.Context, params *dbgen.IssueRegistrationChallengeParams) (*session.ChallengeIssueResult, error) {
	if params == nil || params.SessionID == "" || !params.ChallengeEmail.Valid || params.ChallengeEmail.String == "" || !params.ChallengeCode.Valid || params.ChallengeCode.String == "" ||
		params.Data == nil ||
		(params.InviteID.Valid && params.InviteID.Int32 <= 0) ||
		params.SessionTtl <= 0 ||
		params.ChallengeTtl <= 0 ||
		params.MaxAttempts <= 0 {
		return nil, ErrInvalidInput
	}
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	record, err := impl.querier.IssueRegistrationChallenge(ctx, params)
	if errors.Is(err, pgx.ErrNoRows) {
		outcome, inspectErr := impl.inspectChallengeMiss(ctx, params.SessionID, session.ChallengeKindRegistration, params.MaxAttempts)
		return &session.ChallengeIssueResult{Outcome: outcome}, inspectErr
	}
	if err != nil {
		slog.ErrorContext(ctx, "Failed to issue registration challenge", common.ErrAttr(err))
		return nil, err
	}
	return &session.ChallengeIssueResult{Outcome: session.TransitionSucceeded, Session: storedDBSession(record)}, nil
}

func (impl *BusinessStoreImpl) SetVerifyRegistration(ctx context.Context, sid string, value bool) (*session.StoredSession, error) {
	if sid == "" {
		return nil, ErrInvalidInput
	}
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	record, err := impl.querier.SetVerifyRegistration(ctx, &dbgen.SetVerifyRegistrationParams{
		Value:     Bool(value),
		SessionID: sid,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrRecordNotFound
	}
	if err != nil {
		slog.ErrorContext(ctx, "Failed to set registration verification", "value", value, common.ErrAttr(err))
		return nil, err
	}
	return storedDBSession(record), nil
}

func (impl *BusinessStoreImpl) IssueEmailChangeChallenge(ctx context.Context, params *dbgen.IssueEmailChangeChallengeParams) (*session.ChallengeIssueResult, error) {
	if params == nil || params.SessionID == "" || !params.ChallengeCode.Valid || params.ChallengeCode.String == "" || params.ChallengeTtl <= 0 || params.MaxAttempts <= 0 {
		return nil, ErrInvalidInput
	}
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	record, err := impl.querier.IssueEmailChangeChallenge(ctx, params)
	if errors.Is(err, pgx.ErrNoRows) {
		outcome, inspectErr := impl.inspectChallengeMiss(ctx, params.SessionID, session.ChallengeKindEmailChange, params.MaxAttempts)
		return &session.ChallengeIssueResult{Outcome: outcome}, inspectErr
	}
	if err != nil {
		slog.ErrorContext(ctx, "Failed to issue email-change challenge", common.ErrAttr(err))
		return nil, err
	}
	return &session.ChallengeIssueResult{Outcome: session.TransitionSucceeded, Session: storedDBSession(record)}, nil
}

func (impl *BusinessStoreImpl) ResendPendingChallenge(ctx context.Context, params *dbgen.ResendPendingChallengeParams) (*session.ChallengeIssueResult, error) {
	if params == nil || params.SessionID == "" || !params.ChallengeCode.Valid || params.ChallengeCode.String == "" || params.ChallengeTtl <= 0 || params.MaxAttempts <= 0 {
		return nil, ErrInvalidInput
	}
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	record, err := impl.querier.ResendPendingChallenge(ctx, params)
	if errors.Is(err, pgx.ErrNoRows) {
		outcome, inspectErr := impl.inspectChallengeMiss(ctx, params.SessionID, "", params.MaxAttempts)
		return &session.ChallengeIssueResult{Outcome: outcome}, inspectErr
	}
	if err != nil {
		slog.ErrorContext(ctx, "Failed to resend pending challenge", common.ErrAttr(err))
		return nil, err
	}
	return &session.ChallengeIssueResult{Outcome: session.TransitionSucceeded, Session: storedDBSession(record)}, nil
}

func (impl *BusinessStoreImpl) ConsumeSignInChallenge(ctx context.Context, params *dbgen.ConsumeSignInChallengeParams) (*session.SignInChallengeConsumeResult, error) {
	if params == nil || params.SessionID == "" || params.SuccessorSessionID == "" || params.SessionID == params.SuccessorSessionID || !params.ChallengeCode.Valid || params.SuccessorData == nil ||
		params.SuccessorTtl <= 0 ||
		params.MaxAttempts <= 0 {
		return nil, ErrInvalidInput
	}
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	record, err := impl.querier.ConsumeSignInChallenge(ctx, params)
	if errors.Is(err, pgx.ErrNoRows) {
		outcome, inspectErr := impl.inspectChallengeMiss(ctx, params.SessionID, session.ChallengeKindSignIn, params.MaxAttempts)
		return &session.SignInChallengeConsumeResult{Outcome: outcome}, inspectErr
	}
	if err != nil {
		slog.ErrorContext(ctx, "Failed to consume sign-in challenge", common.ErrAttr(err))
		return nil, err
	}
	outcome, err := mutationOutcome(record.Outcome)
	if err != nil {
		return nil, err
	}
	if outcome == session.TransitionInvalidCode && record.FailedAttempts >= params.MaxAttempts {
		outcome = session.TransitionAttemptsExhausted
	}
	result := &session.SignInChallengeConsumeResult{
		Outcome: outcome,
		Session: storedSession(
			record.SessionID,
			record.State,
			record.Version,
			record.UserID,
			record.Data,
			record.ExpiresAt,
			record.ChallengeKind,
			record.ChallengeEmail,
			record.VerifyRegistration,
		),
		FailedAttempts: record.FailedAttempts,
	}
	if record.SessionID_2.Valid {
		result.Successor = storedSession(
			record.SessionID_2.String,
			record.State_2.SessionState,
			record.Version_2.Int32,
			record.UserID_2,
			record.Data_2,
			record.ExpiresAt_2,
			record.ChallengeKind_2,
			record.ChallengeEmail_2,
			record.VerifyRegistration_2,
		)
	}
	return result, nil
}

func (impl *BusinessStoreImpl) ConsumeRegistrationChallenge(ctx context.Context, params *dbgen.ConsumeRegistrationChallengeParams) (*session.RegistrationChallengeConsumeResult, error) {
	if params == nil || params.SessionID == "" || !params.ChallengeCode.Valid || params.MaxAttempts <= 0 {
		return nil, ErrInvalidInput
	}
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	record, err := impl.querier.ConsumeRegistrationChallenge(ctx, params)
	if errors.Is(err, pgx.ErrNoRows) {
		outcome, inspectErr := impl.inspectChallengeMiss(ctx, params.SessionID, session.ChallengeKindRegistration, params.MaxAttempts)
		return &session.RegistrationChallengeConsumeResult{Outcome: outcome}, inspectErr
	}
	if err != nil {
		slog.ErrorContext(ctx, "Failed to consume registration challenge", common.ErrAttr(err))
		return nil, err
	}
	outcome, err := mutationOutcome(record.Outcome)
	if err != nil {
		return nil, err
	}
	if outcome == session.TransitionInvalidCode && record.FailedAttempts >= params.MaxAttempts {
		outcome = session.TransitionAttemptsExhausted
	}
	result := &session.RegistrationChallengeConsumeResult{
		Outcome: outcome,
		Session: storedSession(
			record.SessionID,
			record.State,
			record.Version,
			record.UserID,
			record.Data,
			record.ExpiresAt,
			record.ChallengeKind,
			record.ChallengeEmail,
			record.VerifyRegistration,
		),
		FailedAttempts: record.FailedAttempts,
	}
	if outcome == session.TransitionSucceeded {
		result.Name, err = session.RegistrationNameFromPayload(record.Data)
		if err != nil {
			// Return the committed revocation so SessionStore can retain its terminal marker.
			return result, fmt.Errorf("decode consumed registration Payload: %w", err)
		}
		result.Email = record.ChallengeEmail.String
		result.InviteID = record.RegistrationInviteID.Int32
	}
	return result, nil
}

func (impl *BusinessStoreImpl) CreateRegistrationSuccessor(ctx context.Context, params *dbgen.CreateRegistrationSuccessorParams) (*session.RegistrationSuccessorResult, error) {
	if params == nil || params.SessionID == "" || params.UserID <= 0 || params.Data == nil || params.SessionTtl <= 0 {
		return nil, ErrInvalidInput
	}
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	record, err := impl.querier.CreateRegistrationSuccessor(ctx, params)
	if errors.Is(err, pgx.ErrNoRows) {
		return &session.RegistrationSuccessorResult{Outcome: session.TransitionStale}, nil
	}
	if err != nil {
		slog.ErrorContext(ctx, "Failed to create registration successor", common.ErrAttr(err))
		return nil, err
	}
	return &session.RegistrationSuccessorResult{Outcome: session.TransitionSucceeded, Session: storedDBSession(record)}, nil
}

func (impl *BusinessStoreImpl) ConsumeEmailChangeChallenge(ctx context.Context, params *dbgen.ConsumeEmailChangeChallengeParams) (*session.EmailChangeChallengeConsumeResult, error) {
	if params == nil || params.SessionID == "" || !params.ChallengeCode.Valid || !params.ChallengeEmail.Valid || params.MaxAttempts <= 0 {
		return nil, ErrInvalidInput
	}
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	record, err := impl.querier.ConsumeEmailChangeChallenge(ctx, params)
	if errors.Is(err, pgx.ErrNoRows) {
		outcome, inspectErr := impl.inspectChallengeMiss(ctx, params.SessionID, session.ChallengeKindEmailChangeNew, params.MaxAttempts)
		return &session.EmailChangeChallengeConsumeResult{Outcome: outcome}, inspectErr
	}
	if err != nil {
		slog.ErrorContext(ctx, "Failed to consume email-change challenge", common.ErrAttr(err))
		return nil, err
	}
	outcome, err := mutationOutcome(record.Outcome)
	if err != nil {
		return nil, err
	}
	if outcome == session.TransitionInvalidCode && record.FailedAttempts >= params.MaxAttempts {
		outcome = session.TransitionAttemptsExhausted
	}
	return &session.EmailChangeChallengeConsumeResult{
		Outcome: outcome,
		Email:   record.VerifiedEmail,
		Session: storedSession(
			record.SessionID,
			record.State,
			record.Version,
			record.UserID,
			record.Data,
			record.ExpiresAt,
			record.ChallengeKind,
			record.ChallengeEmail,
			record.VerifyRegistration,
		),
		FailedAttempts: record.FailedAttempts,
	}, nil
}

func (impl *BusinessStoreImpl) AdvanceEmailChangeChallenge(ctx context.Context, params *dbgen.AdvanceEmailChangeChallengeParams) (*session.EmailChangeChallengeConsumeResult, error) {
	if params == nil || params.SessionID == "" || !params.ChallengeCode.Valid ||
		!params.NewEmail.Valid || params.NewEmail.String == "" || !params.NewCode.Valid || params.NewCode.String == "" ||
		params.ChallengeTtl <= 0 || params.MaxAttempts <= 0 {
		return nil, ErrInvalidInput
	}
	if impl.querier == nil {
		return nil, ErrMaintenance
	}
	record, err := impl.querier.AdvanceEmailChangeChallenge(ctx, params)
	if errors.Is(err, pgx.ErrNoRows) {
		outcome, inspectErr := impl.inspectChallengeMiss(ctx, params.SessionID, session.ChallengeKindEmailChange, params.MaxAttempts)
		return &session.EmailChangeChallengeConsumeResult{Outcome: outcome}, inspectErr
	}
	if err != nil {
		slog.ErrorContext(ctx, "Failed to advance email-change challenge", common.ErrAttr(err))
		return nil, err
	}
	outcome, err := mutationOutcome(record.Outcome)
	if err != nil {
		return nil, err
	}
	if outcome == session.TransitionInvalidCode && record.FailedAttempts >= params.MaxAttempts {
		outcome = session.TransitionAttemptsExhausted
	}
	return &session.EmailChangeChallengeConsumeResult{
		Outcome: outcome,
		Session: storedSession(
			record.SessionID,
			record.State,
			record.Version,
			record.UserID,
			record.Data,
			record.ExpiresAt,
			record.ChallengeKind,
			record.ChallengeEmail,
			record.VerifyRegistration,
		),
		FailedAttempts: record.FailedAttempts,
	}, nil
}

func (impl *BusinessStoreImpl) UpdateSessionPayloads(ctx context.Context, updates []session.PayloadUpdate) ([]session.PayloadUpdateResult, error) {
	if len(updates) == 0 {
		return nil, nil
	}
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	params := &dbgen.UpdateSessionPayloadsParams{
		SessionIds:       make([]string, 0, len(updates)),
		ExpectedVersions: make([]int32, 0, len(updates)),
		Payloads:         make([][]byte, 0, len(updates)),
	}
	for _, update := range updates {
		if update.SessionID == "" {
			return nil, ErrInvalidInput
		}
		params.SessionIds = append(params.SessionIds, update.SessionID)
		params.ExpectedVersions = append(params.ExpectedVersions, update.ExpectedVersion)
		params.Payloads = append(params.Payloads, update.Payload)
	}

	results, err := impl.querier.UpdateSessionPayloads(ctx, params)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to update session Payloads", "count", len(updates), common.ErrAttr(err))
		return nil, err
	}

	converted := make([]session.PayloadUpdateResult, 0, len(results))
	for _, result := range results {
		converted = append(converted, session.PayloadUpdateResult{
			SessionID: result.SessionID,
			Version:   result.Version,
		})
	}
	return converted, nil
}

func (impl *BusinessStoreImpl) RenewSessionExpirations(ctx context.Context, sids []string, ttl time.Duration) ([]session.ExpirationRenewalResult, error) {
	if len(sids) == 0 {
		return nil, nil
	}
	if ttl <= 0 {
		return nil, ErrInvalidInput
	}
	for _, sid := range sids {
		if sid == "" {
			return nil, ErrInvalidInput
		}
	}
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	results, err := impl.querier.RenewSessionExpirations(ctx, &dbgen.RenewSessionExpirationsParams{
		Ttl:        ttl,
		SessionIds: sids,
	})
	if err != nil {
		slog.ErrorContext(ctx, "Failed to renew session expirations", "count", len(sids), common.ErrAttr(err))
		return nil, err
	}

	converted := make([]session.ExpirationRenewalResult, 0, len(results))
	for _, result := range results {
		converted = append(converted, session.ExpirationRenewalResult{
			SessionID: result.SessionID,
			Version:   result.Version,
			ExpiresAt: result.ExpiresAt.Time,
		})
	}
	return converted, nil
}

func (impl *BusinessStoreImpl) RevokeSession(ctx context.Context, sid string) (*session.RevocationResult, error) {
	if sid == "" {
		return nil, ErrInvalidInput
	}
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	result, err := impl.querier.RevokeSession(ctx, sid)
	if errors.Is(err, pgx.ErrNoRows) {
		// Missing and expired sessions are already unusable, so revocation is idempotent.
		return nil, nil
	}
	if err != nil {
		slog.ErrorContext(ctx, "Failed to revoke session", common.ErrAttr(err))
		return nil, err
	}

	return &session.RevocationResult{
		SessionID: result.SessionID,
		State:     session.State(result.State),
		Version:   result.Version,
		UserID:    result.UserID.Int32,
	}, nil
}

func (impl *BusinessStoreImpl) RevokeUserSessions(ctx context.Context, userID int32) ([]session.RevocationResult, error) {
	if userID <= 0 {
		return nil, ErrInvalidInput
	}
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	results, err := impl.querier.RevokeUserSessions(ctx, pgtype.Int4{Int32: userID, Valid: true})
	if err != nil {
		slog.ErrorContext(ctx, "Failed to revoke user sessions", "userID", userID, common.ErrAttr(err))
		return nil, err
	}

	converted := make([]session.RevocationResult, 0, len(results))
	for _, result := range results {
		converted = append(converted, session.RevocationResult{
			SessionID: result.SessionID,
			State:     session.State(result.State),
			Version:   result.Version,
			UserID:    userID,
		})
	}
	return converted, nil
}

func (impl *BusinessStoreImpl) RetrieveFromCache(ctx context.Context, key string) ([]byte, error) {
	if len(key) == 0 {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	data, err := impl.querier.GetCachedByKey(ctx, key)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrCacheMiss
	} else if err != nil {
		slog.ErrorContext(ctx, "Failed to read from cache", "key", key, common.ErrAttr(err))
		return nil, err
	}

	return data, nil
}

func (impl *BusinessStoreImpl) StoreInCache(ctx context.Context, key string, data []byte, ttl time.Duration) error {
	if (len(key) == 0) || (len(data) == 0) || (ttl == 0) {
		return ErrInvalidInput
	}

	if impl.querier == nil {
		return ErrMaintenance
	}

	affected, err := impl.querier.CreateCache(ctx, &dbgen.CreateCacheParams{
		Key:     key,
		Value:   data,
		Column3: ttl,
	})
	if err != nil {
		slog.ErrorContext(ctx, "Failed to write to cache", "key", key, common.ErrAttr(err))
		return err
	}

	slog.Log(ctx, common.LevelTrace, "Wrote to cache", "key", key, "affected", affected)

	return nil
}

func (impl *BusinessStoreImpl) ping(ctx context.Context) error {
	if impl.querier == nil {
		return ErrMaintenance
	}

	v, err := impl.querier.Ping(ctx)
	if err != nil {
		return err
	}
	slog.Log(ctx, common.LevelTrace, "Pinged Postgres", "result", v)
	return nil
}

func (impl *BusinessStoreImpl) DeleteExpiredCache(ctx context.Context) error {
	if impl.querier == nil {
		return ErrMaintenance
	}

	affected, err := impl.querier.DeleteExpiredCache(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to delete expired cache", common.ErrAttr(err))
		return err
	}

	slog.Log(ctx, common.LevelTrace, "Deleted expired cache", "affected", affected)

	return nil
}

func (impl *BusinessStoreImpl) DeleteExpiredSessions(ctx context.Context, limit int32) error {
	if impl.querier == nil {
		return ErrMaintenance
	}

	affected, err := impl.querier.DeleteExpiredSessions(ctx, limit)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to delete expired sessions", common.ErrAttr(err))
		return err
	}

	slog.Log(ctx, common.LevelTrace, "Deleted expired sessions", "affected", affected)
	return nil
}

func (impl *BusinessStoreImpl) CreateNewSubscription(ctx context.Context, params *dbgen.CreateSubscriptionParams) (*dbgen.Subscription, error) {
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	subscription, err := impl.querier.CreateSubscription(ctx, params)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to create a subscription in DB", common.ErrAttr(err))
		return nil, err
	}

	if subscription != nil {
		slog.InfoContext(ctx, "Created new subscription", "subscriptionID", subscription.ID,
			"externalSubscriptionID", subscription.ExternalSubscriptionID.String)

		cacheKey := SubscriptionCacheKey(subscription.ID)
		_ = impl.cache.SetEx(ctx, cacheKey, subscription, DefaultCacheTTL, SubscriptionRefresh)
	}

	return subscription, nil
}

func (impl *BusinessStoreImpl) createNewUser(ctx context.Context, email, name string, subscription *dbgen.Subscription) (*dbgen.User, *common.AuditLogEvent, error) {
	if len(email) == 0 {
		return nil, nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, nil, ErrMaintenance
	}

	if len(name) == 0 {
		name = fmt.Sprintf("User_%v", time.Now().UTC().UnixMilli())
	}

	params := &dbgen.CreateUserParams{
		Name:  name,
		Email: email,
	}

	if subscription != nil {
		params.SubscriptionID = Int(subscription.ID)
	}

	user, err := impl.querier.CreateUser(ctx, params)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to create user in DB", "email", email, common.ErrAttr(err))
		return nil, nil, err
	}

	var auditEvent *common.AuditLogEvent

	if user != nil {
		slog.InfoContext(ctx, "Created user in DB", "email", email, "id", user.ID)

		// we need to update cache as we just set user as missing when checking for it's existence
		cacheKey := UserCacheKey(user.ID)
		_ = impl.cache.Set(ctx, cacheKey, user)

		auditEvent = newUserAuditLogEvent(user, subscription, common.AuditLogActionCreate)
	}

	return user, auditEvent, nil
}

func (impl *BusinessStoreImpl) CreateNewOrganization(ctx context.Context, name string, userID int32) (*dbgen.Organization, *common.AuditLogEvent, error) {
	if len(name) == 0 {
		return nil, nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, nil, ErrMaintenance
	}

	org, err := impl.querier.CreateOrganization(ctx, &dbgen.CreateOrganizationParams{
		Name:   name,
		UserID: Int(userID),
	})
	if err != nil {
		slog.ErrorContext(ctx, "Failed to create organization in DB", "name", name, common.ErrAttr(err))
		return nil, nil, err
	}

	var auditEvent *common.AuditLogEvent

	if org != nil {
		slog.InfoContext(ctx, "Created organization in DB", "name", name, "id", org.ID)

		cacheKey := OrgCacheKey(org.ID)
		_ = impl.cache.Set(ctx, cacheKey, org)

		// invalidate user orgs in cache as we just created another one
		_ = impl.cache.Delete(ctx, UserOrgsCacheKey(org.UserID.Int32))
		impl.invalidateOrganizationStatsCache(ctx, org.UserID.Int32)

		auditEvent = newOrgAuditLogEvent(userID, org, common.AuditLogActionCreate)
	}

	return org, auditEvent, nil
}

func (impl *BusinessStoreImpl) SoftDeleteUser(ctx context.Context, user *dbgen.User) (*common.AuditLogEvent, error) {
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	_, err := impl.querier.SoftDeleteUser(ctx, user.ID)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to soft-delete user", "userID", user.ID, common.ErrAttr(err))
		return nil, err
	} else {
		slog.InfoContext(ctx, "Soft-deleted user", "userID", user.ID)
	}

	// Fetch the user's orgs from the DB (not cache) BEFORE soft-deleting them, since
	// GetUserOrganizations filters deleted_at IS NULL and we need the pre-deletion set
	// to invalidate other members' caches regardless of cache warmth.
	userOrgs, orgsErr := impl.querier.GetUserOrganizations(ctx, Int(user.ID))

	if affected, err := impl.querier.SoftDeleteUserOrganizations(ctx, Int(user.ID)); err != nil {
		slog.ErrorContext(ctx, "Failed to soft-delete user organizations", "userID", user.ID, common.ErrAttr(err))
		return nil, err
	} else {
		slog.InfoContext(ctx, "Soft-deleted user organizations", "userID", user.ID, "affected", affected)
	}

	if externalIDs, err := impl.querier.DeleteUserAPIKeys(ctx, Int(user.ID)); err != nil {
		slog.ErrorContext(ctx, "Failed to delete user API keys", "userID", user.ID, common.ErrAttr(err))
		return nil, err
	} else {
		slog.InfoContext(ctx, "Deleted user API keys", "userID", user.ID, "affected", len(externalIDs))
		for _, externalID := range externalIDs {
			secret := UUIDToSecret(externalID)
			cacheKey := APIKeyCacheKey(secret)
			_ = impl.cache.Delete(ctx, cacheKey)
		}
	}

	_ = impl.cache.Delete(ctx, UserAPIKeysCacheKey(user.ID))

	// invalidate user caches
	userOrgsCacheKey := UserOrgsCacheKey(user.ID)
	if orgsErr == nil {
		for _, org := range userOrgs {
			if org.Level != dbgen.AccessLevelOwner {
				// member-only org: the org itself is NOT being deleted. Only invalidate
				// membership-related caches so the departed user vanishes from members lists;
				// the org key stays positively cached (or cold) so others can still load it.
				if members, mErr := impl.querier.GetOrganizationUsers(ctx, org.Organization.ID); mErr == nil {
					for _, m := range members {
						if m.User.ID != user.ID {
							_ = impl.cache.Delete(ctx, UserOrgsCacheKey(m.User.ID))
						}
					}
				}
				_ = impl.cache.Delete(ctx, orgUsersCacheKey(org.Organization.ID))
				continue
			}
			// owned org: actually deleted at the DB level, so negative-cache the org key.
			_ = impl.cache.SetMissing(ctx, OrgCacheKey(org.Organization.ID))
			impl.invalidateOrgPropertiesCache(ctx, org.Organization.ID, nil)
			impl.invalidateOrgFormsCache(ctx, org.Organization.ID, nil)
			if members, mErr := impl.querier.GetOrganizationUsers(ctx, org.Organization.ID); mErr == nil {
				for _, m := range members {
					if m.User.ID != user.ID {
						_ = impl.cache.Delete(ctx, UserOrgsCacheKey(m.User.ID))
					}
				}
			}
			_ = impl.cache.Delete(ctx, orgUsersCacheKey(org.Organization.ID))
		}
	}
	_ = impl.cache.Delete(ctx, userOrgsCacheKey)
	_ = impl.cache.Delete(ctx, UserCacheKey(user.ID))

	auditEvent := newUserAuditLogEvent(user, nil, common.AuditLogActionSoftDelete)

	return auditEvent, nil
}

func (impl *BusinessStoreImpl) GetCachedEdgeSettingsBySitekey(ctx context.Context, sitekey string) (*dbgen.GetEdgeSettingsBySitekeyRow, bool, error) {
	if sitekey == TestPropertySitekey {
		return nil, false, ErrTestProperty
	}

	if !CanBeValidSitekey(sitekey) {
		return nil, false, ErrInvalidInput
	}

	reader := &CachedRefreshReader[string, dbgen.GetEdgeSettingsBySitekeyRow]{
		Key:          sitekey,
		Cache:        impl.cache,
		CacheKeyFunc: EdgeSettingsBySitekeyCacheKey,
	}
	return reader.Read(ctx)
}

func (impl *BusinessStoreImpl) RetrieveEdgeSettingsBySitekey(ctx context.Context, sitekey string, skipCache bool) (*dbgen.GetEdgeSettingsBySitekeyRow, error) {
	if sitekey == TestPropertySitekey {
		return nil, ErrTestProperty
	}

	if !CanBeValidSitekey(sitekey) {
		return nil, ErrInvalidInput
	}

	reader := &StoreOneReader[pgtype.UUID, dbgen.GetEdgeSettingsBySitekeyRow]{
		CacheKey:    EdgeSettingsBySitekeyCacheKey(sitekey),
		Cache:       impl.cache,
		TTL:         propertyTTL,
		Refresh:     defaultCacheRefresh,
		DropInvalid: true,
	}

	if impl.querier != nil {
		reader.QueryFunc = impl.querier.GetEdgeSettingsBySitekey
		reader.QueryKeyFunc = queryKeySitekeyUUID
	}

	var settings *dbgen.GetEdgeSettingsBySitekeyRow
	var err error
	if skipCache {
		settings, err = reader.Query(ctx)
	} else {
		settings, err = reader.Read(ctx)
	}

	if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, ErrNegativeCacheHit) {
		return nil, ErrRecordNotFound
	}

	return settings, err
}

func (impl *BusinessStoreImpl) UpdateEdgeSettings(
	ctx context.Context,
	org *dbgen.Organization,
	user *dbgen.User,
	property *dbgen.Property,
	mode dbgen.EdgeWidgetStartMode,
) (*dbgen.EdgePropertySettings, *common.AuditLogEvent, error) {
	if org == nil || user == nil || property == nil || (mode != "" && mode != dbgen.EdgeWidgetStartModeClick && mode != dbgen.EdgeWidgetStartModeLoad) {
		return nil, nil, ErrInvalidInput
	}
	if impl.querier == nil {
		return nil, nil, ErrMaintenance
	}
	row, err := impl.querier.UpsertEdgeSettings(ctx, &dbgen.UpsertEdgeSettingsParams{
		PropertyID: property.ID, OrgID: Int(org.ID), UserID: Int(user.ID),
		EdgeWidgetStartMode: dbgen.NullEdgeWidgetStartMode{EdgeWidgetStartMode: mode, Valid: mode != ""},
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, ErrPermissions
		}
		slog.ErrorContext(ctx, "Failed to update edge settings", "propID", property.ID, common.ErrAttr(err))
		return nil, nil, err
	}
	_ = impl.cache.Delete(ctx, propertyAuditLogsCacheKey(property.ID))
	settings := &dbgen.EdgePropertySettings{PropertyID: row.PropertyID, ExternalID: row.ExternalID, EdgeWidgetStartMode: row.EdgeWidgetStartMode, UpdatedAt: row.UpdatedAt}
	cacheKey := EdgeSettingsBySitekeyCacheKey(UUIDToSiteKey(settings.ExternalID))
	if property.EdgeTokenValidityInterval > 0 {
		cached := &dbgen.GetEdgeSettingsBySitekeyRow{
			PropertyID:          settings.PropertyID,
			ExternalID:          settings.ExternalID,
			EdgeWidgetStartMode: settings.EdgeWidgetStartMode,
			UpdatedAt:           settings.UpdatedAt,
			Domain:              property.Domain,
			Challenge:           property.Challenge,
		}
		_ = impl.cache.SetEx(ctx, cacheKey, cached, propertyTTL, defaultCacheRefresh)
	} else {
		_ = impl.cache.Delete(ctx, cacheKey)
	}
	var event *common.AuditLogEvent
	if row.OldEdgeWidgetStartMode != row.EdgeWidgetStartMode {
		event = newUpdateEdgeSettingsAuditLogEvent(property, row.OldEdgeWidgetStartMode, row.EdgeWidgetStartMode, user)
	}
	return settings, event, nil
}

func (impl *BusinessStoreImpl) RetrieveEdgeSettingsBySitekeys(ctx context.Context, sitekeys map[string]uint, minMissingCount uint) ([]*dbgen.GetEdgeSettingsBySitekeyRow, error) {
	reader := &StoreBulkReader[string, pgtype.UUID, dbgen.GetEdgeSettingsBySitekeyRow]{
		ArgFunc: func(settings *dbgen.GetEdgeSettingsBySitekeyRow) string { return UUIDToSiteKey(settings.ExternalID) },
		Cache:   impl.cache, CacheKeyFunc: EdgeSettingsBySitekeyCacheKey, QueryKeyFunc: stringKeySitekeyUUID,
		MinMissingCount: minMissingCount, DropInvalid: true,
	}
	if impl.querier != nil {
		reader.QueryFunc = func(ctx context.Context, keys []pgtype.UUID) ([]*dbgen.GetEdgeSettingsBySitekeyRow, error) {
			rows, err := impl.querier.GetEdgeSettingsBySitekeys(ctx, keys)
			if err != nil {
				return nil, err
			}
			settings := make([]*dbgen.GetEdgeSettingsBySitekeyRow, len(rows))
			for i, row := range rows {
				settings[i] = (*dbgen.GetEdgeSettingsBySitekeyRow)(row)
			}
			return settings, nil
		}
	}
	cached, items, err := reader.Read(ctx, sitekeys)
	if err != nil {
		return nil, err
	}
	for _, item := range items {
		_ = impl.cache.SetEx(ctx, EdgeSettingsBySitekeyCacheKey(UUIDToSiteKey(item.ExternalID)), item, propertyTTL, defaultCacheRefresh)
	}
	return append(cached, items...), nil
}

func (impl *BusinessStoreImpl) RetrievePropertyBySitekey(ctx context.Context, sitekey string) (*dbgen.Property, error) {
	reader := &StoreOneReader[pgtype.UUID, dbgen.Property]{
		CacheKey:    PropertyBySitekeyCacheKey(sitekey),
		Cache:       impl.cache,
		DropInvalid: true,
	}

	if impl.querier != nil {
		reader.QueryFunc = func(ctx context.Context, externalID pgtype.UUID) (*dbgen.Property, error) {
			property, err := impl.querier.GetPropertyByExternalID(ctx, externalID)
			if err != nil {
				return nil, err
			}
			normalizePropertyDomain(ctx, property)
			return property, nil
		}
		reader.QueryKeyFunc = queryKeySitekeyUUID
	}

	property, err := reader.Read(ctx)
	if err != nil {
		return nil, err
	}

	if !property.Enabled {
		slog.WarnContext(ctx, "Property is disabled", "propID", property.ID)
		return property, ErrDisabled
	}

	if property.DeletedAt.Valid {
		slog.WarnContext(ctx, "Property is soft-deleted", "propID", property.ID, "deletedAt", property.DeletedAt.Time)
		return property, ErrSoftDeleted
	}

	// at least verification codepath depends on warm by-ID cache for property
	_ = impl.cache.Set(ctx, PropertyByIDCacheKey(property.ID), property)

	return property, nil
}

func (impl *BusinessStoreImpl) RetrievePropertiesBySitekey(ctx context.Context, sitekeys map[string]uint, minMissingCount uint) ([]*dbgen.Property, error) {
	reader := &StoreBulkReader[string, pgtype.UUID, dbgen.Property]{
		ArgFunc:         propertySitekeyFunc,
		Cache:           impl.cache,
		CacheKeyFunc:    PropertyBySitekeyCacheKey,
		QueryKeyFunc:    stringKeySitekeyUUID,
		MinMissingCount: minMissingCount,
		DropInvalid:     true,
	}

	if impl.querier != nil {
		reader.QueryFunc = impl.querier.GetPropertiesByExternalID
	}

	cached, items, err := reader.Read(ctx, sitekeys)
	if err != nil {
		return nil, err
	}

	for _, item := range items {
		normalizePropertyDomain(ctx, item)
		sitekey := UUIDToSiteKey(item.ExternalID)
		cacheKey := PropertyBySitekeyCacheKey(sitekey)
		_ = impl.cache.SetEx(ctx, cacheKey, item, propertyTTL, defaultCacheRefresh)
	}

	result := cached
	result = append(result, items...)
	return result, nil
}

// this is pretty much a copy paste of RetrievePropertiesBySitekey
func (impl *BusinessStoreImpl) RetrievePropertiesByID(ctx context.Context, batch map[int32]uint) ([]*dbgen.Property, error) {
	reader := &StoreBulkReader[int32, int32, dbgen.Property]{
		ArgFunc:      propertyIDFunc,
		Cache:        impl.cache,
		CacheKeyFunc: PropertyByIDCacheKey,
		QueryKeyFunc: IdentityKeyFunc[int32],
		DropInvalid:  true,
	}

	if impl.querier != nil {
		reader.QueryFunc = impl.querier.GetPropertiesByID
	}

	cached, items, err := reader.Read(ctx, batch)
	if err != nil {
		return nil, err
	}

	for _, item := range items {
		normalizePropertyDomain(ctx, item)
		sitekey := UUIDToSiteKey(item.ExternalID)
		cacheKey := PropertyBySitekeyCacheKey(sitekey)
		_ = impl.cache.SetEx(ctx, cacheKey, item, propertyTTL, defaultCacheRefresh)
	}

	result := cached
	result = append(result, items...)
	return result, nil
}

func (impl *BusinessStoreImpl) retrieveOrgForm(ctx context.Context, orgID, formID int32) (*dbgen.Form, error) {
	cacheKey := formByIDCacheKey(formID)

	if form, err := FetchCachedOne[dbgen.Form](ctx, impl.cache, cacheKey); err == nil {
		return form, nil
	} else if err == ErrNegativeCacheHit {
		return nil, ErrNegativeCacheHit
	}

	if forms, err := FetchCachedArray[dbgen.Form](ctx, impl.cache, OrgFormsCacheKey(orgID, orgFormsCacheKeyStr)); err == nil {
		if index := slices.IndexFunc(forms, func(f *dbgen.Form) bool { return f.ID == formID }); index != -1 {
			form := forms[index]
			impl.cacheForm(ctx, form)
			return form, nil
		}
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	form, err := impl.querier.GetFormByID(ctx, formID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			_ = impl.cache.SetMissing(ctx, cacheKey)
			return nil, ErrRecordNotFound
		}

		slog.ErrorContext(ctx, "Failed to retrieve form by ID", "formID", formID, common.ErrAttr(err))

		return nil, err
	}

	impl.cacheForm(ctx, form)

	return form, nil
}

func (impl *BusinessStoreImpl) RetrieveOrgForm(ctx context.Context, org *dbgen.Organization, formID int32) (*dbgen.Form, error) {
	form, err := impl.retrieveOrgForm(ctx, org.ID, formID)
	if err != nil {
		return nil, err
	}

	if !form.OrgID.Valid || (form.OrgID.Int32 != org.ID) {
		slog.ErrorContext(ctx, "Form org does not match", "formOrgID", form.OrgID.Int32, "orgID", org.ID)
		return nil, ErrPermissions
	}

	if form.DeletedAt.Valid {
		slog.WarnContext(ctx, "Form is soft-deleted", "formID", formID, "deletedAt", form.DeletedAt.Time)
		return form, ErrSoftDeleted
	}

	return form, nil
}

// this is pretty much a copy paste of RetrievePropertiesByID
func (impl *BusinessStoreImpl) RetrieveFormsByID(ctx context.Context, batch map[int32]uint) ([]*dbgen.Form, error) {
	reader := &StoreBulkReader[int32, int32, dbgen.Form]{
		ArgFunc:      formIDFunc,
		Cache:        impl.cache,
		CacheKeyFunc: formByIDCacheKey,
		QueryKeyFunc: IdentityKeyFunc[int32],
		DropInvalid:  true,
	}

	if impl.querier != nil {
		reader.QueryFunc = impl.querier.GetFormsByID
	}

	cached, items, err := reader.Read(ctx, batch)
	if err != nil {
		return nil, err
	}

	for _, item := range items {
		impl.cacheForm(ctx, item)
	}

	result := cached
	result = append(result, items...)
	return result, nil
}

func (impl *BusinessStoreImpl) RetrieveFormsByExternalID(ctx context.Context, externalIDs map[string]uint, minMissingCount uint) ([]*dbgen.Form, error) {
	reader := &StoreBulkReader[string, pgtype.UUID, dbgen.Form]{
		ArgFunc:         formExternalIDFunc,
		Cache:           impl.cache,
		CacheKeyFunc:    FormByExternalIDCacheKey,
		QueryKeyFunc:    stringKeyUUID,
		MinMissingCount: minMissingCount,
		DropInvalid:     true,
	}

	if impl.querier != nil {
		reader.QueryFunc = impl.querier.GetFormsByExternalID
	}

	cached, items, err := reader.Read(ctx, externalIDs)
	if err != nil {
		return nil, err
	}

	for _, item := range items {
		impl.cacheForm(ctx, item)
	}

	result := cached
	result = append(result, items...)
	return result, nil
}

func (impl *BusinessStoreImpl) GetCachedFormByExternalID(ctx context.Context, externalID string) (*dbgen.Form, bool, error) {
	reader := &CachedRefreshReader[string, dbgen.Form]{
		Key:          externalID,
		Cache:        impl.cache,
		CacheKeyFunc: FormByExternalIDCacheKey,
		DropInvalid:  true,
	}

	// we should NOT check for soft-deleted state because soft-deleted forms are deleted from cache in the first place
	return reader.Read(ctx)
}

func (impl *BusinessStoreImpl) GetCachedAPIKey(ctx context.Context, secret string) (*dbgen.APIKey, error) {
	cacheKey := APIKeyCacheKey(secret)

	if apiKey, err := FetchCachedOne[dbgen.APIKey](ctx, impl.cache, cacheKey); err == nil {
		return apiKey, nil
	} else if err == ErrNegativeCacheHit {
		return nil, ErrNegativeCacheHit
	} else {
		return nil, err
	}
}

func (impl *BusinessStoreImpl) FindUserAPIKeyByName(ctx context.Context, user *dbgen.User, name string) (*dbgen.APIKey, error) {
	if len(name) == 0 {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	key, err := impl.querier.GetUserAPIKeyByName(ctx, &dbgen.GetUserAPIKeyByNameParams{
		UserID: Int(user.ID),
		Name:   name,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrRecordNotFound
		}

		slog.ErrorContext(ctx, "Failed to retrieve API key by name", "userID", user.ID, "name", name, common.ErrAttr(err))

		return nil, err
	}

	if key != nil {
		secret := UUIDToSecret(key.ExternalID)
		cacheKey := APIKeyCacheKey(secret)
		_ = impl.cache.SetEx(ctx, cacheKey, key, apiKeyTTL, defaultCacheRefresh)
	}

	return key, nil
}

// Fetches API key from DB, backed by cache
func (impl *BusinessStoreImpl) RetrieveAPIKey(ctx context.Context, secret string) (*dbgen.APIKey, error) {
	reader := &StoreOneReader[pgtype.UUID, dbgen.APIKey]{
		CacheKey:    APIKeyCacheKey(secret),
		Cache:       impl.cache,
		DropInvalid: true,
	}

	if impl.querier != nil {
		reader.QueryFunc = impl.querier.GetAPIKeyByExternalID
		reader.QueryKeyFunc = queryKeySecretUUID
	}

	return reader.Read(ctx)
}

func (impl *BusinessStoreImpl) retrieveUser(ctx context.Context, userID int32) (*dbgen.User, error) {
	reader := &StoreOneReader[int32, dbgen.User]{
		CacheKey:    UserCacheKey(userID),
		Cache:       impl.cache,
		DropInvalid: true,
	}

	if impl.querier != nil {
		reader.QueryKeyFunc = QueryKeyInt
		reader.QueryFunc = impl.querier.GetUserByID
	}

	return reader.Read(ctx)
}

func (impl *BusinessStoreImpl) FindUserByEmail(ctx context.Context, email string) (*dbgen.User, error) {
	if len(email) == 0 {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	user, err := impl.querier.GetUserByEmail(ctx, email)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrRecordNotFound
		}

		slog.ErrorContext(ctx, "Failed to retrieve user by email", "email", email, common.ErrAttr(err))

		return nil, err
	}

	if user != nil {
		cacheKey := UserCacheKey(user.ID)
		_ = impl.cache.Set(ctx, cacheKey, user)

		if !user.Enabled {
			slog.WarnContext(ctx, "User is disabled", "userID", user.ID, "email", email)
			return user, ErrDisabled
		}

		if user.DeletedAt.Valid {
			slog.WarnContext(ctx, "User is soft-deleted", "userID", user.ID, "deletedAt", user.DeletedAt.Time)
			return user, ErrSoftDeleted
		}
	}

	return user, nil
}

func (impl *BusinessStoreImpl) RetrieveUserOrganizations(ctx context.Context, userID int32) ([]*dbgen.GetUserOrganizationsRow, error) {
	reader := &StoreArrayReader[pgtype.Int4, dbgen.GetUserOrganizationsRow]{
		CacheKey:    UserOrgsCacheKey(userID),
		Cache:       impl.cache,
		DropInvalid: true,
	}

	if impl.querier != nil {
		reader.QueryKeyFunc = QueryKeyPgInt
		reader.QueryFunc = impl.querier.GetUserOrganizations
	}

	orgs, err := reader.Read(ctx)
	if err != nil {
		return nil, err
	}

	// NOTE: We sort here instead in SQL to avoid confusing sqlc by ordering the UNION ALL result as a subquery
	sort.Slice(orgs, func(i, j int) bool {
		return orgs[i].Organization.CreatedAt.Time.Before(orgs[j].Organization.CreatedAt.Time)
	})

	slog.DebugContext(ctx, "Retrieved user organizations", "count", len(orgs))

	// TODO: Also sort by orgs that have any properties in them
	return orgs, nil
}

func (impl *BusinessStoreImpl) RetrieveOrganizationStats(ctx context.Context, userID int32, orgIDs []int32) ([]*dbgen.GetOrganizationStatsRow, error) {
	if userID <= 0 {
		return nil, ErrInvalidInput
	}
	seen := make(map[int32]struct{}, len(orgIDs))
	uniqueOrgIDs := make([]int32, 0, len(orgIDs))

	for _, orgID := range orgIDs {
		if orgID <= 0 {
			return nil, ErrInvalidInput
		}
		if _, ok := seen[orgID]; ok {
			continue
		}
		seen[orgID] = struct{}{}
		uniqueOrgIDs = append(uniqueOrgIDs, orgID)
	}
	if len(uniqueOrgIDs) == 0 {
		return []*dbgen.GetOrganizationStatsRow{}, nil
	}
	reader := &StoreArrayReader[[]int32, dbgen.GetOrganizationStatsRow]{
		CacheKey:    organizationStatsCacheKey(userID),
		Cache:       impl.cache,
		TTL:         organizationStatsTTL,
		DropInvalid: true,
	}
	if impl.querier != nil {
		reader.QueryFunc = impl.querier.GetOrganizationStats
		reader.QueryKeyFunc = func(CacheKey) ([]int32, error) {
			return uniqueOrgIDs, nil
		}
	}

	stats, err := reader.Read(ctx)
	if err != nil {
		return nil, err
	}

	return stats, nil
}

func (impl *BusinessStoreImpl) retrieveOrganizationWithAccess(ctx context.Context, userID, orgID int32) (*dbgen.Organization, dbgen.NullAccessLevel, error) {
	cacheKey := OrgCacheKey(orgID)

	if org, err := FetchCachedOne[dbgen.Organization](ctx, impl.cache, cacheKey); err == nil {
		if org.UserID.Int32 == userID {
			return org, nullAccessLevelOwner, nil
		}
		// NOTE: for security reasons, we want to verify that this user has rights to get this org

		// this value should be in cache if user opens "Members" tab in the org
		if users, err := FetchCachedArray[dbgen.GetOrganizationUsersRow](ctx, impl.cache, orgUsersCacheKey(orgID)); err == nil {
			for _, u := range users {
				if u.User.ID == userID {
					slog.Log(ctx, common.LevelTrace, "Found cached org from organization users", "orgID", orgID, "userID", userID, "level", u.Level)
					if u.Level == dbgen.AccessLevelMember || u.Level == dbgen.AccessLevelOwner {
						return org, dbgen.NullAccessLevel{Valid: true, AccessLevel: u.Level}, nil
					}
					break
				}
			}
		}
	} else if err == ErrNegativeCacheHit {
		return nil, nullAccessLevelNull, ErrNegativeCacheHit
	}

	// this value should be in cache for "normal" use-cases (e.g. user logs in to the portal)
	if orgs, err := FetchCachedArray[dbgen.GetUserOrganizationsRow](ctx, impl.cache, UserOrgsCacheKey(userID)); err == nil {
		if index := slices.IndexFunc(orgs, func(o *dbgen.GetUserOrganizationsRow) bool { return o.Organization.ID == orgID }); index != -1 {
			slog.Log(ctx, common.LevelTrace, "Found cached org from user organizations", "orgID", orgID, "userID", userID)
			org := &dbgen.Organization{}
			*org = orgs[index].Organization
			_ = impl.cache.Set(ctx, cacheKey, org)

			return org, dbgen.NullAccessLevel{Valid: true, AccessLevel: orgs[index].Level}, nil
		}
	}

	if impl.querier == nil {
		return nil, nullAccessLevelNull, ErrMaintenance
	}

	// NOTE: we don't return the whole row from org_users in query and instead we only get the level back
	// left join and embed() do not work together in sqlc (https://github.com/sqlc-dev/sqlc/issues/2348)
	orgAndAccess, err := impl.querier.GetOrganizationWithAccess(ctx, &dbgen.GetOrganizationWithAccessParams{
		ID:     orgID,
		UserID: Int(userID),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			_ = impl.cache.SetMissing(ctx, cacheKey)
			return nil, nullAccessLevelNull, ErrRecordNotFound
		}

		slog.ErrorContext(ctx, "Failed to retrieve organization by ID", "orgID", orgID, common.ErrAttr(err))

		return nil, nullAccessLevelNull, err
	}

	// when sqlc will be able to do embed() as a pointer, we can remove this copying
	org := &dbgen.Organization{}
	*org = orgAndAccess.Organization

	_ = impl.cache.Set(ctx, cacheKey, org)

	if org.UserID.Int32 == userID {
		return org, nullAccessLevelOwner, nil
	}

	return org, orgAndAccess.Level, nil
}

func (impl *BusinessStoreImpl) cacheProperty(ctx context.Context, property *dbgen.Property) {
	if property == nil {
		return
	}

	normalizePropertyDomain(ctx, property)
	key := PropertyByIDCacheKey(property.ID)
	_ = impl.cache.Set(ctx, key, property)
	sitekey := UUIDToSiteKey(property.ExternalID)
	_ = impl.cache.SetEx(ctx, PropertyBySitekeyCacheKey(sitekey), property, propertyTTL, defaultCacheRefresh)
}

func (impl *BusinessStoreImpl) cacheForm(ctx context.Context, form *dbgen.Form) {
	if form == nil {
		return
	}

	_ = impl.cache.Set(ctx, formByIDCacheKey(form.ID), form)
	if externalID := UUIDToString(form.ExternalID); len(externalID) > 0 {
		_ = impl.cache.SetEx(ctx, FormByExternalIDCacheKey(externalID), form, formTTL, defaultCacheRefresh)
	}
}

func (impl *BusinessStoreImpl) invalidateFormCache(ctx context.Context, form *dbgen.Form) {
	if form == nil {
		return
	}

	if externalID := UUIDToString(form.ExternalID); len(externalID) > 0 {
		_ = impl.cache.Delete(ctx, FormByExternalIDCacheKey(externalID))
	}
	_ = impl.cache.Delete(ctx, formByIDCacheKey(form.ID))
}

func (impl *BusinessStoreImpl) deleteCachedForm(ctx context.Context, form *dbgen.Form) {
	if form == nil {
		return
	}

	// we pass invalid ID because we set missing below rather than just delete
	impl.invalidateOrgFormsCache(ctx, form.OrgID.Int32, &invalidFormID)

	if externalID := UUIDToString(form.ExternalID); len(externalID) > 0 {
		_ = impl.cache.SetMissing(ctx, FormByExternalIDCacheKey(externalID))
	}
	_ = impl.cache.SetMissing(ctx, formByIDCacheKey(form.ID))
	_ = impl.cache.Delete(ctx, orgFormsCountCacheKey(form.OrgID.Int32))
}

func (impl *BusinessStoreImpl) deleteCachedProperty(ctx context.Context, property *dbgen.Property) {
	if property == nil {
		return
	}

	// invalidate org properties in cache as we just deleted a property
	impl.invalidateOrgPropertiesCache(ctx, property.OrgID.Int32, &property.ID)

	_ = impl.cache.Delete(ctx, orgPropertiesCountCacheKey(property.OrgID.Int32))
	impl.invalidateOrganizationStatsCache(ctx, property.OrgOwnerID.Int32)
	_ = impl.cache.Delete(ctx, userPropertiesCountCacheKey(property.CreatorID.Int32))
	_ = impl.cache.Delete(ctx, userPropertiesCountCacheKey(property.OrgOwnerID.Int32))

	// cache mostly used in API server
	sitekey := UUIDToSiteKey(property.ExternalID)
	_ = impl.cache.SetMissing(ctx, PropertyBySitekeyCacheKey(sitekey))
	_ = impl.cache.SetMissing(ctx, EdgeSettingsBySitekeyCacheKey(sitekey))
	_ = impl.cache.SetMissing(ctx, PropertyByIDCacheKey(property.ID))
}

func (impl *BusinessStoreImpl) invalidatePropertyCache(ctx context.Context, property *dbgen.Property) {
	if property == nil {
		return
	}

	sitekey := UUIDToSiteKey(property.ExternalID)
	_ = impl.cache.Delete(ctx, PropertyBySitekeyCacheKey(sitekey))
	_ = impl.cache.Delete(ctx, EdgeSettingsBySitekeyCacheKey(sitekey))
	_ = impl.cache.Delete(ctx, PropertyByIDCacheKey(property.ID))
}

func (impl *BusinessStoreImpl) GetCachedOrgProperties(ctx context.Context, orgID int32) ([]*dbgen.Property, error) {
	return FetchCachedArray[dbgen.Property](ctx, impl.cache, orgPropertiesCacheKey(orgID, OrgPropertiesSortDateAscending))
}

func (impl *BusinessStoreImpl) retrieveOrgProperty(ctx context.Context, orgID, propID int32) (*dbgen.Property, error) {
	cacheKey := PropertyByIDCacheKey(propID)

	if prop, err := FetchCachedOne[dbgen.Property](ctx, impl.cache, cacheKey); err == nil {
		return prop, nil
	} else if err == ErrNegativeCacheHit {
		return nil, ErrNegativeCacheHit
	}

	if properties, err := FetchCachedArray[dbgen.Property](ctx, impl.cache, orgPropertiesCacheKey(orgID, OrgPropertiesSortDateAscending)); err == nil {
		if index := slices.IndexFunc(properties, func(p *dbgen.Property) bool { return p.ID == propID }); index != -1 {
			property := new(dbgen.Property)
			*property = *properties[index]
			impl.cacheProperty(ctx, property)
			return property, nil
		}
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	property, err := impl.querier.GetPropertyByID(ctx, propID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			_ = impl.cache.SetMissing(ctx, cacheKey)
			return nil, ErrRecordNotFound
		}

		slog.ErrorContext(ctx, "Failed to retrieve property by ID", "propID", propID, common.ErrAttr(err))

		return nil, err
	}

	impl.cacheProperty(ctx, property)

	return property, nil
}

func (impl *BusinessStoreImpl) RetrieveSubscription(ctx context.Context, sID int32, skipCache bool) (*dbgen.Subscription, error) {
	reader := &StoreOneReader[int32, dbgen.Subscription]{
		CacheKey:    SubscriptionCacheKey(sID),
		Cache:       impl.cache,
		TTL:         DefaultCacheTTL,
		Refresh:     SubscriptionRefresh,
		DropInvalid: true,
	}

	if impl.querier != nil {
		reader.QueryKeyFunc = QueryKeyInt
		reader.QueryFunc = impl.querier.GetSubscriptionByID
	}

	if skipCache {
		return reader.Query(ctx)
	} else {
		return reader.Read(ctx)
	}
}

func (impl *BusinessStoreImpl) FindOrgProperty(ctx context.Context, name string, org *dbgen.Organization) (*dbgen.Property, error) {
	if (org == nil) || (len(name) == 0) {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	property, err := impl.querier.GetOrgPropertyByName(ctx, &dbgen.GetOrgPropertyByNameParams{
		OrgID: Int(org.ID),
		Name:  name,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrRecordNotFound
		}

		slog.ErrorContext(ctx, "Failed to retrieve property by name", "name", name, common.ErrAttr(err))

		return nil, err
	}

	return property, nil
}

func (impl *BusinessStoreImpl) FindOrgForm(ctx context.Context, name string, org *dbgen.Organization) (*dbgen.Form, error) {
	if (org == nil) || (len(name) == 0) {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	form, err := impl.querier.GetOrgFormByName(ctx, &dbgen.GetOrgFormByNameParams{
		OrgID: Int(org.ID),
		Name:  name,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrRecordNotFound
		}

		slog.ErrorContext(ctx, "Failed to retrieve form by name", "name", name, common.ErrAttr(err))

		return nil, err
	}

	return form, nil
}

func (impl *BusinessStoreImpl) FindOrg(ctx context.Context, name string, user *dbgen.User) (*dbgen.Organization, error) {
	if len(name) == 0 {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	org, err := impl.querier.FindUserOrgByName(ctx, &dbgen.FindUserOrgByNameParams{
		UserID: Int(user.ID),
		Name:   name,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrRecordNotFound
		}

		slog.ErrorContext(ctx, "Failed to retrieve org by name", "name", name, common.ErrAttr(err))

		return nil, err
	}

	return org, nil
}

// BackfillPropertyDomains processes at most limit batches. A zero limit runs until no rows remain.
func (impl *BusinessStoreImpl) BackfillPropertyDomains(ctx context.Context, batchSize, limit int32) error {
	if batchSize <= 0 || limit < 0 {
		return ErrInvalidInput
	}
	if impl.querier == nil {
		return ErrMaintenance
	}

	query := &dbgen.GetPropertyDomainsToNormalizeParams{BatchSize: batchSize}
	var total, skipped int64
	for batches := int32(0); limit == 0 || batches < limit; batches++ {
		batch, err := impl.querier.GetPropertyDomainsToNormalize(ctx, query)
		if err != nil {
			return err
		}
		if batch.BatchCount == 0 {
			slog.InfoContext(ctx, "Property domain backfill complete", "processed", total, "skipped", skipped)
			return nil
		}
		for i, domain := range batch.Domains {
			ascii := propertyDomainOverride(ctx, domain)
			if !ascii.Valid {
				// Keep the original domain and mark it checked so limited runs can advance.
				ascii = Text("")
				skipped++
			}
			batch.Domains[i] = ascii.String
		}
		if len(batch.Ids) > 0 {
			if err := impl.querier.BackfillPropertyDomains(ctx, &dbgen.BackfillPropertyDomainsParams{
				Ids:     batch.Ids,
				Domains: batch.Domains,
			}); err != nil {
				return err
			}
		}
		query.AfterID = batch.LastID
		total += batch.BatchCount
		slog.DebugContext(ctx, "Backfilled property domains", "lastID", batch.LastID, "processed", total)
	}
	slog.InfoContext(ctx, "Property domain backfill reached batch limit", "limit", limit, "processed", total, "skipped", skipped)
	return nil
}

func (impl *BusinessStoreImpl) CreateNewProperty(ctx context.Context, params *dbgen.CreatePropertyParams, org *dbgen.Organization) (*dbgen.Property, *common.AuditLogEvent, error) {
	if params == nil || params.Name == "" {
		return nil, nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, nil, ErrMaintenance
	}

	params.OrgID = Int(org.ID)
	params.OrgOwnerID = org.UserID
	params.Domain = PropertyDomainForStorage(params.Domain)
	params.DomainASCII = propertyDomainOverride(ctx, params.Domain)

	property, err := impl.querier.CreateProperty(ctx, params)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to create property in DB", "name", params.Name, "org", params.OrgID, common.ErrAttr(err))
		return nil, nil, err
	}

	slog.InfoContext(ctx, "Created new property", "id", property.ID, "name", params.Name, "org", params.OrgID)

	// invalidate org properties in cache as we just created a new property
	impl.invalidateOrgPropertiesCache(ctx, params.OrgID.Int32, &invalidPropertyID)
	_ = impl.cache.Delete(ctx, userPropertiesCountCacheKey(property.CreatorID.Int32))
	_ = impl.cache.Delete(ctx, userPropertiesCountCacheKey(property.OrgOwnerID.Int32))
	_ = impl.cache.Delete(ctx, orgPropertiesCountCacheKey(property.OrgID.Int32))
	impl.invalidateOrganizationStatsCache(ctx, property.OrgOwnerID.Int32)

	impl.cacheProperty(ctx, property)

	auditEvent := newCreatePropertyAuditLogEvent(property, org)

	return property, auditEvent, nil
}

func (impl *BusinessStoreImpl) CreateNewForm(
	ctx context.Context,
	propertyParams *dbgen.CreatePropertyParams,
	formParams *dbgen.CreateFormParams,
	org *dbgen.Organization,
) (*dbgen.Form, *dbgen.Property, []*common.AuditLogEvent, error) {
	if (propertyParams == nil) || (formParams == nil) || (len(formParams.Name) == 0) || (len(formParams.URL) == 0) {
		return nil, nil, nil, ErrInvalidInput
	}

	if len(formParams.URL) > MaxFormURLLength {
		return nil, nil, nil, ErrInvalidInput
	}

	if len(propertyParams.Name) == 0 {
		propertyParams.Name = formParams.Name
		if len(propertyParams.Name)+len(formPropertyNameSuffix) <= maxPropertyNameLength {
			propertyParams.Name += formPropertyNameSuffix
		}
	}

	property, auditEvent, err := impl.CreateNewProperty(ctx, propertyParams, org)
	if err != nil {
		return nil, nil, nil, err
	}

	formParams.PropertyID = property.ID
	if formParams.Method == "" {
		formParams.Method = dbgen.FormMethodPost
	}
	formParams.RequestsPerMinute = max(10, min(60, formParams.RequestsPerMinute))

	formParams.CreatorID = property.CreatorID
	formParams.OrgID = property.OrgID
	formParams.OrgOwnerID = property.OrgOwnerID

	form, err := impl.querier.CreateForm(ctx, formParams)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to create form in DB", "propertyID", property.ID, common.ErrAttr(err))
		return nil, nil, nil, err
	}

	slog.InfoContext(ctx, "Created new form", "formID", form.ID, "propertyID", form.PropertyID)
	impl.invalidateOrgFormsCache(ctx, org.ID, &invalidFormID)
	impl.cacheForm(ctx, form)
	_ = impl.cache.Delete(ctx, orgFormsCountCacheKey(property.OrgID.Int32))
	_ = impl.cache.Delete(ctx, userFormsCountCacheKey(form.OrgOwnerID.Int32))
	impl.invalidateOrganizationStatsCache(ctx, property.OrgOwnerID.Int32)

	auditEvents := []*common.AuditLogEvent{auditEvent, newCreateFormAuditLogEvent(form, org)}
	return form, property, auditEvents, nil
}

func (impl *BusinessStoreImpl) GetCachedPropertyByID(ctx context.Context, propertyID int32) (*dbgen.Property, error) {
	return FetchCachedOne[dbgen.Property](ctx, impl.cache, PropertyByIDCacheKey(propertyID))
}

func createPropertyFromUpdate(row *dbgen.UpdatePropertyRow) *dbgen.Property {
	return &dbgen.Property{
		ID:                        row.ID,
		Name:                      row.Name,
		ExternalID:                row.ExternalID,
		OrgID:                     row.OrgID,
		CreatorID:                 row.CreatorID,
		OrgOwnerID:                row.OrgOwnerID,
		Domain:                    row.Domain,
		DomainASCII:               row.DomainASCII,
		Level:                     row.Level,
		Salt:                      row.Salt,
		Growth:                    row.Growth,
		CreatedAt:                 row.CreatedAt,
		UpdatedAt:                 row.UpdatedAt,
		DeletedAt:                 row.DeletedAt,
		ValidityInterval:          row.ValidityInterval,
		EdgeTokenValidityInterval: row.EdgeTokenValidityInterval,
		AllowSubdomains:           row.AllowSubdomains,
		AllowLocalhost:            row.AllowLocalhost,
		MaxReplayCount:            row.MaxReplayCount,
		Enabled:                   row.Enabled,
		ShowNotice:                row.ShowNotice,
		Challenge:                 row.Challenge,
	}
}

func createFormFromUpdate(row *dbgen.UpdateFormRow) *dbgen.Form {
	return &dbgen.Form{
		ID:                row.ID,
		Name:              row.Name,
		ExternalID:        row.ExternalID,
		OrgID:             row.OrgID,
		CreatorID:         row.CreatorID,
		OrgOwnerID:        row.OrgOwnerID,
		URL:               row.URL,
		CreatedAt:         row.CreatedAt,
		UpdatedAt:         row.UpdatedAt,
		DeletedAt:         row.DeletedAt,
		PropertyID:        row.PropertyID,
		Fields:            row.Fields,
		RequestsPerMinute: row.RequestsPerMinute,
		RetryRequestCount: row.RetryRequestCount,
		Method:            row.Method,
		RedirectCount:     row.RedirectCount,
		Enabled:           row.Enabled,
		Active:            row.Active,
	}
}

func (impl *BusinessStoreImpl) UpdateForm(ctx context.Context, org *dbgen.Organization, user *dbgen.User, params *dbgen.UpdateFormParams) (*dbgen.Form, *common.AuditLogEvent, error) {
	if (params == nil) || (user == nil) {
		return nil, nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, nil, ErrMaintenance
	}

	params.CreatorID = Int(user.ID)
	if org != nil {
		params.OrgID = Int(org.ID)
	}

	updatedForm, err := impl.querier.UpdateForm(ctx, params)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			flog := slog.With("formID", params.ID, "userID", user.ID)
			if form, err := FetchCachedOne[dbgen.Form](ctx, impl.cache, formByIDCacheKey(params.ID)); err == nil {
				flog = flog.With("orgOwnerID", form.OrgOwnerID.Int32, "creatorID", form.CreatorID.Int32)
			}
			flog.WarnContext(ctx, "Cannot update form in DB")

			return nil, nil, ErrPermissions
		}

		slog.ErrorContext(ctx, "Failed to update form in DB", "name", params.Name, "formID", params.ID, "userID", user.ID, common.ErrAttr(err))
		return nil, nil, err
	}

	slog.InfoContext(ctx, "Updated form", "name", updatedForm.Name, "formID", updatedForm.ID)

	cacheForm := createFormFromUpdate(updatedForm)
	impl.invalidateOrgFormsCache(ctx, updatedForm.OrgID.Int32, &updatedForm.ID)
	impl.cacheForm(ctx, cacheForm)
	_ = impl.cache.Delete(ctx, formAuditLogsCacheKey(updatedForm.ID))

	auditEvent := newUpdateFormAuditLogEvent(cacheForm, updatedForm, org, user)

	return cacheForm, auditEvent, nil
}

func (impl *BusinessStoreImpl) DeactivateForms(ctx context.Context, ids []int32) ([]*dbgen.Form, error) {
	if len(ids) == 0 {
		return []*dbgen.Form{}, nil
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	forms, err := impl.querier.DeactivateForms(ctx, ids)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to deactivate forms", "count", len(ids), common.ErrAttr(err))
		return nil, err
	}

	for _, form := range forms {
		impl.invalidateOrgFormsCache(ctx, form.OrgID.Int32, &form.ID)
		impl.cacheForm(ctx, form)
		_ = impl.cache.Delete(ctx, orgFormsCountCacheKey(form.OrgID.Int32))
	}

	slog.InfoContext(ctx, "Deactivated forms", "requested", len(ids), "affected", len(forms))

	return forms, nil
}

func (impl *BusinessStoreImpl) MoveForm(
	ctx context.Context,
	user *dbgen.User,
	form *dbgen.Form,
	property *dbgen.Property,
	org *dbgen.GetUserOrganizationsRow,
) (*dbgen.Form, *dbgen.Property, []*common.AuditLogEvent, error) {
	if impl.querier == nil {
		return nil, nil, nil, ErrMaintenance
	}

	if (user == nil) || (form == nil) || (property == nil) || (org == nil) {
		return nil, nil, nil, ErrInvalidInput
	}

	if form.OrgID.Int32 == org.Organization.ID {
		slog.WarnContext(ctx, "Form is already in the destination org", "formID", form.ID, "orgID", form.OrgID.Int32)
		return nil, nil, nil, ErrInvalidInput
	}

	oldOrgID := form.OrgID.Int32

	updatedForm, err := impl.querier.MoveForm(ctx, &dbgen.MoveFormParams{
		ID:         form.ID,
		OrgID:      Int(org.Organization.ID),
		OrgOwnerID: org.Organization.UserID,
		UserID:     Int(user.ID),
	})
	if err != nil {
		slog.ErrorContext(ctx, "Failed to move form to another org", "formID", form.ID, "oldOrgID", oldOrgID, "newOrgID", org.Organization.ID, common.ErrAttr(err))
		return nil, nil, nil, err
	}

	updatedProperty, err := impl.querier.MovePropertyWithForm(ctx, &dbgen.MovePropertyWithFormParams{
		ID:         property.ID,
		OrgID:      Int(org.Organization.ID),
		OrgOwnerID: org.Organization.UserID,
		UserID:     Int(user.ID),
	})
	if err != nil {
		slog.ErrorContext(ctx, "Failed to move form property to another org", "formID", form.ID, "propertyID", property.ID, "oldOrgID", oldOrgID, "newOrgID", org.Organization.ID, common.ErrAttr(err))
		return nil, nil, nil, err
	}

	slog.InfoContext(ctx, "Moved form to another org", "formID", form.ID, "propertyID", property.ID, "oldOrgID", oldOrgID, "newOrgID", org.Organization.ID)

	impl.invalidateOrgFormsCache(ctx, oldOrgID, &updatedForm.ID)
	impl.invalidateOrgFormsCache(ctx, updatedForm.OrgID.Int32, &updatedForm.ID)
	_ = impl.cache.Delete(ctx, orgFormsCountCacheKey(oldOrgID))
	_ = impl.cache.Delete(ctx, orgFormsCountCacheKey(updatedForm.OrgID.Int32))
	_ = impl.cache.Delete(ctx, userFormsCountCacheKey(form.OrgOwnerID.Int32))
	_ = impl.cache.Delete(ctx, userFormsCountCacheKey(updatedForm.OrgOwnerID.Int32))
	impl.invalidateOrgPropertiesCache(ctx, oldOrgID, &updatedProperty.ID)
	impl.invalidateOrgPropertiesCache(ctx, updatedProperty.OrgID.Int32, &updatedProperty.ID)
	_ = impl.cache.Delete(ctx, orgPropertiesCountCacheKey(oldOrgID))
	_ = impl.cache.Delete(ctx, orgPropertiesCountCacheKey(updatedProperty.OrgID.Int32))
	_ = impl.cache.Delete(ctx, userPropertiesCountCacheKey(property.OrgOwnerID.Int32))
	_ = impl.cache.Delete(ctx, userPropertiesCountCacheKey(updatedProperty.OrgOwnerID.Int32))

	impl.invalidateOrganizationStatsCache(ctx, form.OrgOwnerID.Int32)
	impl.invalidateOrganizationStatsCache(ctx, updatedForm.OrgOwnerID.Int32)

	impl.cacheForm(ctx, updatedForm)
	impl.cacheProperty(ctx, updatedProperty)
	_ = impl.cache.Delete(ctx, EdgeSettingsBySitekeyCacheKey(UUIDToSiteKey(updatedProperty.ExternalID)))

	auditEvents := []*common.AuditLogEvent{
		newMoveFormAuditLogEvent(user, updatedForm, oldOrgID, org.Organization.Name),
		newMovePropertyAuditLogEvent(user, updatedProperty, oldOrgID, updatedProperty.OrgID.Int32),
	}

	return updatedForm, updatedProperty, auditEvents, nil
}

func (impl *BusinessStoreImpl) SoftDeleteForm(ctx context.Context, form *dbgen.Form, property *dbgen.Property, org *dbgen.Organization, user *dbgen.User) ([]*common.AuditLogEvent, error) {
	if (form == nil) || (property == nil) || (org == nil) || (user == nil) {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	deletedForm, err := impl.querier.SoftDeleteForm(ctx, form.ID)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to mark form as deleted in DB", "formID", form.ID, common.ErrAttr(err))
		return nil, err
	}

	deletedProperty, err := impl.querier.SoftDeletePropertyWithForm(ctx, property.ID)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to mark form property as deleted in DB", "formID", form.ID, "propertyID", property.ID, common.ErrAttr(err))
		return nil, err
	}

	slog.InfoContext(ctx, "Soft-deleted form", "formID", form.ID, "propertyID", property.ID)

	impl.deleteCachedForm(ctx, deletedForm)
	impl.deleteCachedProperty(ctx, deletedProperty)
	_ = impl.cache.Delete(ctx, userFormsCountCacheKey(deletedForm.OrgOwnerID.Int32))

	auditEvents := []*common.AuditLogEvent{
		newDeleteFormAuditLogEvent(form, org, user),
		newDeletePropertyAuditLogEvent(property, org, user),
	}

	return auditEvents, nil
}

func (impl *BusinessStoreImpl) UpdateProperty(ctx context.Context, org *dbgen.Organization, user *dbgen.User, params *dbgen.UpdatePropertyParams) (*dbgen.Property, *common.AuditLogEvent, error) {
	if (params == nil) || (user == nil) {
		return nil, nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, nil, ErrMaintenance
	}

	params.CreatorID = Int(user.ID)
	if org != nil {
		params.OrgID = Int(org.ID)
	}

	updatedProperty, err := impl.querier.UpdateProperty(ctx, params)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			plog := slog.With("propID", params.ID, "userID", user.ID)
			if property, err := FetchCachedOne[dbgen.Property](ctx, impl.cache, PropertyByIDCacheKey(params.ID)); err == nil {
				plog = plog.With("orgOwnerID", property.OrgOwnerID.Int32, "creatorID", property.CreatorID.Int32)
			}
			plog.WarnContext(ctx, "Cannot update property in DB")

			return nil, nil, ErrPermissions
		}

		slog.ErrorContext(ctx, "Failed to update property in DB", "name", params.Name, "propID", params.ID, "userID", user.ID, common.ErrAttr(err))
		return nil, nil, err
	}

	slog.InfoContext(ctx, "Updated property", "name", updatedProperty.Name, "propID", updatedProperty.ID)

	cacheProperty := createPropertyFromUpdate(updatedProperty)
	// invalidate org properties in cache as we just created a new property
	impl.invalidateOrgPropertiesCache(ctx, updatedProperty.OrgID.Int32, &updatedProperty.ID)
	impl.cacheProperty(ctx, cacheProperty)
	_ = impl.cache.Delete(ctx, propertyAuditLogsCacheKey(updatedProperty.ID))
	if (updatedProperty.EdgeTokenValidityInterval != updatedProperty.OldEdgeTokenValidityInterval) ||
		(updatedProperty.Challenge != updatedProperty.OldChallenge) {
		_ = impl.cache.Delete(ctx, EdgeSettingsBySitekeyCacheKey(UUIDToSiteKey(cacheProperty.ExternalID)))
	}

	auditEvent := newUpdatePropertyAuditLogEvent(cacheProperty, updatedProperty, org, user)

	return cacheProperty, auditEvent, nil
}

func (impl *BusinessStoreImpl) checkAttachedFormLazy(ctx context.Context, orgID, propertyID int32, propertyName string) bool {
	if forms, err := FetchCachedArray[dbgen.Form](ctx, impl.cache, OrgFormsCacheKey(orgID, orgFormsCacheKeyStr)); err == nil {
		if index := slices.IndexFunc(forms, func(f *dbgen.Form) bool { return f.PropertyID == propertyID }); index != -1 {
			return true
		}
	}

	if strings.HasSuffix(propertyName, formPropertyNameSuffix) && (impl.querier != nil) {
		if _, err := impl.querier.GetFormByPropertyID(ctx, propertyID); err == nil {
			return true
		}
	}

	return false
}

func (impl *BusinessStoreImpl) SoftDeleteProperty(ctx context.Context, prop *dbgen.Property, org *dbgen.Organization, user *dbgen.User) (*common.AuditLogEvent, error) {
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	if impl.checkAttachedFormLazy(ctx, prop.OrgID.Int32, prop.ID, prop.Name) {
		slog.WarnContext(ctx, "Cannot delete property attached to form", "propID", prop.ID)
		return nil, ErrPropertyAttachedToForm
	}

	property, err := impl.querier.SoftDeleteProperty(ctx, prop.ID)
	if err != nil {
		if _, formErr := impl.querier.GetFormByPropertyID(ctx, prop.ID); formErr == nil {
			slog.WarnContext(ctx, "Cannot delete property attached to form", "propID", prop.ID)
			return nil, ErrPropertyAttachedToForm
		}
		slog.ErrorContext(ctx, "Failed to mark property as deleted in DB", "propID", prop.ID, common.ErrAttr(err))
		return nil, err
	}

	slog.InfoContext(ctx, "Soft-deleted property", "propID", prop.ID)

	impl.deleteCachedProperty(ctx, property)
	auditEvent := newDeletePropertyAuditLogEvent(prop, org, user)

	return auditEvent, nil
}

// NOTE: permissions check is bleeding into SQL query here as we're optimizing round trips to DB
func (impl *BusinessStoreImpl) SoftDeleteProperties(ctx context.Context, ids []int32, user *dbgen.User, org *dbgen.Organization) (map[int32]struct{}, []*common.AuditLogEvent, error) {
	if len(ids) == 0 {
		return map[int32]struct{}{}, []*common.AuditLogEvent{}, nil
	}

	if user == nil {
		return nil, nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, nil, ErrMaintenance
	}

	params := &dbgen.SoftDeletePropertiesParams{
		Column1:   ids,
		CreatorID: Int(user.ID),
	}

	if org != nil {
		params.OrgID = Int(org.ID)
	}

	properties, err := impl.querier.SoftDeleteProperties(ctx, params)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			slog.WarnContext(ctx, "Failed to mark properties as deleted in DB", "count", len(ids), common.ErrAttr(err))
			return nil, nil, ErrPermissions
		}

		slog.ErrorContext(ctx, "Failed to mark properties as deleted in DB", "count", len(ids), common.ErrAttr(err))
		return nil, nil, err
	}

	slog.InfoContext(ctx, "Soft-deleted properties", "count", len(properties))

	auditEvents := make([]*common.AuditLogEvent, 0, len(properties))
	deletedIDs := make(map[int32]struct{}, len(properties))

	for _, property := range properties {
		impl.deleteCachedProperty(ctx, property)
		auditEvents = append(auditEvents, newDeletePropertyAuditLogEvent(property, nil /*org*/, user))
		deletedIDs[property.ID] = struct{}{}
	}

	return deletedIDs, auditEvents, nil
}

type orgPropertiesQueryParams struct {
	OrgID  int32
	Offset int32
	Limit  int32
	Sort   OrgPropertiesSort
}

func (impl *BusinessStoreImpl) queryOrgProperties(ctx context.Context, params *orgPropertiesQueryParams) ([]*dbgen.Property, error) {
	var properties []*dbgen.Property
	var err error
	switch params.Sort {
	case OrgPropertiesSortDateDescending:
		properties, err = impl.querier.GetOrgPropertiesByDateDescending(ctx, &dbgen.GetOrgPropertiesByDateDescendingParams{
			OrgID:  Int(params.OrgID),
			Offset: params.Offset,
			Limit:  params.Limit,
		})
	case OrgPropertiesSortNameAscending:
		properties, err = impl.querier.GetOrgPropertiesByNameAscending(ctx, &dbgen.GetOrgPropertiesByNameAscendingParams{
			OrgID:  Int(params.OrgID),
			Offset: params.Offset,
			Limit:  params.Limit,
		})
	case OrgPropertiesSortNameDescending:
		properties, err = impl.querier.GetOrgPropertiesByNameDescending(ctx, &dbgen.GetOrgPropertiesByNameDescendingParams{
			OrgID:  Int(params.OrgID),
			Offset: params.Offset,
			Limit:  params.Limit,
		})
	default:
		properties, err = impl.querier.GetOrgPropertiesByDateAscending(ctx, &dbgen.GetOrgPropertiesByDateAscendingParams{
			OrgID:  Int(params.OrgID),
			Offset: params.Offset,
			Limit:  params.Limit,
		})
	}
	if err != nil {
		return nil, err
	}
	return properties, nil
}

func (impl *BusinessStoreImpl) RetrieveOrgProperties(ctx context.Context, org *dbgen.Organization, sort OrgPropertiesSort, offset, limit int) ([]*dbgen.Property, bool, error) {
	if (offset < 0) || (offset > math.MaxInt32) || (limit <= 0) {
		return nil, false, ErrInvalidInput
	}

	sort = ParseOrgPropertiesSort(string(sort))
	params := &orgPropertiesQueryParams{
		OrgID:  org.ID,
		Offset: int32(offset),
		Limit:  MaxOrgPropertiesPageSize + 1,
		Sort:   sort,
	}

	if offset == 0 {
		reader := &StoreArrayReader[*orgPropertiesQueryParams, dbgen.Property]{
			CacheKey:    orgPropertiesCacheKey(org.ID, sort),
			Cache:       impl.cache,
			DropInvalid: true,
		}

		if impl.querier != nil {
			reader.QueryKeyFunc = func(CacheKey) (*orgPropertiesQueryParams, error) { return params, nil }
			reader.QueryFunc = impl.queryOrgProperties
		}

		properties, err := reader.Read(ctx)
		if err != nil {
			return nil, false, err
		}

		finalProperties := properties[:min(len(properties), limit, MaxOrgPropertiesPageSize)]

		return finalProperties, len(properties) > len(finalProperties), nil
	}

	if impl.querier == nil {
		return nil, false, ErrMaintenance
	}

	actualLimit := min(MaxOrgPropertiesPageSize, limit)
	params.Limit = int32(actualLimit) + 1

	properties, err := impl.queryOrgProperties(ctx, params)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to retrieve org properties", "sort", sort, "offset", offset, "limit", actualLimit, "orgID", org.ID, common.ErrAttr(err))
		return nil, false, err
	}

	slog.DebugContext(ctx, "Retrieved org properties", "sort", sort, "offset", offset, "limit", actualLimit, "orgID", org.ID, "count", len(properties))

	return properties[:min(len(properties), actualLimit)], len(properties) == int(params.Limit), nil
}

func (impl *BusinessStoreImpl) RetrieveOrgPropertiesByDateAscending(ctx context.Context, org *dbgen.Organization, offset, limit int) ([]*dbgen.Property, bool, error) {
	return impl.RetrieveOrgProperties(ctx, org, OrgPropertiesSortDateAscending, offset, limit)
}

func (impl *BusinessStoreImpl) RetrieveOrgForms(ctx context.Context, org *dbgen.Organization, offset, limit int) ([]*dbgen.Form, bool, error) {
	if (offset < 0) || (offset > math.MaxInt32) || (limit <= 0) {
		return nil, false, ErrInvalidInput
	}

	params := &dbgen.GetOrgFormsParams{
		OrgID:  Int(org.ID),
		Offset: int32(offset),
		Limit:  MaxOrgPropertiesPageSize + 1,
	}

	if offset == 0 {
		reader := &StoreArrayReader[*dbgen.GetOrgFormsParams, dbgen.Form]{
			CacheKey:    OrgFormsCacheKey(org.ID, orgFormsCacheKeyStr),
			Cache:       impl.cache,
			DropInvalid: true,
		}

		if impl.querier != nil {
			reader.QueryKeyFunc = func(ck CacheKey) (*dbgen.GetOrgFormsParams, error) { return params, nil }
			reader.QueryFunc = impl.querier.GetOrgForms
		}

		forms, err := reader.Read(ctx)
		if err != nil {
			return nil, false, err
		}

		finalForms := forms[:min(len(forms), limit, MaxOrgPropertiesPageSize)]

		return finalForms, len(forms) > len(finalForms), nil
	}

	if impl.querier == nil {
		return nil, false, ErrMaintenance
	}

	actualLimit := min(MaxOrgPropertiesPageSize, limit)
	params.Limit = int32(actualLimit) + 1

	forms, err := impl.querier.GetOrgForms(ctx, params)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to retrieve org forms", "offset", offset, "limit", actualLimit, "orgID", org.ID, common.ErrAttr(err))
		return nil, false, err
	}

	slog.DebugContext(ctx, "Retrieved org forms", "offset", offset, "limit", actualLimit, "orgID", org.ID, "count", len(forms))

	return forms[:min(len(forms), actualLimit)], len(forms) == int(params.Limit), nil
}

func (impl *BusinessStoreImpl) RetrieveOrgSearch(ctx context.Context, org *dbgen.Organization, searchTerm string, offset, limit int) ([]*dbgen.SearchOrgRow, bool, error) {
	if (org == nil) || (offset < 0) || (offset > math.MaxInt32) || (limit <= 0) {
		return nil, false, ErrInvalidInput
	}
	if impl.querier == nil {
		return nil, false, ErrMaintenance
	}

	actualLimit := min(MaxOrgSearchPageSize, limit)
	params := &dbgen.SearchOrgParams{
		SearchTerm:   searchTerm,
		ResultOffset: int32(offset),
		ResultLimit:  int32(actualLimit + 1),
		OrgID:        org.ID,
	}

	var results []*dbgen.SearchOrgRow
	var err error
	if offset == 0 {
		reader := &StoreArrayReader[*dbgen.SearchOrgParams, dbgen.SearchOrgRow]{
			CacheKey:     orgSearchCacheKey(org.ID, searchTerm, actualLimit),
			Cache:        impl.cache,
			TTL:          time.Minute,
			QueryKeyFunc: func(CacheKey) (*dbgen.SearchOrgParams, error) { return params, nil },
			QueryFunc:    impl.querier.SearchOrg,
			DropInvalid:  true,
		}
		results, err = reader.Read(ctx)
	} else {
		results, err = impl.querier.SearchOrg(ctx, params)
	}
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return []*dbgen.SearchOrgRow{}, false, nil
		}
		slog.ErrorContext(ctx, "Failed to search organization", "orgID", org.ID, "offset", offset, "limit", actualLimit, common.ErrAttr(err))
		return nil, false, err
	}
	slog.DebugContext(ctx, "Retrieved organization search results", "orgID", org.ID, "offset", offset, "limit", actualLimit, "count", len(results))

	return results[:min(len(results), actualLimit)], len(results) > actualLimit, nil
}

func (impl *BusinessStoreImpl) UpdateOrganization(ctx context.Context, user *dbgen.User, org *dbgen.Organization, name string) (*dbgen.Organization, *common.AuditLogEvent, error) {
	if impl.querier == nil {
		return nil, nil, ErrMaintenance
	}

	oldName := org.Name

	updatedOrg, err := impl.querier.UpdateOrganization(ctx, &dbgen.UpdateOrganizationParams{
		Name: name,
		ID:   org.ID,
	})

	if err != nil {
		slog.ErrorContext(ctx, "Failed to update org in DB", "name", name, "orgID", org.ID, common.ErrAttr(err))
		return nil, nil, err
	}

	slog.InfoContext(ctx, "Updated organization", "name", name, "orgID", org.ID)

	cacheKey := OrgCacheKey(updatedOrg.ID)
	_ = impl.cache.Set(ctx, cacheKey, updatedOrg)
	// invalidate user org. in cache as we just updated name
	_ = impl.cache.Delete(ctx, UserOrgsCacheKey(updatedOrg.UserID.Int32))

	auditEvent := newUpdateOrgAuditLogEvent(user, updatedOrg, oldName)

	return updatedOrg, auditEvent, nil
}

func (impl *BusinessStoreImpl) SoftDeleteOrganization(ctx context.Context, org *dbgen.Organization, user *dbgen.User) (*common.AuditLogEvent, error) {
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	if affected, err := impl.querier.SoftDeleteUserOrganization(ctx, &dbgen.SoftDeleteUserOrganizationParams{
		ID:     org.ID,
		UserID: Int(user.ID),
	}); err != nil {
		slog.ErrorContext(ctx, "Failed to mark organization as deleted in DB", "orgID", org.ID, common.ErrAttr(err))
		return nil, err
	} else {
		slog.InfoContext(ctx, "Soft-deleted organization", "orgID", org.ID, "affected", affected)
	}

	// update caches
	_ = impl.cache.SetMissing(ctx, OrgCacheKey(org.ID))
	_ = impl.cache.Delete(ctx, orgPropertiesCountCacheKey(org.ID))
	impl.invalidateOrganizationStatsCache(ctx, user.ID)
	// invalidate user orgs in cache as we just deleted one
	_ = impl.cache.Delete(ctx, UserOrgsCacheKey(user.ID))
	_ = impl.cache.Delete(ctx, userPropertiesCountCacheKey(user.ID))

	auditEvent := newOrgAuditLogEvent(user.ID, org, common.AuditLogActionSoftDelete)

	return auditEvent, nil
}

// NOTE: by definition this does not include the owner as this relationship is set directly in the 'organizations' table
func (impl *BusinessStoreImpl) RetrieveOrganizationUsers(ctx context.Context, orgID int32) ([]*dbgen.GetOrganizationUsersRow, error) {
	reader := &StoreArrayReader[int32, dbgen.GetOrganizationUsersRow]{
		CacheKey:    orgUsersCacheKey(orgID),
		Cache:       impl.cache,
		DropInvalid: true,
	}

	if impl.querier != nil {
		reader.QueryKeyFunc = QueryKeyInt
		reader.QueryFunc = impl.querier.GetOrganizationUsers
	}

	return reader.Read(ctx)
}

// RetrieveOrganizationUsersWithEmailInvites returns all org members including email-only invites (where user_id is NULL)
func (impl *BusinessStoreImpl) RetrieveOrganizationUsersWithEmailInvites(ctx context.Context, orgID int32) ([]*dbgen.GetOrganizationUsersWithEmailInvitesRow, error) {
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	return impl.querier.GetOrganizationUsersWithEmailInvites(ctx, orgID)
}

func (impl *BusinessStoreImpl) InviteUserToOrg(ctx context.Context, user *dbgen.User, org *dbgen.Organization, inviteUser *dbgen.User) (*common.AuditLogEvent, error) {
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	_, err := impl.querier.InviteUserToOrg(ctx, &dbgen.InviteUserToOrgParams{
		OrgID:  org.ID,
		UserID: Int(inviteUser.ID),
	})

	if err != nil {
		slog.ErrorContext(ctx, "Failed to invite user to org", "orgID", org.ID, "userID", inviteUser.ID, common.ErrAttr(err))
		return nil, err
	}

	slog.InfoContext(ctx, "Added org membership invite", "orgID", org.ID, "userID", inviteUser.ID)

	// invalidate relevant caches
	_ = impl.cache.Delete(ctx, UserOrgsCacheKey(inviteUser.ID))
	_ = impl.cache.Delete(ctx, orgUsersCacheKey(org.ID))
	impl.invalidateOrganizationStatsCache(ctx, org.UserID.Int32)

	auditEvent := newOrgInviteAuditLogEvent(user, org, inviteUser)

	return auditEvent, nil
}

func (impl *BusinessStoreImpl) InviteEmailToOrg(ctx context.Context, user *dbgen.User, org *dbgen.Organization, email string) (*dbgen.OrganizationUser, *common.AuditLogEvent, error) {
	if impl.querier == nil {
		return nil, nil, ErrMaintenance
	}

	inviteRecord, err := impl.querier.InviteEmailToOrg(ctx, &dbgen.InviteEmailToOrgParams{
		OrgID: org.ID,
		Email: email,
	})

	if err != nil {
		slog.ErrorContext(ctx, "Failed to invite email to org", "orgID", org.ID, "email", email, common.ErrAttr(err))
		return nil, nil, err
	}

	slog.InfoContext(ctx, "Added org membership invite for email", "orgID", org.ID, "email", email, "inviteID", inviteRecord.ID)

	// invalidate org users cache
	_ = impl.cache.Delete(ctx, orgUsersCacheKey(org.ID))
	impl.invalidateOrganizationStatsCache(ctx, org.UserID.Int32)

	auditEvent := newOrgEmailInviteAuditLogEvent(user, org, email)

	// Set cache for the invite
	_ = impl.cache.Set(ctx, orgInviteCacheKey(inviteRecord.ID), inviteRecord)

	return inviteRecord, auditEvent, nil
}

func (impl *BusinessStoreImpl) GetCachedOrgInviteByID(ctx context.Context, inviteID int32) (*dbgen.OrganizationUser, error) {
	return FetchCachedOne[dbgen.OrganizationUser](ctx, impl.cache, orgInviteCacheKey(inviteID))
}

func (impl *BusinessStoreImpl) RetrieveOrgInviteByID(ctx context.Context, inviteID int32) (*dbgen.OrganizationUser, error) {
	reader := &StoreOneReader[int32, dbgen.OrganizationUser]{
		CacheKey:    orgInviteCacheKey(inviteID),
		Cache:       impl.cache,
		DropInvalid: true,
	}

	if impl.querier != nil {
		reader.QueryKeyFunc = QueryKeyInt
		reader.QueryFunc = impl.querier.GetOrgInviteByID
	}

	return reader.Read(ctx)
}

func (impl *BusinessStoreImpl) LinkOrgInviteToUser(ctx context.Context, inviteID int32, user *dbgen.User) (*dbgen.OrganizationUser, error) {
	if user == nil {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	orgUser, err := impl.querier.LinkOrgInviteToUser(ctx, &dbgen.LinkOrgInviteToUserParams{
		ID:     inviteID,
		UserID: Int(user.ID),
		Lower:  user.Email,
	})
	if err != nil {
		slog.ErrorContext(ctx, "Failed to link org invite to user", "inviteID", inviteID, "userID", user.ID, "email", user.Email, common.ErrAttr(err))
		return nil, err
	}

	slog.InfoContext(ctx, "Linked org invite to user", "inviteID", inviteID, "userID", user.ID, "email", user.Email)

	// update relevant caches
	_ = impl.cache.Set(ctx, orgInviteCacheKey(orgUser.ID), orgUser)
	_ = impl.cache.Delete(ctx, UserOrgsCacheKey(user.ID))

	return orgUser, nil
}

func (impl *BusinessStoreImpl) JoinOrg(ctx context.Context, orgID int32, user *dbgen.User) (*common.AuditLogEvent, error) {
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	affected, err := impl.querier.UpdateOrgMembershipLevel(ctx, &dbgen.UpdateOrgMembershipLevelParams{
		OrgID:   orgID,
		UserID:  Int(user.ID),
		Level:   dbgen.AccessLevelMember,
		Level_2: dbgen.AccessLevelInvited,
	})

	if err != nil {
		slog.ErrorContext(ctx, "Failed to accept org invite", "orgID", orgID, "userID", user.ID, common.ErrAttr(err))
		return nil, err
	}

	slog.InfoContext(ctx, "Accepted org invite", "orgID", orgID, "userID", user.ID, "affected", affected)

	// invalidate relevant caches
	_ = impl.cache.Delete(ctx, UserOrgsCacheKey(user.ID))
	_ = impl.cache.Delete(ctx, orgUsersCacheKey(orgID))

	var orgName string
	if org, err := FetchCachedOne[dbgen.Organization](ctx, impl.cache, OrgCacheKey(orgID)); err == nil {
		orgName = org.Name
	}

	auditEvent := newOrgMemberAuditLogEvent(orgID, orgName, user, common.AuditLogActionUpdate, string(dbgen.AccessLevelMember))

	return auditEvent, nil
}

func (impl *BusinessStoreImpl) LeaveOrg(ctx context.Context, orgID int32, user *dbgen.User) (*common.AuditLogEvent, error) {
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	affected, err := impl.querier.UpdateOrgMembershipLevel(ctx, &dbgen.UpdateOrgMembershipLevelParams{
		OrgID:   orgID,
		UserID:  Int(user.ID),
		Level:   dbgen.AccessLevelInvited,
		Level_2: dbgen.AccessLevelMember,
	})

	if err != nil {
		slog.ErrorContext(ctx, "Failed to leave org", "orgID", orgID, "userID", user.ID, common.ErrAttr(err))
		return nil, err
	}

	slog.InfoContext(ctx, "Left organization", "orgID", orgID, "userID", user.ID, "affected", affected)

	// invalidate relevant caches
	_ = impl.cache.Delete(ctx, UserOrgsCacheKey(user.ID))
	_ = impl.cache.Delete(ctx, orgUsersCacheKey(orgID))

	var orgName string
	if org, err := FetchCachedOne[dbgen.Organization](ctx, impl.cache, OrgCacheKey(orgID)); err == nil {
		orgName = org.Name
	}

	auditEvent := newOrgMemberAuditLogEvent(orgID, orgName, user, common.AuditLogActionDelete, "")

	return auditEvent, nil
}

func (impl *BusinessStoreImpl) RemoveUserFromOrg(ctx context.Context, user *dbgen.User, org *dbgen.Organization, userID int32) (*common.AuditLogEvent, error) {
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	if _, level, err := impl.retrieveOrganizationWithAccess(ctx, userID, org.ID); err == nil {
		if !level.Valid || ((level.AccessLevel != dbgen.AccessLevelInvited) && (level.AccessLevel != dbgen.AccessLevelMember)) {
			slog.WarnContext(ctx, "User is not in the organization", "orgID", org.ID, "userID", userID)
			return nil, ErrPermissions
		}
	} else {
		return nil, err
	}

	affected, err := impl.querier.RemoveUserFromOrg(ctx, &dbgen.RemoveUserFromOrgParams{
		OrgID:  org.ID,
		UserID: Int(userID),
	})

	if err != nil {
		slog.ErrorContext(ctx, "Failed to remove user from org", "orgID", org.ID, "userID", userID, common.ErrAttr(err))
		return nil, err
	}

	slog.InfoContext(ctx, "Removed user from org", "orgID", org.ID, "userID", userID, "affected", affected)

	// invalidate relevant caches
	_ = impl.cache.Delete(ctx, UserOrgsCacheKey(userID))
	_ = impl.cache.Delete(ctx, orgUsersCacheKey(org.ID))
	impl.invalidateOrganizationStatsCache(ctx, org.UserID.Int32)

	userEmail := ""
	if cachedUser, err := FetchCachedOne[dbgen.User](ctx, impl.cache, UserCacheKey(userID)); err == nil {
		userEmail = cachedUser.Email
	}

	auditEvent := newOrgMemberDeleteAuditLogEvent(user, org, userID, userEmail)

	return auditEvent, nil
}

func (impl *BusinessStoreImpl) RemoveEmailInviteFromOrg(ctx context.Context, user *dbgen.User, org *dbgen.Organization, inviteID int32) (*common.AuditLogEvent, error) {
	if (user == nil) || (org == nil) {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	email, err := impl.querier.RemoveUnlinkedOrgInviteByID(ctx, &dbgen.RemoveUnlinkedOrgInviteByIDParams{
		ID:    inviteID,
		OrgID: org.ID,
	})
	if err != nil {
		slog.ErrorContext(ctx, "Failed to remove org email invite", "inviteID", inviteID, "orgID", org.ID, common.ErrAttr(err))
		return nil, err
	}

	slog.InfoContext(ctx, "Removed org email invite", "inviteID", inviteID, "orgID", org.ID)

	_ = impl.cache.Delete(ctx, orgInviteCacheKey(inviteID))
	_ = impl.cache.Delete(ctx, orgUsersCacheKey(org.ID))
	impl.invalidateOrganizationStatsCache(ctx, org.UserID.Int32)

	auditEvent := newOrgMemberDeleteAuditLogEvent(user, org, 0 /*no linked user ID for email-only invites*/, email.String)

	return auditEvent, nil
}

func (impl *BusinessStoreImpl) UpdateUserSubscription(ctx context.Context, user *dbgen.User, subscription *dbgen.Subscription) (*dbgen.User, *common.AuditLogEvent, error) {
	if subscription == nil {
		return nil, nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, nil, ErrMaintenance
	}

	var oldSubscription *dbgen.Subscription
	if user.SubscriptionID.Valid {
		oldSubscription, _ = FetchCachedOne[dbgen.Subscription](ctx, impl.cache, SubscriptionCacheKey(user.SubscriptionID.Int32))
	}

	updatedUser, err := impl.querier.UpdateUserSubscription(ctx, &dbgen.UpdateUserSubscriptionParams{
		ID:                     user.ID,
		SubscriptionID:         Int(subscription.ID),
		ExpectedSubscriptionID: user.SubscriptionID,
	})

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, ErrSubscriptionLinkChanged
		}

		slog.ErrorContext(ctx, "Failed to update user subscription", "userID", user.ID, "subscriptionID", subscription.ID, common.ErrAttr(err))
		return nil, nil, err
	}

	var auditEvent *common.AuditLogEvent

	if user != nil {
		slog.InfoContext(ctx, "Updated user subscription", "userID", updatedUser.ID, "subscriptionID", subscription.ID)
		_ = impl.cache.Set(ctx, UserCacheKey(updatedUser.ID), updatedUser)

		auditEvent = newUpdateUserSubscriptionEvent(user, oldSubscription, subscription)
	}

	return updatedUser, auditEvent, nil
}

func (impl *BusinessStoreImpl) UpdateUser(ctx context.Context, user *dbgen.User, name string, newEmail, oldEmail string) (*common.AuditLogEvent, error) {
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	params := &dbgen.UpdateUserDataParams{
		Name:  name,
		Email: newEmail,
		ID:    user.ID,
	}

	updatedUser, err := impl.querier.UpdateUserData(ctx, params)

	if err != nil {
		slog.ErrorContext(ctx, "Failed to update user", "userID", user.ID, common.ErrAttr(err))
		return nil, err
	}

	slog.InfoContext(ctx, "Updated user", "userID", updatedUser.ID)

	var auditEvent *common.AuditLogEvent

	if user != nil {
		_ = impl.cache.Set(ctx, UserCacheKey(updatedUser.ID), updatedUser)

		auditEvent = newUpdateUserAuditLogEvent(user, updatedUser)
	}

	return auditEvent, nil
}

func (impl *BusinessStoreImpl) RetrieveUserAPIKeys(ctx context.Context, userID int32) ([]*dbgen.APIKey, error) {
	reader := &StoreArrayReader[*dbgen.GetUserAPIKeysParams, dbgen.APIKey]{
		CacheKey:    UserAPIKeysCacheKey(userID),
		Cache:       impl.cache,
		DropInvalid: true,
	}

	if impl.querier != nil {
		reader.QueryKeyFunc = func(CacheKey) (*dbgen.GetUserAPIKeysParams, error) {
			return &dbgen.GetUserAPIKeysParams{
				UserID: userID,
				AsOf:   Timestampz(time.Now().UTC()),
			}, nil
		}
		reader.QueryFunc = impl.querier.GetUserAPIKeys
	}

	keys, err := reader.Read(ctx)
	if err == nil {
		impl.cacheActiveAPIKeys(ctx, keys)
	}

	return keys, err
}

func (impl *BusinessStoreImpl) RetrieveUserAPIKeysWithExpired(ctx context.Context, userID, expiredLimit int32) (active, expired []*dbgen.APIKey, err error) {
	if expiredLimit <= 0 {
		keys, err := impl.RetrieveUserAPIKeys(ctx, userID)
		return keys, nil, err
	}
	if impl.querier == nil {
		return nil, nil, ErrMaintenance
	}

	asOf := time.Now().UTC()
	cacheKey := UserAPIKeysCacheKey(userID)
	keys, err := impl.querier.GetUserAPIKeys(ctx, &dbgen.GetUserAPIKeysParams{
		UserID:       userID,
		AsOf:         Timestampz(asOf),
		ExpiredLimit: expiredLimit,
	})
	if err != nil {
		cached, _ := FetchCachedArray[dbgen.APIKey](ctx, impl.cache, cacheKey)
		return cached, nil, err
	}

	for _, key := range keys {
		if key.ExpiresAt.InfinityModifier == pgtype.Infinity || key.ExpiresAt.Time.After(asOf) {
			active = append(active, key)
		} else {
			expired = append(expired, key)
		}
	}
	_ = impl.cache.Set(ctx, cacheKey, active)
	impl.cacheActiveAPIKeys(ctx, active)
	return active, expired, nil
}

func (impl *BusinessStoreImpl) cacheActiveAPIKeys(ctx context.Context, keys []*dbgen.APIKey) {
	for _, key := range keys {
		cacheKey := APIKeyCacheKey(UUIDToSecret(key.ExternalID))
		_ = impl.cache.SetEx(ctx, cacheKey, key, apiKeyTTL, defaultCacheRefresh)
	}
}

// GetCachedOnboardingAPIKeyEligibility checks for existing activity without loading cold caches.
// propertyID is zero before creation; afterward only the wizard's new property may be present.
func (impl *BusinessStoreImpl) GetCachedOnboardingAPIKeyEligibility(ctx context.Context, userID, orgID, propertyID int32) bool {
	orgs, err := FetchCachedArray[dbgen.GetUserOrganizationsRow](ctx, impl.cache, UserOrgsCacheKey(userID))
	if err != nil || len(orgs) != 1 || orgs[0] == nil || orgs[0].Organization.ID != orgID || orgs[0].Level != dbgen.AccessLevelOwner {
		return false
	}
	cacheReadOK := func(err error) bool {
		return err == nil || errors.Is(err, ErrCacheMiss) || errors.Is(err, ErrNegativeCacheHit)
	}
	for _, sort := range orgPropertiesSorts {
		properties, err := FetchCachedArray[dbgen.Property](ctx, impl.cache, orgPropertiesCacheKey(orgID, sort))
		if !cacheReadOK(err) || (len(properties) > 0 &&
			(propertyID == 0 || len(properties) != 1 || properties[0] == nil || properties[0].ID != propertyID)) {
			return false
		}
	}
	if forms, err := FetchCachedArray[dbgen.Form](ctx, impl.cache, OrgFormsCacheKey(orgID, orgFormsCacheKeyStr)); !cacheReadOK(err) || len(forms) > 0 {
		return false
	}
	if count, err := FetchCachedOne[int64](ctx, impl.cache, userPropertiesCountCacheKey(userID)); !cacheReadOK(err) ||
		(err == nil && (count == nil || (*count != 0 && (*count != 1 || propertyID == 0)))) {
		return false
	}
	if count, err := FetchCachedOne[int64](ctx, impl.cache, userFormsCountCacheKey(userID)); !cacheReadOK(err) ||
		(err == nil && (count == nil || *count != 0)) {
		return false
	}
	keys, err := FetchCachedArray[dbgen.APIKey](ctx, impl.cache, UserAPIKeysCacheKey(userID))
	return cacheReadOK(err) && len(keys) == 0
}

func (impl *BusinessStoreImpl) CreateAPIKey(ctx context.Context, user *dbgen.User, params *dbgen.CreateAPIKeyParams) (*dbgen.APIKey, *common.AuditLogEvent, error) {
	if len(params.Name) == 0 {
		return nil, nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, nil, ErrMaintenance
	}

	params.UserID = Int(user.ID)

	key, err := impl.querier.CreateAPIKey(ctx, params)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to create API key", "userID", user.ID, common.ErrAttr(err))
		return nil, nil, err
	}

	var auditEvent *common.AuditLogEvent

	if key != nil {
		slog.InfoContext(ctx, "Created API key", "userID", user.ID, "keyID", key.ID)

		secret := UUIDToSecret(key.ExternalID)
		cacheKey := APIKeyCacheKey(secret)
		_ = impl.cache.SetEx(ctx, cacheKey, key, apiKeyTTL, defaultCacheRefresh)

		// invalidate keys cache
		_ = impl.cache.Delete(ctx, UserAPIKeysCacheKey(user.ID))

		var orgName string
		if params.OrgID.Valid {
			if org, err := FetchCachedOne[dbgen.Organization](ctx, impl.cache, OrgCacheKey(params.OrgID.Int32)); err == nil {
				orgName = org.Name
			}
		}

		auditEvent = newAPIKeyAuditLogEvent(user, key, common.AuditLogActionCreate, orgName)
	}

	return key, auditEvent, nil
}

func (impl *BusinessStoreImpl) RotateAPIKey(ctx context.Context, user *dbgen.User, keyID int32) (*dbgen.APIKey, *common.AuditLogEvent, error) {
	if impl.querier == nil {
		return nil, nil, ErrMaintenance
	}

	var oldKey *dbgen.APIKey

	// to rotate we would want to drop old key from cache immediately (if we don't, not a big deal actually)
	// the reason we ONLY check in cache is because rotation is only available from when user opens settings
	// which means to show them the keys we should put them all in cache first when reading
	userKeysCacheKey := UserAPIKeysCacheKey(user.ID)
	if keys, err := FetchCachedArray[dbgen.APIKey](ctx, impl.cache, userKeysCacheKey); err == nil {
		if index := slices.IndexFunc(keys, func(key *dbgen.APIKey) bool { return key.ID == keyID }); index != -1 {
			oldKey = keys[index]
			secret := UUIDToSecret(oldKey.ExternalID)
			cacheKey := APIKeyCacheKey(secret)
			_ = impl.cache.Delete(ctx, cacheKey)
		} else {
			slog.WarnContext(ctx, "Old key not found in cached user keys", "userID", user.ID, "keyID", keyID)
		}
	}

	key, err := impl.querier.RotateAPIKey(ctx, &dbgen.RotateAPIKeyParams{
		ID:     keyID,
		UserID: Int(user.ID),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			slog.ErrorContext(ctx, "Failed to find API Key", "keyID", keyID, "userID", user.ID)
			return nil, nil, ErrRecordNotFound
		}

		slog.ErrorContext(ctx, "Failed to rotate API key", "keyID", keyID, "userID", user.ID, common.ErrAttr(err))
		return nil, nil, err
	}

	slog.InfoContext(ctx, "Rotated API Key", "keyID", keyID, "userID", user.ID)

	var auditEvent *common.AuditLogEvent

	if key != nil {
		secret := UUIDToSecret(key.ExternalID)
		cacheKey := APIKeyCacheKey(secret)
		_ = impl.cache.SetEx(ctx, cacheKey, key, apiKeyTTL, defaultCacheRefresh)

		auditEvent = newUpdateAPIKeyAuditLogEvent(user, oldKey, key)
	}

	_ = impl.cache.Delete(ctx, userKeysCacheKey)

	return key, auditEvent, nil
}

func (impl *BusinessStoreImpl) DeleteAPIKey(ctx context.Context, user *dbgen.User, keyID int32) (*common.AuditLogEvent, error) {
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	key, err := impl.querier.DeleteAPIKey(ctx, &dbgen.DeleteAPIKeyParams{
		ID:     keyID,
		UserID: Int(user.ID),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			slog.ErrorContext(ctx, "Failed to find API Key", "keyID", keyID, "userID", user.ID)
			return nil, ErrRecordNotFound
		}

		slog.ErrorContext(ctx, "Failed to delete API key", "keyID", keyID, "userID", user.ID, common.ErrAttr(err))
		return nil, err
	}

	slog.InfoContext(ctx, "Deleted API Key", "keyID", keyID, "userID", user.ID)

	// invalidate keys cache
	if key != nil {
		secret := UUIDToSecret(key.ExternalID)
		cacheKey := APIKeyCacheKey(secret)
		_ = impl.cache.Delete(ctx, cacheKey)
	}

	_ = impl.cache.Delete(ctx, UserAPIKeysCacheKey(user.ID))

	auditEvent := newAPIKeyAuditLogEvent(user, key, common.AuditLogActionDelete, "")

	return auditEvent, nil
}

func (impl *BusinessStoreImpl) DeleteExpiredAPIKeys(ctx context.Context, before time.Time) error {
	if impl.querier == nil {
		return ErrMaintenance
	}

	externalIDs, err := impl.querier.DeleteExpiredAPIKeys(ctx, Timestampz(before))
	if err != nil {
		slog.ErrorContext(ctx, "Failed to delete expired API keys", common.ErrAttr(err))
		return err
	}

	for _, externalID := range externalIDs {
		_ = impl.cache.Delete(ctx, APIKeyCacheKey(UUIDToSecret(externalID)))
	}
	slog.Log(ctx, common.LevelTrace, "Deleted expired API keys", "affected", len(externalIDs))
	return nil
}

func (impl *BusinessStoreImpl) UpdateAPIKeysLastUsedAt(ctx context.Context, apiKeyIDs []int32) error {
	if len(apiKeyIDs) == 0 {
		return nil
	}

	if impl.querier == nil {
		return ErrMaintenance
	}

	affected, err := impl.querier.UpdateAPIKeysLastUsedAt(ctx, apiKeyIDs)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to update API keys last used at", "count", len(apiKeyIDs), common.ErrAttr(err))
		return err
	}

	slog.DebugContext(ctx, "Updated API keys last used at", "count", len(apiKeyIDs), "affected", affected)

	return nil
}

func (impl *BusinessStoreImpl) RetrieveUsersWithoutSubscription(ctx context.Context, userIDs []int32, expiredTrialStatus string) ([]*dbgen.User, error) {
	if len(userIDs) == 0 {
		return []*dbgen.User{}, nil
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	users, err := impl.querier.GetUsersWithoutSubscription(ctx, &dbgen.GetUsersWithoutSubscriptionParams{
		UserIds:            userIDs,
		ExpiredTrialStatus: expiredTrialStatus,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return []*dbgen.User{}, nil
		}

		slog.ErrorContext(ctx, "Failed to retrieve users without subscriptions", "userIDs", len(userIDs), common.ErrAttr(err))

		return nil, err
	}

	slog.DebugContext(ctx, "Fetched users without subscriptions", "count", len(users), "userIDs", len(userIDs))

	return users, err
}

func (impl *BusinessStoreImpl) RetrieveLock(ctx context.Context, name string) (*dbgen.Lock, error) {
	if len(name) == 0 {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	result, err := impl.querier.GetLock(ctx, name)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// slog.WarnContext(ctx, "Lock is still taken", "name", name)
			return nil, ErrRecordNotFound
		}
		slog.ErrorContext(ctx, "Failed to get lock", "name", name, common.ErrAttr(err))
		return nil, err
	}

	slog.DebugContext(ctx, "Retrieved a lock", "name", name)

	return result, nil
}

func (impl *BusinessStoreImpl) AcquireLock(ctx context.Context, name string, data []byte, expiration time.Time) (*dbgen.Lock, error) {
	if (len(name) == 0) || expiration.IsZero() {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	lock, err := impl.querier.InsertLock(ctx, &dbgen.InsertLockParams{
		Name:      name,
		Data:      data,
		ExpiresAt: Timestampz(expiration),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// slog.WarnContext(ctx, "Lock is still taken", "name", name)
			return nil, ErrLocked
		}
		slog.ErrorContext(ctx, "Failed to acquire a lock", "name", name, common.ErrAttr(err))
		return nil, err
	}

	slog.DebugContext(ctx, "Acquired a lock", "name", name, "expires_at", lock.ExpiresAt.Time)

	return lock, nil
}

func (impl *BusinessStoreImpl) ReleaseLock(ctx context.Context, name string) error {
	if impl.querier == nil {
		return ErrMaintenance
	}
	affected, err := impl.querier.DeleteLock(ctx, name)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to release a lock", "name", name, common.ErrAttr(err))
	}

	slog.DebugContext(ctx, "Released a lock", "name", name, "affected", affected)

	return err
}

func (impl *BusinessStoreImpl) DeleteDeletedRecords(ctx context.Context, before time.Time) error {
	if before.IsZero() {
		return ErrInvalidInput
	}

	if impl.querier == nil {
		return ErrMaintenance
	}

	affected, err := impl.querier.DeleteDeletedRecords(ctx, Timestampz(before))
	if err != nil {
		slog.ErrorContext(ctx, "Failed to cleanup deleted records", "before", before, common.ErrAttr(err))
		return err
	}

	slog.InfoContext(ctx, "Cleaned up deleted records", "before", before, "affected", affected)

	return nil
}

func (impl *BusinessStoreImpl) RetrieveSoftDeletedProperties(ctx context.Context, before time.Time, limit int32) ([]*dbgen.GetSoftDeletedPropertiesRow, error) {
	if before.IsZero() {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	properties, err := impl.querier.GetSoftDeletedProperties(ctx, &dbgen.GetSoftDeletedPropertiesParams{
		DeletedAt: Timestampz(before),
		Limit:     limit,
	})

	if err != nil {
		slog.ErrorContext(ctx, "Failed to retrieve soft deleted properties", "before", before, common.ErrAttr(err))
		return nil, err
	}

	slog.DebugContext(ctx, "Fetched soft-deleted properties", "count", len(properties), "before", before)

	return properties, nil
}

func (impl *BusinessStoreImpl) DeleteProperties(ctx context.Context, ids []int32) error {
	if len(ids) == 0 {
		slog.WarnContext(ctx, "No properties to delete")
		return nil
	}

	if impl.querier == nil {
		return ErrMaintenance
	}

	affected, err := impl.querier.DeleteProperties(ctx, ids)

	if err != nil {
		slog.ErrorContext(ctx, "Failed to delete properties", "count", len(ids), common.ErrAttr(err))
		return err
	}

	slog.InfoContext(ctx, "Deleted properties", "count", len(ids), "affected", affected)

	return nil
}

func (impl *BusinessStoreImpl) RetrieveSoftDeletedForms(ctx context.Context, before time.Time, limit int32) ([]*dbgen.GetSoftDeletedFormsRow, error) {
	if before.IsZero() {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	forms, err := impl.querier.GetSoftDeletedForms(ctx, &dbgen.GetSoftDeletedFormsParams{
		DeletedAt: Timestampz(before),
		Limit:     limit,
	})

	if err != nil {
		slog.ErrorContext(ctx, "Failed to retrieve soft deleted forms", "before", before, common.ErrAttr(err))
		return nil, err
	}

	slog.DebugContext(ctx, "Fetched soft-deleted forms", "count", len(forms), "before", before)

	return forms, nil
}

func (impl *BusinessStoreImpl) DeleteForms(ctx context.Context, ids []int32) error {
	if len(ids) == 0 {
		slog.WarnContext(ctx, "No forms to delete")
		return nil
	}

	if impl.querier == nil {
		return ErrMaintenance
	}

	affected, err := impl.querier.DeleteForms(ctx, ids)

	if err != nil {
		slog.ErrorContext(ctx, "Failed to delete forms", "count", len(ids), common.ErrAttr(err))
		return err
	}

	slog.InfoContext(ctx, "Deleted forms", "count", len(ids), "affected", affected)

	return nil
}

func (impl *BusinessStoreImpl) RetrieveSoftDeletedOrganizations(ctx context.Context, before time.Time, limit int32) ([]*dbgen.GetSoftDeletedOrganizationsRow, error) {
	if before.IsZero() {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	organizations, err := impl.querier.GetSoftDeletedOrganizations(ctx, &dbgen.GetSoftDeletedOrganizationsParams{
		DeletedAt: Timestampz(before),
		Limit:     limit,
	})

	if err != nil {
		slog.ErrorContext(ctx, "Failed to retrieve soft deleted organizations", "before", before, common.ErrAttr(err))
		return nil, err
	}

	slog.DebugContext(ctx, "Fetched soft-deleted organizations", "count", len(organizations), "before", before)

	return organizations, nil
}

func (impl *BusinessStoreImpl) DeleteOrganizations(ctx context.Context, ids []int32) error {
	if len(ids) == 0 {
		slog.WarnContext(ctx, "No organizations to delete")
		return nil
	}

	if impl.querier == nil {
		return ErrMaintenance
	}

	affected, err := impl.querier.DeleteOrganizations(ctx, ids)

	if err != nil {
		slog.ErrorContext(ctx, "Failed to delete organizations", "count", len(ids), common.ErrAttr(err))
		return err
	}

	slog.InfoContext(ctx, "Deleted organizations", "count", len(ids), "affected", affected)

	return nil
}

func (impl *BusinessStoreImpl) RetrieveSoftDeletedUsers(ctx context.Context, before time.Time, limit int32) ([]*dbgen.GetSoftDeletedUsersRow, error) {
	if before.IsZero() {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	users, err := impl.querier.GetSoftDeletedUsers(ctx, &dbgen.GetSoftDeletedUsersParams{
		DeletedAt: Timestampz(before),
		Limit:     limit,
	})

	if err != nil {
		slog.ErrorContext(ctx, "Failed to retrieve soft deleted users", "before", before, common.ErrAttr(err))
		return nil, err
	}

	slog.DebugContext(ctx, "Fetched soft-deleted users", "count", len(users), "before", before)

	return users, nil
}

func (impl *BusinessStoreImpl) DeleteUsers(ctx context.Context, ids []int32) error {
	if len(ids) == 0 {
		slog.WarnContext(ctx, "No users to delete")
		return nil
	}

	if impl.querier == nil {
		return ErrMaintenance
	}

	affected, err := impl.querier.DeleteUsers(ctx, ids)

	if err != nil {
		slog.ErrorContext(ctx, "Failed to delete users", "count", len(ids), common.ErrAttr(err))
		return err
	}

	slog.InfoContext(ctx, "Deleted users", "count", len(ids), "affected", affected)

	return nil
}

func (impl *BusinessStoreImpl) RetrieveSystemNotification(ctx context.Context, id int32) (*dbgen.SystemNotification, error) {
	reader := &StoreOneReader[int32, dbgen.SystemNotification]{
		CacheKey:    notificationCacheKey(id),
		Cache:       impl.cache,
		DropInvalid: true,
	}

	if impl.querier != nil {
		reader.QueryKeyFunc = QueryKeyInt
		reader.QueryFunc = impl.querier.GetSystemNotificationById
	}

	return reader.Read(ctx)
}

func (impl *BusinessStoreImpl) RetrieveSystemUserNotification(ctx context.Context, tnow time.Time, userID int32) (*dbgen.SystemNotification, error) {
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	n, err := impl.querier.GetLastActiveSystemNotification(ctx, &dbgen.GetLastActiveSystemNotificationParams{
		Column1: Timestampz(tnow),
		UserID:  Int(userID),
	})

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrRecordNotFound
		}
		slog.ErrorContext(ctx, "Failed to retrieve system notification", "userID", userID, common.ErrAttr(err))
		return nil, err
	}

	cacheKey := notificationCacheKey(n.ID)
	_ = impl.cache.Set(ctx, cacheKey, n)

	slog.DebugContext(ctx, "Retrieved system notification", "userID", userID, "notifID", n.ID)

	return n, err
}

func (impl *BusinessStoreImpl) CreateSystemNotification(ctx context.Context, message string, tnow time.Time, duration *time.Duration, userID *int32) (*dbgen.SystemNotification, error) {
	if (len(message) == 0) || tnow.IsZero() {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	arg := &dbgen.CreateSystemNotificationParams{
		Message:   message,
		StartDate: Timestampz(tnow),
		EndDate:   pgtype.Timestamptz{Valid: false},
		UserID:    pgtype.Int4{Valid: false},
	}

	if duration != nil {
		arg.EndDate = Timestampz(tnow.Add(*duration))
	}

	if userID != nil {
		arg.UserID = Int(*userID)
	}

	n, err := impl.querier.CreateSystemNotification(ctx, arg)

	if err != nil {
		slog.ErrorContext(ctx, "Failed to create a system notification", common.ErrAttr(err))
		return nil, err
	}

	if n != nil {
		cacheKey := notificationCacheKey(n.ID)
		_ = impl.cache.Set(ctx, cacheKey, n)
	}

	slog.InfoContext(ctx, "Created system notification", "notifID", n.ID)

	return n, err
}

func (impl *BusinessStoreImpl) RetrieveProperties(ctx context.Context, limit int) ([]*dbgen.Property, error) {
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	properties, err := impl.querier.GetProperties(ctx, int32(limit))

	if err != nil {
		slog.ErrorContext(ctx, "Failed to retrieve properties", common.ErrAttr(err))
		return nil, err
	}

	slog.DebugContext(ctx, "Fetched properties", "count", len(properties))

	return properties, nil
}

func (impl *BusinessStoreImpl) RetrieveUserPropertiesCount(ctx context.Context, userID int32) (int64, error) {
	if impl.querier == nil {
		return 0, ErrMaintenance
	}

	cacheKey := userPropertiesCountCacheKey(userID)
	if count, err := FetchCachedOne[int64](ctx, impl.cache, cacheKey); err == nil {
		return *count, nil
	}

	count, err := impl.querier.GetUserPropertiesCount(ctx, Int(userID))
	if err != nil {
		slog.ErrorContext(ctx, "Failed to retrieve user properties count", "userID", userID, common.ErrAttr(err))
		return 0, err
	}

	slog.DebugContext(ctx, "Fetched user properties count", "userID", userID, "count", count)

	const propertiesCountTTL = 5 * time.Minute
	c := new(int64)
	*c = count
	_ = impl.cache.SetEx(ctx, cacheKey, c, propertiesCountTTL, defaultCacheRefresh)

	return count, nil
}

func (impl *BusinessStoreImpl) RetrieveUserFormsCount(ctx context.Context, userID int32) (int64, error) {
	if impl.querier == nil {
		return 0, ErrMaintenance
	}

	cacheKey := userFormsCountCacheKey(userID)
	if count, err := FetchCachedOne[int64](ctx, impl.cache, cacheKey); err == nil {
		return *count, nil
	}

	count, err := impl.querier.GetUserFormsCount(ctx, Int(userID))
	if err != nil {
		slog.ErrorContext(ctx, "Failed to retrieve user forms count", "userID", userID, common.ErrAttr(err))
		return 0, err
	}

	slog.DebugContext(ctx, "Fetched user forms count", "userID", userID, "count", count)

	const formsCountTTL = 5 * time.Minute
	c := new(int64)
	*c = count
	_ = impl.cache.SetEx(ctx, cacheKey, c, formsCountTTL, defaultCacheRefresh)

	return count, nil
}

func (impl *BusinessStoreImpl) GetCachedPropertyBySitekey(ctx context.Context, sitekey string) (*dbgen.Property, bool, error) {
	if sitekey == TestPropertySitekey {
		return nil, false, ErrTestProperty
	}

	// this check is important to keep as we depend on it at least in Sitekey() middleware
	if !CanBeValidSitekey(sitekey) {
		return nil, false, ErrInvalidInput
	}

	reader := &CachedRefreshReader[string, dbgen.Property]{
		Key:          sitekey,
		Cache:        impl.cache,
		CacheKeyFunc: PropertyBySitekeyCacheKey,
	}

	// we should NOT check for soft-deleted state because soft-deleted properties are deleted from cache in the first place
	return reader.Read(ctx)
}

func (impl *BusinessStoreImpl) RetrieveUser(ctx context.Context, id int32) (*dbgen.User, error) {
	user, err := impl.retrieveUser(ctx, id)
	if err != nil {
		return nil, err
	}

	if user.DeletedAt.Valid {
		slog.WarnContext(ctx, "User is soft-deleted", "userID", id, "deletedAt", user.DeletedAt.Time)
		return user, ErrSoftDeleted
	}

	if !user.Enabled {
		slog.WarnContext(ctx, "User is disabled", "userID", id)
		return user, ErrDisabled
	}

	return user, nil
}

func (impl *BusinessStoreImpl) RetrieveUserOrganization(ctx context.Context, user *dbgen.User, orgID int32) (*dbgen.Organization, dbgen.NullAccessLevel, error) {
	org, level, err := impl.retrieveOrganizationWithAccess(ctx, user.ID, orgID)
	if err != nil {
		return nil, dbgen.NullAccessLevel{}, err
	}

	if !level.Valid {
		slog.WarnContext(ctx, "User cannot access this org", "orgID", orgID, "userID", user.ID)
		return nil, dbgen.NullAccessLevel{}, ErrPermissions
	}

	if org.DeletedAt.Valid {
		slog.WarnContext(ctx, "Organization is soft-deleted", "orgID", orgID, "deletedAt", org.DeletedAt.Time)
		return org, level, ErrSoftDeleted
	}

	return org, level, nil
}

func (impl *BusinessStoreImpl) RetrieveOrgProperty(ctx context.Context, org *dbgen.Organization, propID int32) (*dbgen.Property, error) {
	property, err := impl.retrieveOrgProperty(ctx, org.ID, propID)
	if err != nil {
		return nil, err
	}

	if !property.OrgID.Valid || (property.OrgID.Int32 != org.ID) {
		slog.ErrorContext(ctx, "Property org does not match", "propertyOrgID", property.OrgID.Int32, "orgID", org.ID)
		return nil, ErrPermissions
	}

	if property.DeletedAt.Valid {
		slog.WarnContext(ctx, "Property is soft-deleted", "propID", propID, "deletedAt", property.DeletedAt.Time)
		return property, ErrSoftDeleted
	}

	return property, nil
}

func (impl *BusinessStoreImpl) CreateNewAccount(
	ctx context.Context,
	params *dbgen.CreateSubscriptionParams,
	email, name, orgName string,
	expectedUserID int32,
) (*dbgen.User, *dbgen.Organization, []*common.AuditLogEvent, error) {
	if (len(email) == 0) || (len(orgName) == 0) {
		return nil, nil, nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, nil, nil, ErrMaintenance
	}

	var subscription *dbgen.Subscription
	var err error
	var auditEvents []*common.AuditLogEvent

	if params != nil {
		subscription, err = impl.CreateNewSubscription(ctx, params)
		if err != nil {
			return nil, nil, nil, err
		}

		if existingUser, err := impl.FindUserByEmail(ctx, email); err == nil {
			slog.InfoContext(ctx, "User with such email already exists", "userID", existingUser.ID, "subscriptionID", existingUser.SubscriptionID, "expectedUserID", expectedUserID)

			if (existingUser.ID == expectedUserID) || ((expectedUserID == -1) && !existingUser.SubscriptionID.Valid) {
				if existingUser.SubscriptionID.Valid {
					if existingSubscription, err := impl.RetrieveSubscription(
						ctx,
						existingUser.SubscriptionID.Int32,
						true, /*skip cache*/
					); (err == nil) &&
						!IsInternalSubscription(existingSubscription.Source) {
						slog.ErrorContext(ctx, "Existing user already has external subscription",
							"existingUserID", existingUser.ID, "subscriptionID", existingSubscription.ID)
						return nil, nil, nil, ErrDuplicateAccount
					} else if err != nil {
						return nil, nil, nil, err
					}
				}

				updatedUser, auditEvent, err := impl.UpdateUserSubscription(ctx, existingUser, subscription)
				if err != nil {
					return nil, nil, nil, err
				}

				if auditEvent != nil {
					auditEvents = append(auditEvents, auditEvent)
				}

				return updatedUser, nil, auditEvents, nil
			}

			slog.ErrorContext(ctx, "Cannot update existing user with same email", "existingUserID", existingUser.ID,
				"expectedUserID", expectedUserID, "subscribed", existingUser.SubscriptionID.Valid, "email", email)

			return nil, nil, nil, ErrDuplicateAccount
		} else if errors.Is(err, ErrDisabled) || errors.Is(err, ErrSoftDeleted) {
			slog.WarnContext(ctx, "Email belongs to an unavailable account", "email", email, common.ErrAttr(err))
			return nil, nil, nil, ErrDuplicateAccount
		}
	}

	user, userAuditEvent, err := impl.createNewUser(ctx, email, name, subscription)
	if err != nil {
		return nil, nil, nil, err
	}

	if userAuditEvent != nil {
		auditEvents = append(auditEvents, userAuditEvent)
	}

	org, orgAuditEvent, err := impl.CreateNewOrganization(ctx, orgName, user.ID)
	if err != nil {
		return nil, nil, nil, err
	}

	if orgAuditEvent != nil {
		auditEvents = append(auditEvents, orgAuditEvent)
	}

	return user, org, auditEvents, nil
}

func (impl *BusinessStoreImpl) CreateNotificationTemplate(ctx context.Context, name, tplHTML, tplText, hash string) (*dbgen.NotificationTemplate, error) {
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	t, err := impl.querier.CreateNotificationTemplate(ctx, &dbgen.CreateNotificationTemplateParams{
		Name:        name,
		ContentHtml: tplHTML,
		ContentText: tplText,
		ExternalID:  hash,
	})

	if err != nil {
		slog.ErrorContext(ctx, "Failed to create notification template", "name", name, "hash", hash, common.ErrAttr(err))
		return nil, err
	}

	slog.InfoContext(ctx, "Upserted notification template", "name", name, "hash", hash)

	return t, nil
}

func (impl *BusinessStoreImpl) RetrieveNotificationTemplate(ctx context.Context, templateHash string) (*dbgen.NotificationTemplate, error) {
	reader := &StoreOneReader[string, dbgen.NotificationTemplate]{
		CacheKey:    templateCacheKey(templateHash),
		Cache:       impl.cache,
		DropInvalid: true,
	}

	if impl.querier != nil {
		reader.QueryKeyFunc = QueryKeyString
		reader.QueryFunc = impl.querier.GetNotificationTemplateByHash
	}

	return reader.Read(ctx)
}

func (impl *BusinessStoreImpl) CreateUserNotification(ctx context.Context, n *common.ScheduledNotification) (*dbgen.UserNotification, error) {
	if (n == nil) || (len(n.TemplateHash) == 0) || (len(n.ReferenceID) == 0) {
		return nil, ErrInvalidInput
	}

	if (n.PersistUntil != nil) && n.PersistUntil.IsZero() {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	payload, err := json.Marshal(n.Data)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to serialize payload for notification", common.ErrAttr(err))
		return nil, err
	}

	// NOTE: we don't add template to DB (again) because it should have been done with RegisterEmailTemplatesJob on startup
	params := &dbgen.CreateUserNotificationParams{
		UserID:      Int(n.UserID),
		ReferenceID: n.ReferenceID,
		TemplateID:  Text(n.TemplateHash),
		Subject:     n.Subject,
		Payload:     payload,
		ScheduledAt: Timestampz(n.DateTime),
	}

	if n.PersistUntil != nil {
		params.PersistUntil = Timestampz(*n.PersistUntil)
	}

	if (n.EmailFrom != nil) && (len(*n.EmailFrom) > 0) {
		params.EmailFrom = Text(*n.EmailFrom)
	}
	if n.ReplyToEmail != nil {
		params.ReplyToEmail = Text(*n.ReplyToEmail)
	}
	if (n.EmailTo != nil) && (len(*n.EmailTo) > 0) {
		params.EmailTo = Text(*n.EmailTo)
	}

	switch n.Condition {
	case common.EmptyNotificationCondition:
		params.RequiresSubscription = pgtype.Bool{Valid: false}
	case common.NotificationWithSubscription:
		params.RequiresSubscription = Bool(true)
	case common.NotificationWithoutSubscription:
		params.RequiresSubscription = Bool(false)
	}

	rlog := slog.With("userID", params.UserID.Int32, "refID", params.ReferenceID)

	notif, err := impl.querier.CreateUserNotification(ctx, params)
	if err != nil {
		// ON CONFLICT DO NOTHING returns no rows when a duplicate exists
		if errors.Is(err, pgx.ErrNoRows) {
			rlog.WarnContext(ctx, "User notification already exists")
			return nil, ErrAlreadyExists
		}
		rlog.WarnContext(ctx, "Failed to create user notification", common.ErrAttr(err))
		return nil, err
	}

	rlog.InfoContext(ctx, "Created user notification", "notifID", notif.ID)

	return notif, nil
}

func (impl *BusinessStoreImpl) RetrievePendingUserNotifications(ctx context.Context, since time.Time, maxCount, maxAttempts int) ([]*dbgen.GetPendingUserNotificationsRow, error) {
	if (maxCount <= 0) || since.IsZero() {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	result, err := impl.querier.GetPendingUserNotifications(ctx, &dbgen.GetPendingUserNotificationsParams{
		ScheduledAt:        Timestampz(since),
		Limit:              int32(maxCount),
		ProcessingAttempts: int32(maxAttempts),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			slog.DebugContext(ctx, "No pending notifications found", "since", since)
			return []*dbgen.GetPendingUserNotificationsRow{}, nil
		}

		slog.ErrorContext(ctx, "Failed to retrieve pending user notifications", common.ErrAttr(err))

		return nil, err
	}

	slog.DebugContext(ctx, "Retrieved pending user notifications", "count", len(result), "since", since)

	return result, nil
}

func (impl *BusinessStoreImpl) MarkUserNotificationsAttempted(ctx context.Context, ids []int32) error {
	if len(ids) == 0 {
		return nil
	}

	if impl.querier == nil {
		return ErrMaintenance
	}

	if affected, err := impl.querier.UpdateAttemptedUserNotifications(ctx, ids); err != nil {
		slog.ErrorContext(ctx, "Failed to update attempted user notifications", "count", len(ids), common.ErrAttr(err))
		return err
	} else {
		slog.InfoContext(ctx, "Updated attempted user notifications", "count", len(ids), "affected", affected)
	}

	return nil
}

func (impl *BusinessStoreImpl) MarkUserNotificationsProcessed(ctx context.Context, ids []int32, t time.Time) error {
	if (len(ids) == 0) || t.IsZero() {
		return nil
	}

	if impl.querier == nil {
		return ErrMaintenance
	}

	if affected, err := impl.querier.UpdateProcessedUserNotifications(ctx, &dbgen.UpdateProcessedUserNotificationsParams{
		ProcessedAt: Timestampz(t),
		Column2:     ids,
	}); err != nil {
		slog.ErrorContext(ctx, "Failed to update processed user notifications", "count", len(ids), common.ErrAttr(err))
		return err
	} else {
		slog.InfoContext(ctx, "Updated processed user notifications", "count", len(ids), "affected", affected, "processed_at", t)
	}

	return nil
}

func (impl *BusinessStoreImpl) DeleteUnusedNotificationTemplates(ctx context.Context, processedBefore, updatedBefore time.Time) error {
	if impl.querier == nil {
		return ErrMaintenance
	}

	if affected, err := impl.querier.DeleteUnusedNotificationTemplates(ctx, &dbgen.DeleteUnusedNotificationTemplatesParams{
		ProcessedAt: Timestampz(processedBefore),
		UpdatedAt:   Timestampz(updatedBefore),
	}); err != nil {
		slog.ErrorContext(ctx, "Failed to delete unused notification templates", common.ErrAttr(err))
		return err
	} else {
		slog.InfoContext(ctx, "Deleted unused notification templates", "delivered_before", processedBefore, "updated_before", updatedBefore, "affected", affected)
	}

	return nil
}

func (impl *BusinessStoreImpl) DeleteSentUserNotifications(ctx context.Context, before time.Time) error {
	if before.IsZero() {
		return ErrInvalidInput
	}

	if impl.querier == nil {
		return ErrMaintenance
	}

	if affected, err := impl.querier.DeleteProcessedUserNotifications(ctx, Timestampz(before)); err != nil {
		slog.ErrorContext(ctx, "Failed to delete sent user notifications", common.ErrAttr(err))
		return err
	} else {
		slog.InfoContext(ctx, "Deleted sent user notifications", "before", before, "affected", affected)
	}

	return nil
}

func (impl *BusinessStoreImpl) DeleteUnsentUserNotifications(ctx context.Context, before time.Time) error {
	if before.IsZero() {
		return ErrInvalidInput
	}

	if impl.querier == nil {
		return ErrMaintenance
	}

	if affected, err := impl.querier.DeleteUnprocessedUserNotifications(ctx, Timestampz(before)); err != nil {
		slog.ErrorContext(ctx, "Failed to delete UNsent user notifications", common.ErrAttr(err))
		return err
	} else {
		slog.InfoContext(ctx, "Deleted UNsent user notifications", "before", before, "affected", affected)
	}

	return nil
}

func (impl *BusinessStoreImpl) DeletePendingUserNotification(ctx context.Context, user *dbgen.User, referenceID string) error {
	if impl.querier == nil {
		return ErrMaintenance
	}

	if affected, err := impl.querier.DeletePendingUserNotification(ctx, &dbgen.DeletePendingUserNotificationParams{
		UserID:      Int(user.ID),
		ReferenceID: referenceID,
	}); err != nil {
		slog.ErrorContext(ctx, "Failed to delete pending user notification", "userID", user.ID, "refID", referenceID, common.ErrAttr(err))
		return err
	} else {
		slog.InfoContext(ctx, "Deleted pending user notification", "userID", user.ID, "refID", referenceID, "affected", affected)
	}

	return nil
}

func (impl *BusinessStoreImpl) ExpireInternalTrials(ctx context.Context, from, to time.Time, activeStatus, expiredStatus string) error {
	if impl.querier == nil {
		return ErrMaintenance
	}

	if affected, err := impl.querier.UpdateInternalSubscriptions(ctx, &dbgen.UpdateInternalSubscriptionsParams{
		TrialEndsAt:   Timestampz(from),
		TrialEndsAt_2: Timestampz(to),
		Status:        expiredStatus,
		Status_2:      activeStatus,
	}); err != nil {
		slog.ErrorContext(ctx, "Failed to expire internal trials", "from", from, "to", to, common.ErrAttr(err))
		return err
	} else {
		slog.InfoContext(ctx, "Expired internal trials", "from", from, "to", to, "affected", affected)
	}

	return nil
}

func (impl *BusinessStoreImpl) MoveProperty(ctx context.Context, user *dbgen.User, property *dbgen.Property, org *dbgen.GetUserOrganizationsRow) (*dbgen.Property, *common.AuditLogEvent, error) {
	if impl.querier == nil {
		return nil, nil, ErrMaintenance
	}

	if property.OrgID.Int32 == org.Organization.ID {
		slog.WarnContext(ctx, "Property is already in the destination org", "propID", property.ID, "orgID", property.OrgID.Int32)
		return nil, nil, ErrInvalidInput
	}

	if impl.checkAttachedFormLazy(ctx, property.OrgID.Int32, property.ID, property.Name) {
		slog.WarnContext(ctx, "Cannot move property attached to form", "propID", property.ID)
		return nil, nil, ErrPropertyAttachedToForm
	}

	oldOrgID := property.OrgID.Int32

	updatedProperty, err := impl.querier.MoveProperty(ctx, &dbgen.MovePropertyParams{
		ID:         property.ID,
		OrgID:      Int(org.Organization.ID),
		OrgOwnerID: org.Organization.UserID,
		UserID:     Int(user.ID),
	})
	if err != nil {
		if _, formErr := impl.querier.GetFormByPropertyID(ctx, property.ID); formErr == nil {
			slog.WarnContext(ctx, "Cannot move property attached to form", "propID", property.ID)
			return nil, nil, ErrPropertyAttachedToForm
		}
		slog.ErrorContext(ctx, "Failed to move property to another org", "propID", property.ID, "oldOrgID", property.OrgID.Int32, "newOrgID", org.Organization.ID, common.ErrAttr(err))
		return nil, nil, err
	}

	slog.InfoContext(ctx, "Moved property to another org", "propID", property.ID, "oldOrgID", property.OrgID.Int32, "newOrgID", org.Organization.ID)

	// Invalidate cache for both old and new organizations
	impl.invalidateOrgPropertiesCache(ctx, oldOrgID, &property.ID)
	impl.invalidateOrgPropertiesCache(ctx, updatedProperty.OrgID.Int32, &property.ID)
	_ = impl.cache.Delete(ctx, orgPropertiesCountCacheKey(oldOrgID))
	_ = impl.cache.Delete(ctx, orgPropertiesCountCacheKey(updatedProperty.OrgID.Int32))
	_ = impl.cache.Delete(ctx, userPropertiesCountCacheKey(property.OrgOwnerID.Int32))
	_ = impl.cache.Delete(ctx, userPropertiesCountCacheKey(updatedProperty.OrgOwnerID.Int32))

	impl.invalidateOrganizationStatsCache(ctx, property.OrgOwnerID.Int32)
	impl.invalidateOrganizationStatsCache(ctx, updatedProperty.OrgOwnerID.Int32)

	// and cache property
	impl.cacheProperty(ctx, updatedProperty)

	_ = impl.cache.Delete(ctx, EdgeSettingsBySitekeyCacheKey(UUIDToSiteKey(updatedProperty.ExternalID)))
	auditEvent := newMovePropertyAuditLogEvent(user, updatedProperty, oldOrgID, updatedProperty.OrgID.Int32)

	return updatedProperty, auditEvent, nil
}

func (impl *BusinessStoreImpl) TransferOrganization(ctx context.Context, user *dbgen.User, org *dbgen.Organization, newOwner *dbgen.User) ([]*common.AuditLogEvent, error) {
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	if org.UserID.Int32 != user.ID {
		slog.WarnContext(ctx, "Organization is not owned by user", "orgID", org.ID, "userID", user.ID)
		return nil, ErrInvalidInput
	}

	if org.UserID.Int32 == newOwner.ID {
		slog.WarnContext(ctx, "Organization is already owned by this user", "orgID", org.ID, "userID", newOwner.ID)
		return nil, ErrInvalidInput
	}

	members, err := FetchCachedArray[dbgen.GetOrganizationUsersRow](ctx, impl.cache, orgUsersCacheKey(org.ID))
	if err != nil {
		slog.WarnContext(ctx, "Failed to retrieve cached organization members before transfer", "orgID", org.ID, common.ErrAttr(err))
		members = []*dbgen.GetOrganizationUsersRow{}
	}

	// Transfer organization ownership
	if affected, err := impl.querier.TransferOrganization(ctx, &dbgen.TransferOrganizationParams{
		ID:       org.ID,
		UserID:   Int(newOwner.ID),
		UserID_2: Int(user.ID),
	}); err != nil {
		slog.ErrorContext(ctx, "Failed to transfer organization ownership", "orgID", org.ID, "oldUserID", user.ID, "newUserID", newOwner.ID, common.ErrAttr(err))
		return nil, err
	} else {
		slog.InfoContext(ctx, "Transferred organization ownership", "orgID", org.ID, "affected", affected)
	}

	// Transfer all property ownerships in this organization
	if affected, err := impl.querier.TransferOrgProperties(ctx, &dbgen.TransferOrgPropertiesParams{
		OrgID:        Int(org.ID),
		OrgOwnerID:   Int(newOwner.ID),
		OrgOwnerID_2: Int(user.ID),
	}); err != nil {
		slog.ErrorContext(ctx, "Failed to transfer property ownerships", "orgID", org.ID, "newUserID", newOwner.ID, common.ErrAttr(err))
		return nil, err
	} else {
		slog.InfoContext(ctx, "Transferred property ownerships", "orgID", org.ID, "affected", affected)
	}

	// Transfer all form ownerships in this organization
	if affected, err := impl.querier.TransferOrgForms(ctx, &dbgen.TransferOrgFormsParams{
		OrgID:        Int(org.ID),
		OrgOwnerID:   Int(newOwner.ID),
		OrgOwnerID_2: Int(user.ID),
	}); err != nil {
		slog.ErrorContext(ctx, "Failed to transfer form ownerships", "orgID", org.ID, "newUserID", newOwner.ID, common.ErrAttr(err))
		return nil, err
	} else {
		slog.InfoContext(ctx, "Transferred form ownerships", "orgID", org.ID, "affected", affected)
	}

	// Swap organization membership: remove new owner's membership (they are owner now),
	// add old owner as a confirmed member
	if affected, err := impl.querier.SwapOrgOwnership(ctx, &dbgen.SwapOrgOwnershipParams{
		OrgID:    org.ID,
		UserID:   Int(newOwner.ID),
		UserID_2: Int(user.ID),
	}); err != nil {
		slog.ErrorContext(ctx, "Failed to swap organization membership", "orgID", org.ID, "oldUserID", user.ID, "newUserID", newOwner.ID, common.ErrAttr(err))
		return nil, err
	} else {
		slog.InfoContext(ctx, "Swapped organization membership", "orgID", org.ID, "affected", affected)
	}

	// Invalidate caches for both old and new users
	for _, member := range members {
		_ = impl.cache.Delete(ctx, UserOrgsCacheKey(member.User.ID))
	}
	_ = impl.cache.Delete(ctx, UserOrgsCacheKey(user.ID))
	_ = impl.cache.Delete(ctx, UserOrgsCacheKey(newOwner.ID))
	_ = impl.cache.Delete(ctx, OrgCacheKey(org.ID))
	_ = impl.cache.Delete(ctx, orgUsersCacheKey(org.ID))
	impl.invalidateOrgPropertiesCache(ctx, org.ID, nil /*all properties*/)
	impl.invalidateOrgFormsCache(ctx, org.ID, nil /*all forms*/)
	_ = impl.cache.Delete(ctx, userPropertiesCountCacheKey(user.ID))
	_ = impl.cache.Delete(ctx, userPropertiesCountCacheKey(newOwner.ID))
	_ = impl.cache.Delete(ctx, userFormsCountCacheKey(user.ID))
	_ = impl.cache.Delete(ctx, userFormsCountCacheKey(newOwner.ID))
	impl.invalidateOrganizationStatsCache(ctx, user.ID)
	impl.invalidateOrganizationStatsCache(ctx, newOwner.ID)

	auditEvents := []*common.AuditLogEvent{
		newTransferOrgAuditLogEvent(user, org, newOwner),
		newOrgOwnershipSwapAuditLogEvent(org.ID, org.Name, user, user, newOwner),
	}

	return auditEvents, nil
}

func (impl *BusinessStoreImpl) DeleteOldAuditLogs(ctx context.Context, before time.Time) error {
	if before.IsZero() {
		return ErrInvalidInput
	}

	if impl.querier == nil {
		return ErrMaintenance
	}

	if affected, err := impl.querier.DeleteOldAuditLogs(ctx, Timestampz(before)); err != nil {
		slog.ErrorContext(ctx, "Failed to deleted old audit logs", common.ErrAttr(err))
		return err
	} else {
		slog.InfoContext(ctx, "Deleted old audit logs", "before", before, "affected", affected)
	}

	return nil
}

func (impl *BusinessStoreImpl) GetCachedAuditLogs(ctx context.Context, user *dbgen.User, limit int, after time.Time, cachedAfter time.Time) ([]*dbgen.GetUserAuditLogsRow, error) {
	if (limit <= 0) || after.IsZero() || cachedAfter.IsZero() {
		return nil, ErrInvalidInput
	}

	if after.Before(cachedAfter) {
		slog.ErrorContext(ctx, "Audit logs cutoff date should be always after cache key", "after", after, "cachedAfter", cachedAfter)
		return nil, ErrInvalidInput
	}

	cacheKey := userAuditLogsCacheKey(user.ID, cachedAfter.Format(time.DateOnly))
	if logs, err := FetchCachedArray[dbgen.GetUserAuditLogsRow](ctx, impl.cache, cacheKey); err == nil {
		if after.Equal(cachedAfter) {
			if limit > 0 && len(logs) > limit {
				logs = logs[:limit]
			}
			return logs, nil
		}

		result := make([]*dbgen.GetUserAuditLogsRow, 0, len(logs))
		for _, log := range logs {
			if log.AuditLog.CreatedAt.Valid && !log.AuditLog.CreatedAt.Time.Before(after) {
				result = append(result, log)

				if len(result) >= limit {
					break
				}
			}
		}
		return result, nil
	} else {
		return nil, err
	}
}

func (impl *BusinessStoreImpl) RetrieveUserAuditLogs(ctx context.Context, user *dbgen.User, limit int, after time.Time, skipCache bool) ([]*dbgen.GetUserAuditLogsRow, error) {
	if (limit <= 0) || after.IsZero() {
		return nil, ErrInvalidInput
	}

	reader := &StoreArrayReader[*dbgen.GetUserAuditLogsParams, dbgen.GetUserAuditLogsRow]{
		CacheKey:    userAuditLogsCacheKey(user.ID, after.Format(time.DateOnly)),
		Cache:       impl.cache,
		TTL:         5 * time.Minute,
		DropInvalid: true,
	}

	if impl.querier != nil {
		reader.QueryKeyFunc = func(ck CacheKey) (*dbgen.GetUserAuditLogsParams, error) {
			return &dbgen.GetUserAuditLogsParams{
				UserID:    Int(user.ID),
				Offset:    0,
				Limit:     int32(limit),
				CreatedAt: Timestampz(after),
			}, nil
		}
		reader.QueryFunc = impl.querier.GetUserAuditLogs
	}

	if skipCache {
		return reader.Query(ctx)
	} else {
		return reader.Read(ctx)
	}
}

func (impl *BusinessStoreImpl) RetrievePropertyAuditLogs(ctx context.Context, property *dbgen.Property, limit int) ([]*dbgen.GetPropertyAuditLogsRow, error) {
	if limit <= 0 {
		return nil, ErrInvalidInput
	}

	reader := &StoreArrayReader[*dbgen.GetPropertyAuditLogsParams, dbgen.GetPropertyAuditLogsRow]{
		CacheKey:    propertyAuditLogsCacheKey(property.ID),
		Cache:       impl.cache,
		TTL:         5 * time.Minute,
		DropInvalid: true,
	}

	if impl.querier != nil {
		reader.QueryKeyFunc = func(ck CacheKey) (*dbgen.GetPropertyAuditLogsParams, error) {
			return &dbgen.GetPropertyAuditLogsParams{
				EntityID:  Int8(int64(property.ID)),
				CreatedAt: property.CreatedAt,
				Offset:    0,
				Limit:     int32(limit),
			}, nil
		}
		reader.QueryFunc = impl.querier.GetPropertyAuditLogs
	}

	logs, err := reader.Read(ctx)
	if err != nil {
		return nil, err
	}

	// extra slice is due to possible caching in portal where for /auditlogs we can fetch and cache multiple entries
	// but later for /property/auditlogs we will show only up to {limit}
	return logs[0:min(len(logs), limit)], nil
}

func (impl *BusinessStoreImpl) RetrieveFormAuditLogs(ctx context.Context, form *dbgen.Form, limit int) ([]*dbgen.GetFormAuditLogsRow, error) {
	if limit <= 0 {
		return nil, ErrInvalidInput
	}

	reader := &StoreArrayReader[*dbgen.GetFormAuditLogsParams, dbgen.GetFormAuditLogsRow]{
		CacheKey:    formAuditLogsCacheKey(form.ID),
		Cache:       impl.cache,
		TTL:         5 * time.Minute,
		DropInvalid: true,
	}

	if impl.querier != nil {
		reader.QueryKeyFunc = func(ck CacheKey) (*dbgen.GetFormAuditLogsParams, error) {
			return &dbgen.GetFormAuditLogsParams{
				EntityID:  Int8(int64(form.ID)),
				CreatedAt: form.CreatedAt,
				Offset:    0,
				Limit:     int32(limit),
			}, nil
		}
		reader.QueryFunc = impl.querier.GetFormAuditLogs
	}

	logs, err := reader.Read(ctx)
	if err != nil {
		return nil, err
	}

	// extra slice is due to possible caching in portal where for /auditlogs we can fetch and cache multiple entries
	// but later for /property/auditlogs we will show only up to {limit}
	return logs[0:min(len(logs), limit)], nil
}

func (impl *BusinessStoreImpl) RetrieveOrganizationAuditLogs(ctx context.Context, org *dbgen.Organization, limit int) ([]*dbgen.GetOrgAuditLogsRow, error) {
	if limit <= 0 {
		return nil, ErrInvalidInput
	}

	reader := &StoreArrayReader[*dbgen.GetOrgAuditLogsParams, dbgen.GetOrgAuditLogsRow]{
		CacheKey:    orgAuditLogsCacheKey(org.ID),
		Cache:       impl.cache,
		TTL:         5 * time.Minute,
		DropInvalid: true,
	}

	if impl.querier != nil {
		reader.QueryKeyFunc = func(ck CacheKey) (*dbgen.GetOrgAuditLogsParams, error) {
			return &dbgen.GetOrgAuditLogsParams{
				EntityID:  Int8(int64(org.ID)),
				CreatedAt: org.CreatedAt,
				Offset:    0,
				Limit:     int32(limit),
			}, nil
		}
		reader.QueryFunc = impl.querier.GetOrgAuditLogs
	}

	logs, err := reader.Read(ctx)
	if err != nil {
		return nil, err
	}

	// extra slice is due to possible caching in portal where for /auditlogs we can fetch and cache multiple entries
	// but later for /org/auditlogs we will show only up to {limit}
	return logs[0:min(len(logs), limit)], nil
}

func (impl *BusinessStoreImpl) ValidateOrgName(ctx context.Context, name string, user *dbgen.User) common.StatusCode {
	const maxOrgNameLength = 255

	if (len(name) == 0) || (len(name) > maxOrgNameLength) {
		slog.WarnContext(ctx, "Name length is invalid", "length", len(name))

		if len(name) == 0 {
			return common.StatusOrgNameEmptyError
		} else {
			return common.StatusOrgNameTooLongError
		}
	}

	if pos, r := containsInvalidNameChars(name, "'-_&.:()[]"); pos >= 0 {
		slog.WarnContext(ctx, "Name contains invalid characters", "position", pos, "rune", r)
		return common.StatusOrgNameInvalidSymbolsError
	}

	if _, err := impl.FindOrg(ctx, name, user); err != ErrRecordNotFound {
		slog.WarnContext(ctx, "Org already exists", "name", name, common.ErrAttr(err))
		return common.StatusOrgNameDuplicateError
	}

	return common.StatusOK
}

func (impl *BusinessStoreImpl) ValidatePropertyName(ctx context.Context, name string, org *dbgen.Organization) common.StatusCode {
	if (len(name) == 0) || (len(name) > maxPropertyNameLength) {
		slog.WarnContext(ctx, "Name length is invalid", "length", len(name))

		if len(name) == 0 {
			return common.StatusPropertyNameEmptyError
		} else {
			return common.StatusPropertyNameTooLongError
		}
	}

	if pos, r := containsInvalidNameChars(name, "'-_.:()[]"); pos >= 0 {
		slog.WarnContext(ctx, "Name contains invalid characters", "position", pos, "rune", r)
		return common.StatusPropertyNameInvalidSymbolsError
	}

	if org != nil {
		if _, err := impl.FindOrgProperty(ctx, name, org); err != ErrRecordNotFound {
			slog.WarnContext(ctx, "Property already exists", "name", name, common.ErrAttr(err))
			return common.StatusPropertyNameDuplicateError
		}
	}

	return common.StatusOK
}

// ConfigureServiceDomains is called at startup with the hosts of the API, portal and CDN.
func (s *BusinessStore) ConfigureServiceDomains(ctx context.Context, hosts ...string) {
	var roots []string
	for _, host := range hosts {
		if host == "" || common.IsIPAddress(host) {
			continue
		}
		domain, _ := CanonicalPropertyDomain(ctx, host)
		if root, err := publicsuffix.EffectiveTLDPlusOne(domain); err == nil {
			domain = root
		}
		if domain != "" && !slices.Contains(roots, domain) {
			roots = append(roots, domain)
		}
	}
	s.defaultImpl.serviceDomains = roots
}

func (impl *BusinessStoreImpl) isServiceDomain(domain string) bool {
	for _, root := range impl.serviceDomains {
		if common.IsSubDomainOrDomain(domain, root) {
			return true
		}
	}
	return false
}

func (impl *BusinessStoreImpl) ValidatePropertyDomain(ctx context.Context, domain string, userID, orgID int32, isTrialing bool) common.StatusCode {
	if domain == "" {
		return common.StatusOK
	}
	if utf8.RuneCountInString(strings.TrimSuffix(domain, ".")) > maxPropertyDomainLength {
		return common.StatusPropertyDomainNameInvalidError
	}
	hostname, ok := CanonicalPropertyDomain(ctx, domain)
	if !ok {
		return common.StatusPropertyDomainNameInvalidError
	}
	reserved := impl.isServiceDomain(hostname)
	if !reserved && !isTrialing {
		return common.StatusOK
	}
	if impl.querier == nil {
		return common.StatusFailure
	}
	allowed, err := impl.querier.CheckPropertyDomainAllowed(ctx, &dbgen.CheckPropertyDomainAllowedParams{
		Hostname:       hostname,
		ParentDomains:  propertyParentDomains(hostname),
		CreatorID:      userID,
		OrgID:          orgID,
		ReservedDomain: reserved,
		PortalLoginID:  UUIDFromSiteKey(PortalLoginSitekey),
	})
	if err != nil {
		slog.ErrorContext(ctx, "Failed to check property domain", "orgID", orgID, common.ErrAttr(err))
		return common.StatusFailure
	}
	if !allowed {
		return common.StatusPropertyDomainTakenError
	}
	return common.StatusOK
}

func (impl *BusinessStoreImpl) ValidateFormName(ctx context.Context, name string, org *dbgen.Organization) common.StatusCode {
	const maxFormNameLength = 255
	if (len(name) == 0) || (len(name) > maxFormNameLength) {
		slog.WarnContext(ctx, "Name length is invalid", "length", len(name))

		if len(name) == 0 {
			return common.StatusFormNameEmptyError
		}

		return common.StatusFormNameTooLongError
	}

	if pos, r := containsInvalidNameChars(name, "'-_.:()[]"); pos >= 0 {
		slog.WarnContext(ctx, "Name contains invalid characters", "position", pos, "rune", r)
		return common.StatusFormNameInvalidSymbolsError
	}

	if org != nil {
		if _, err := impl.FindOrgForm(ctx, name, org); err != ErrRecordNotFound {
			slog.WarnContext(ctx, "Form already exists", "name", name, common.ErrAttr(err))
			return common.StatusFormNameDuplicateError
		}
	}

	return common.StatusOK
}

func (impl *BusinessStoreImpl) CreateNewAsyncTask(ctx context.Context, data interface{}, handler string, user *dbgen.User, scheduledAt time.Time, referenceID string) (*dbgen.AsyncTask, error) {
	if (data == nil) && (user == nil) {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	payload, err := json.Marshal(data)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to serialize payload for async request", common.ErrAttr(err))
		return nil, err
	}

	if scheduledAt.IsZero() {
		scheduledAt = time.Now().UTC()
	}

	params := &dbgen.CreateAsyncTaskParams{
		Input:       payload,
		Handler:     handler,
		ReferenceID: referenceID,
		ScheduledAt: Timestampz(scheduledAt),
	}
	if user != nil {
		params.UserID = Int(user.ID)
	}

	tnow := time.Now().UTC()
	uuid, err := impl.querier.CreateAsyncTask(ctx, params)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to create async request", common.ErrAttr(err))
		return nil, err
	}

	taskIDStr := UUIDToString(uuid)

	slog.DebugContext(ctx, "Created async task", "taskID", taskIDStr)

	// yes, we "fake" the response in order not to make Postgres to send (potentially large) inputs copy back
	task := &dbgen.AsyncTask{
		ID:                 uuid,
		Handler:            handler,
		Input:              payload,
		Output:             nil,
		UserID:             params.UserID,
		ReferenceID:        referenceID,
		ProcessingAttempts: 0,
		CreatedAt:          Timestampz(tnow),
		ScheduledAt:        params.ScheduledAt,
		ProcessedAt:        pgtype.Timestamptz{},
	}

	cacheKey := asyncTaskCacheKey(taskIDStr)
	_ = impl.cache.SetEx(ctx, cacheKey, task, asyncTaskTTL, defaultCacheRefresh)

	return task, nil
}

func (impl *BusinessStoreImpl) RetrieveAsyncTask(ctx context.Context, uuid pgtype.UUID, user *dbgen.User) (*dbgen.AsyncTask, error) {
	reader := &StoreOneReader[pgtype.UUID, dbgen.AsyncTask]{
		CacheKey:    asyncTaskCacheKey(UUIDToString(uuid)),
		Cache:       impl.cache,
		DropInvalid: true,
	}

	if impl.querier != nil {
		reader.QueryFunc = impl.querier.GetAsyncTask
		reader.QueryKeyFunc = queryKeyStringUUID
	}

	task, err := reader.Read(ctx)
	if err != nil {
		return nil, err
	}

	if task.UserID.Valid && (user != nil) && (task.UserID.Int32 != user.ID) {
		return nil, ErrPermissions
	}

	return task, nil
}

func (impl *BusinessStoreImpl) RetrievePendingAsyncTasks(ctx context.Context, count int, before time.Time, maxAttemptsByHandler map[string]int32) ([]*dbgen.GetPendingAsyncTasksRow, error) {
	if count <= 0 {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	handlers := make([]string, 0, len(maxAttemptsByHandler))
	maxAttempts := make([]int32, 0, len(maxAttemptsByHandler))
	for handler, limit := range maxAttemptsByHandler {
		handlers = append(handlers, handler)
		maxAttempts = append(maxAttempts, limit)
	}

	tasks, err := impl.querier.GetPendingAsyncTasks(ctx, &dbgen.GetPendingAsyncTasksParams{
		Handlers:    handlers,
		MaxAttempts: maxAttempts,
		ScheduledAt: Timestampz(before),
		BatchLimit:  int32(count),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return []*dbgen.GetPendingAsyncTasksRow{}, nil
		}

		slog.ErrorContext(ctx, "Failed to retrieve async tasks", "before", before, "count", count, common.ErrAttr(err))

		return nil, err
	}

	slog.DebugContext(ctx, "Fetched pending async tasks", "count", len(tasks))

	return tasks, nil
}

func (impl *BusinessStoreImpl) DeleteOldAsyncTasks(ctx context.Context, before time.Time) error {
	if before.IsZero() {
		return ErrInvalidInput
	}

	if impl.querier == nil {
		return ErrMaintenance
	}

	if affected, err := impl.querier.DeleteOldAsyncTasks(ctx, Timestampz(before)); err != nil {
		slog.ErrorContext(ctx, "Failed to delete old async request", common.ErrAttr(err))
		return err
	} else {
		slog.InfoContext(ctx, "Deleted old async tasks", "before", before, "affected", affected)
	}

	return nil
}

// ClaimAsyncTask atomically claims a pending async task for execution by
// incrementing processing_attempts, conditional on the task still being
// unprocessed and below maxProcessingAttempts. It returns true when this
// caller acquired the claim (rows affected > 0) and false when another
// runner already completed the task or it has exhausted its attempts.
func (impl *BusinessStoreImpl) ClaimAsyncTask(ctx context.Context, uuid pgtype.UUID, maxProcessingAttempts int32) (bool, error) {
	if !uuid.Valid {
		return false, ErrInvalidInput
	}

	if impl.querier == nil {
		return false, ErrMaintenance
	}

	affected, err := impl.querier.ClaimAsyncTask(ctx, &dbgen.ClaimAsyncTaskParams{
		ID:                 uuid,
		ProcessingAttempts: maxProcessingAttempts,
	})
	if err != nil {
		slog.ErrorContext(ctx, "Failed to claim async task", "id", UUIDToString(uuid), common.ErrAttr(err))
		return false, err
	}

	claimed := affected > 0

	// Invalidate the cache so subsequent RetrieveAsyncTask reads observe the
	// incremented processing_attempts / processed_at written by this claim.
	cacheKey := asyncTaskCacheKey(UUIDToString(uuid))
	impl.cache.Delete(ctx, cacheKey)

	return claimed, nil
}

func (impl *BusinessStoreImpl) UpdateAsyncTask(ctx context.Context, uuid pgtype.UUID, output []byte, processedAt time.Time) error {
	if !uuid.Valid {
		return ErrInvalidInput
	}

	if impl.querier == nil {
		return ErrMaintenance
	}

	if affected, err := impl.querier.UpdateAsyncTask(ctx, &dbgen.UpdateAsyncTaskParams{
		ID:          uuid,
		Output:      output,
		ProcessedAt: Timestampz(processedAt), // if processedAt.IsZero(), we set to NULL
	}); err != nil {
		slog.ErrorContext(ctx, "Failed to update async task", "id", UUIDToString(uuid), common.ErrAttr(err))
		return err
	} else {
		slog.DebugContext(ctx, "Updated async task", "id", UUIDToString(uuid), "affected", affected)
	}

	cacheKey := asyncTaskCacheKey(UUIDToString(uuid))
	impl.cache.Delete(ctx, cacheKey)

	return nil
}

func (impl *BusinessStoreImpl) RetrieveOrgOwnerWithSubscription(
	ctx context.Context,
	org *dbgen.Organization,
	activeUser *dbgen.User,
	skipCache bool,
) (owner *dbgen.User, subscr *dbgen.Subscription, err error) {
	isUserOrgOwner := org.UserID.Valid && (org.UserID.Int32 == activeUser.ID)

	if isUserOrgOwner {
		owner = activeUser
		if activeUser.SubscriptionID.Valid {
			subscr, err = impl.RetrieveSubscription(ctx, activeUser.SubscriptionID.Int32, skipCache)
			if err != nil {
				slog.ErrorContext(ctx, "Failed to retrieve active user subscription", "userID", activeUser.ID, common.ErrAttr(err))
				return nil, nil, err
			}
		}
	} else {
		slog.DebugContext(ctx, "Active user is not org owner", "userID", activeUser.ID, "orgUserID", org.UserID.Int32)

		orgUser, err := impl.RetrieveUser(ctx, org.UserID.Int32)
		if err != nil {
			slog.ErrorContext(ctx, "Failed to retrieve org's owner user by ID", "id", org.UserID.Int32, common.ErrAttr(err))
			return nil, nil, err
		}

		owner = orgUser
		subscr = nil

		if orgUser.SubscriptionID.Valid {
			subscr, err = impl.RetrieveSubscription(ctx, orgUser.SubscriptionID.Int32, skipCache)
			if err != nil {
				slog.ErrorContext(ctx, "Failed to retrieve org owner's subscription", "userID", org.UserID.Int32, common.ErrAttr(err))
				return nil, nil, err
			}
		}
	}

	return
}

func (impl *BusinessStoreImpl) RetrieveOrgPropertiesCount(ctx context.Context, orgID int32) (int64, error) {
	if impl.querier == nil {
		return 0, ErrMaintenance
	}

	cacheKey := orgPropertiesCountCacheKey(orgID)
	if count, err := FetchCachedOne[int64](ctx, impl.cache, cacheKey); err == nil {
		return *count, nil
	}

	count, err := impl.querier.GetOrgPropertiesCount(ctx, Int(orgID))
	if err != nil {
		slog.ErrorContext(ctx, "Failed to retrieve org properties count", "orgID", orgID, common.ErrAttr(err))
		return 0, err
	}

	slog.DebugContext(ctx, "Fetched org properties count", "orgID", orgID, "count", count)

	const propertiesCountTTL = 5 * time.Minute
	c := new(int64)
	*c = count
	_ = impl.cache.SetEx(ctx, cacheKey, c, propertiesCountTTL, defaultCacheRefresh)

	return count, nil
}

func (impl *BusinessStoreImpl) RetrieveOrgFormsCount(ctx context.Context, orgID int32) (int64, error) {
	if impl.querier == nil {
		return 0, ErrMaintenance
	}

	cacheKey := orgFormsCountCacheKey(orgID)
	if count, err := FetchCachedOne[int64](ctx, impl.cache, cacheKey); err == nil {
		return *count, nil
	}

	count, err := impl.querier.GetOrgFormsCount(ctx, Int(orgID))
	if err != nil {
		slog.ErrorContext(ctx, "Failed to retrieve org forms count", "orgID", orgID, common.ErrAttr(err))
		return 0, err
	}

	slog.DebugContext(ctx, "Fetched org forms count", "orgID", orgID, "count", count)

	const formsCountTTL = 5 * time.Minute
	c := new(int64)
	*c = count
	_ = impl.cache.SetEx(ctx, cacheKey, c, formsCountTTL, defaultCacheRefresh)

	return count, nil
}

func (impl *BusinessStoreImpl) CleanupUserCache(ctx context.Context, userID int32) {
	_ = impl.cache.Delete(ctx, UserOrgsCacheKey(userID))
	_ = impl.cache.Delete(ctx, UserAPIKeysCacheKey(userID))
	_ = impl.cache.Delete(ctx, userPropertiesCountCacheKey(userID))

	tnow := time.Now().UTC().Truncate(24 * time.Hour)
	for _, cacheDays := range []int{ /*14,*/ 30, 90, 180, 365} {
		cachedAfter := tnow.AddDate(0 /*years*/, 0 /*months*/, -cacheDays)
		key := cachedAfter.Format(time.DateOnly)
		_ = impl.cache.Delete(ctx, userAuditLogsCacheKey(userID, key))
	}
}

func compareDifficultyRules(a *dbgen.DifficultyRule, b *dbgen.DifficultyRule) int {
	switch {
	case a.Position < b.Position:
		return -1
	case a.Position > b.Position:
		return 1
	default:
		return 0
	}
}

// NOTE: we kind of repeat the job of StoreBulkReader but the reason it's not refactored instead to support arrays
// is that here we group results into a map and it's faster to do directly (StoreBulkReader just returns simple array)
func (impl *BusinessStoreImpl) RetrieveDifficultyRulesByPropertyIDs(ctx context.Context, batch map[int32]uint) (map[int32][]*dbgen.DifficultyRule, error) {
	if len(batch) == 0 {
		return map[int32][]*dbgen.DifficultyRule{}, nil
	}

	result := make(map[int32][]*dbgen.DifficultyRule, len(batch))
	uncachedIDs := make([]int32, 0, len(batch))

	// Check cache for each property ID
	for propertyID := range batch {
		cacheKey := RawPropertyRulesCacheKey(propertyID)
		if cachedRules, err := FetchCachedArray[dbgen.DifficultyRule](ctx, impl.cache, cacheKey); err == nil {
			result[propertyID] = cachedRules
		} else if err == ErrNegativeCacheHit {
			result[propertyID] = []*dbgen.DifficultyRule{}
		} else {
			uncachedIDs = append(uncachedIDs, propertyID)
		}
	}

	// Fetch uncached rules from database
	if len(uncachedIDs) > 0 {
		if impl.querier == nil {
			return result, ErrMaintenance
		}

		rules, err := impl.querier.GetDifficultyRulesByPropertyIDs(ctx, uncachedIDs)
		if err != nil {
			if !errors.Is(err, pgx.ErrNoRows) {
				slog.ErrorContext(ctx, "Failed to query property rules", "propertyIDs", uncachedIDs, common.ErrAttr(err))
				return result, err
			}
		}

		// Group rules by property ID
		rulesByProperty := make(map[int32][]*dbgen.DifficultyRule)
		for _, rule := range rules {
			propertyID := rule.PropertyID.Int32
			rulesByProperty[propertyID] = append(rulesByProperty[propertyID], rule)
		}

		// Cache and add to result
		for propertyID, propertyRules := range rulesByProperty {
			// Sort by position
			slices.SortFunc(propertyRules, compareDifficultyRules)
			cacheKey := RawPropertyRulesCacheKey(propertyID)
			_ = impl.cache.SetEx(ctx, cacheKey, propertyRules, propertyTTL, defaultCacheRefresh)
			result[propertyID] = propertyRules
		}

		// Cache empty arrays for properties with no rules
		for _, propertyID := range uncachedIDs {
			if _, found := rulesByProperty[propertyID]; !found {
				cacheKey := RawPropertyRulesCacheKey(propertyID)
				_ = impl.cache.SetMissing(ctx, cacheKey)
				result[propertyID] = []*dbgen.DifficultyRule{}
			}
		}
	}

	return result, nil
}

// NOTE: see note for RetrieveDifficultyRulesByPropertyIDs
func (impl *BusinessStoreImpl) RetrieveDifficultyRulesByOrgIDs(ctx context.Context, batch map[int32]uint) (map[int32][]*dbgen.DifficultyRule, error) {
	if len(batch) == 0 {
		return map[int32][]*dbgen.DifficultyRule{}, nil
	}

	result := make(map[int32][]*dbgen.DifficultyRule, len(batch))
	uncachedIDs := make([]int32, 0, len(batch))

	// Check cache for each org ID
	for orgID := range batch {
		cacheKey := RawOrgRulesCacheKey(orgID)
		if cachedRules, err := FetchCachedArray[dbgen.DifficultyRule](ctx, impl.cache, cacheKey); err == nil {
			result[orgID] = cachedRules
		} else if err == ErrNegativeCacheHit {
			result[orgID] = []*dbgen.DifficultyRule{}
		} else {
			uncachedIDs = append(uncachedIDs, orgID)
		}
	}

	// Fetch uncached rules from database
	if len(uncachedIDs) > 0 {
		if impl.querier == nil {
			return result, ErrMaintenance
		}

		rules, err := impl.querier.GetDifficultyRulesByOrgIDs(ctx, uncachedIDs)
		if err != nil {
			if !errors.Is(err, pgx.ErrNoRows) {
				slog.ErrorContext(ctx, "Failed to query org rules", "orgIDs", uncachedIDs, common.ErrAttr(err))
				return result, err
			}
		}

		// Group rules by org ID
		rulesByOrg := make(map[int32][]*dbgen.DifficultyRule)
		for _, rule := range rules {
			orgID := rule.OrgID.Int32
			rulesByOrg[orgID] = append(rulesByOrg[orgID], rule)
		}

		// Cache and add to result
		for orgID, orgRules := range rulesByOrg {
			// Sort by position
			slices.SortFunc(orgRules, compareDifficultyRules)
			cacheKey := RawOrgRulesCacheKey(orgID)
			_ = impl.cache.SetEx(ctx, cacheKey, orgRules, propertyTTL, defaultCacheRefresh)
			result[orgID] = orgRules
		}

		// Cache empty arrays for orgs with no rules
		for _, orgID := range uncachedIDs {
			if _, found := rulesByOrg[orgID]; !found {
				cacheKey := RawOrgRulesCacheKey(orgID)
				_ = impl.cache.SetMissing(ctx, cacheKey)
				result[orgID] = []*dbgen.DifficultyRule{}
			}
		}
	}

	return result, nil
}

func (impl *BusinessStoreImpl) GetCachedOrgRules(ctx context.Context, orgID int32) ([]*dbgen.DifficultyRule, error) {
	cacheKey := RawOrgRulesCacheKey(orgID)
	cachedRules, err := FetchCachedArray[dbgen.DifficultyRule](ctx, impl.cache, cacheKey)
	if err != nil {
		return nil, err
	}
	return cachedRules, nil
}

func (impl *BusinessStoreImpl) GetCachedPropertyRules(ctx context.Context, propertyID int32) ([]*dbgen.DifficultyRule, error) {
	cacheKey := RawPropertyRulesCacheKey(propertyID)
	cachedRules, err := FetchCachedArray[dbgen.DifficultyRule](ctx, impl.cache, cacheKey)
	if err != nil {
		return nil, err
	}
	return cachedRules, nil
}

func (impl *BusinessStoreImpl) CreateDifficultyRule(ctx context.Context, user *dbgen.User, params *dbgen.CreateDifficultyRuleParams) (*dbgen.DifficultyRule, *common.AuditLogEvent, error) {
	if (params == nil) || (user == nil) {
		return nil, nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, nil, ErrMaintenance
	}

	params.Column15 = RulePositionStep
	rule, err := impl.querier.CreateDifficultyRule(ctx, params)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to create difficulty rule", common.ErrAttr(err))
		return nil, nil, err
	}

	slog.InfoContext(ctx, "Created difficulty rule", "ruleID", rule.ID, "name", rule.Name)

	// Invalidate cache for the property or org
	if rule.PropertyID.Valid {
		propertyID := rule.PropertyID.Int32
		_ = impl.cache.Delete(ctx, RawPropertyRulesCacheKey(propertyID))
		_ = impl.cache.Delete(ctx, CompiledPropertyRulesCacheKey(propertyID))
	}
	if rule.OrgID.Valid {
		orgID := rule.OrgID.Int32
		_ = impl.cache.Delete(ctx, RawOrgRulesCacheKey(orgID))
		_ = impl.cache.Delete(ctx, CompiledOrgRulesCacheKey(orgID))
	}

	// for UI (portal) codepath org will always be cached because we opened it first and we care about cache cleanup
	// only for portal (even if we use this method from API and it's not cached - noone cares)
	if org, err := FetchCachedOne[dbgen.Organization](ctx, impl.cache, OrgCacheKey(rule.OrgID.Int32)); err == nil {
		impl.invalidateOrganizationStatsCache(ctx, org.UserID.Int32)
	}

	_ = impl.cache.Set(ctx, DifficultyRuleCacheKey(rule.ID), rule)

	auditEvent := &common.AuditLogEvent{
		UserID:    user.ID,
		Action:    common.AuditLogActionCreate,
		EntityID:  int64(rule.ID),
		TableName: TableNameDifficultyRules,
		NewValue:  NewAuditLogDifficultyRule(rule),
	}

	return rule, auditEvent, nil
}

func (impl *BusinessStoreImpl) GetCachedCompiledPropertyRules(ctx context.Context, propertyID int32) (*rules.CompiledRules, bool, error) {
	reader := &CachedRefreshReader[int32, rules.CompiledRules]{
		Key:          propertyID,
		Cache:        impl.cache,
		CacheKeyFunc: CompiledPropertyRulesCacheKey,
	}

	return reader.Read(ctx)
}

func (impl *BusinessStoreImpl) CacheCompiledPropertyRules(ctx context.Context, propertyID int32, compiled *rules.CompiledRules) {
	cacheKey := CompiledPropertyRulesCacheKey(propertyID)
	if compiled == nil {
		_ = impl.cache.SetMissing(ctx, cacheKey)
		return
	}
	_ = impl.cache.SetEx(ctx, cacheKey, compiled, propertyTTL, defaultCacheRefresh)
}

func (impl *BusinessStoreImpl) GetCachedCompiledOrgRules(ctx context.Context, orgID int32) (*rules.CompiledRules, bool, error) {
	reader := &CachedRefreshReader[int32, rules.CompiledRules]{
		Key:          orgID,
		Cache:        impl.cache,
		CacheKeyFunc: CompiledOrgRulesCacheKey,
	}

	return reader.Read(ctx)
}

func (impl *BusinessStoreImpl) CacheCompiledOrgRules(ctx context.Context, orgID int32, compiled *rules.CompiledRules) {
	cacheKey := CompiledOrgRulesCacheKey(orgID)
	if compiled == nil {
		_ = impl.cache.SetMissing(ctx, cacheKey)
		return
	}
	_ = impl.cache.SetEx(ctx, cacheKey, compiled, propertyTTL, defaultCacheRefresh)
}

func (impl *BusinessStoreImpl) GetCachedDifficultyRule(ctx context.Context, ruleID int32) (*dbgen.DifficultyRule, error) {
	return FetchCachedOne[dbgen.DifficultyRule](ctx, impl.cache, DifficultyRuleCacheKey(ruleID))
}

func (impl *BusinessStoreImpl) RetrieveDifficultyRule(ctx context.Context, ruleID int32) (*dbgen.DifficultyRule, error) {
	reader := &StoreOneReader[int32, dbgen.DifficultyRule]{
		CacheKey:    DifficultyRuleCacheKey(ruleID),
		Cache:       impl.cache,
		DropInvalid: true,
	}

	if impl.querier != nil {
		reader.QueryKeyFunc = QueryKeyInt
		reader.QueryFunc = impl.querier.GetDifficultyRuleByID
	}

	return reader.Read(ctx)
}

func newDifficultyRuleFromUpdate(result *dbgen.UpdateDifficultyRuleRow) *dbgen.DifficultyRule {
	return &dbgen.DifficultyRule{
		ID:                       result.ID,
		Name:                     result.Name,
		PropertyID:               result.PropertyID,
		OrgID:                    result.OrgID,
		CreatorID:                result.CreatorID,
		Enabled:                  result.Enabled,
		ConditionProperty:        result.ConditionProperty,
		ConditionOperator:        result.ConditionOperator,
		ConditionOperatorNegated: result.ConditionOperatorNegated,
		ConditionValueStr:        result.ConditionValueStr,
		ConditionValueInt:        result.ConditionValueInt,
		ConditionValueSeparator:  result.ConditionValueSeparator,
		Position:                 result.Position,
		ActionProperty:           result.ActionProperty,
		ActionValue:              result.ActionValue,
		CreatedAt:                result.CreatedAt,
		UpdatedAt:                result.UpdatedAt,
		Terminal:                 result.Terminal,
	}
}

func (impl *BusinessStoreImpl) UpdateDifficultyRule(
	ctx context.Context,
	org *dbgen.Organization,
	property *dbgen.Property,
	user *dbgen.User,
	params *dbgen.UpdateDifficultyRuleParams,
) (*dbgen.DifficultyRule, *common.AuditLogEvent, error) {
	if (params == nil) || (user == nil) || (org == nil) {
		return nil, nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, nil, ErrMaintenance
	}

	// Set permission check parameters (used in SQL WHERE clause)
	// Note: Column14 is org owner ID - sqlc generates this name because the parameter
	// is used in a comparison ($13 = $14) rather than a column reference
	params.CreatorID = Int(user.ID)    // $13: user ID for permission check
	params.Column14 = org.UserID.Int32 // $14: org owner ID for permission check
	if property != nil {
		params.PropertyID = Int(property.ID) // $15: property ID for scope validation
	}
	params.OrgID = Int(org.ID) // $16: org ID for scope validation

	result, err := impl.querier.UpdateDifficultyRule(ctx, params)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			rlog := slog.With("ruleID", params.ID, "userID", user.ID, "orgOwnerID", org.UserID.Int32)
			if rule, err := FetchCachedOne[dbgen.DifficultyRule](ctx, impl.cache, DifficultyRuleCacheKey(params.ID)); err == nil {
				if rule.CreatorID.Valid {
					rlog = rlog.With("creatorID", rule.CreatorID.Int32)
				}
			}
			rlog.WarnContext(ctx, "Cannot update difficulty rule in DB")

			return nil, nil, ErrPermissions
		}

		slog.ErrorContext(ctx, "Failed to update difficulty rule in DB", "ruleID", params.ID, "userID", user.ID, common.ErrAttr(err))
		return nil, nil, err
	}

	slog.InfoContext(ctx, "Updated difficulty rule", "ruleID", result.ID, "name", result.Name)

	if result.PropertyID.Valid {
		propertyID := result.PropertyID.Int32
		_ = impl.cache.Delete(ctx, RawPropertyRulesCacheKey(propertyID))
		_ = impl.cache.Delete(ctx, CompiledPropertyRulesCacheKey(propertyID))
	}
	if result.OrgID.Valid {
		orgID := result.OrgID.Int32
		_ = impl.cache.Delete(ctx, RawOrgRulesCacheKey(orgID))
		_ = impl.cache.Delete(ctx, CompiledOrgRulesCacheKey(orgID))
	}

	updatedRule := newDifficultyRuleFromUpdate(result)
	_ = impl.cache.Set(ctx, DifficultyRuleCacheKey(updatedRule.ID), updatedRule)

	auditEvent := newUpdateRuleAuditLogEvent(updatedRule, result, user)

	return updatedRule, auditEvent, nil
}

func (impl *BusinessStoreImpl) DeleteDifficultyRule(ctx context.Context, org *dbgen.Organization, rule *dbgen.DifficultyRule, user *dbgen.User) (*common.AuditLogEvent, error) {
	if org == nil || rule == nil || user == nil {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	params := &dbgen.DeleteDifficultyRuleParams{
		ID:        rule.ID,
		CreatorID: Int(user.ID),
		Column3:   org.UserID.Int32,
		OrgID:     Int(org.ID),
	}

	if affected, err := impl.querier.DeleteDifficultyRule(ctx, params); err != nil {
		slog.ErrorContext(ctx, "Failed to delete difficulty rule in DB", "ruleID", rule.ID, common.ErrAttr(err))
		return nil, err
	} else {
		slog.InfoContext(ctx, "Deleted difficulty rule", "ruleID", rule.ID, "affected", affected)
	}

	// Clear caches
	if rule.PropertyID.Valid {
		propertyID := rule.PropertyID.Int32
		_ = impl.cache.Delete(ctx, RawPropertyRulesCacheKey(propertyID))
		_ = impl.cache.Delete(ctx, CompiledPropertyRulesCacheKey(propertyID))
	}
	if rule.OrgID.Valid {
		orgID := rule.OrgID.Int32
		_ = impl.cache.Delete(ctx, RawOrgRulesCacheKey(orgID))
		_ = impl.cache.Delete(ctx, CompiledOrgRulesCacheKey(orgID))
	}
	_ = impl.cache.SetMissing(ctx, DifficultyRuleCacheKey(rule.ID))
	impl.invalidateOrganizationStatsCache(ctx, org.UserID.Int32)

	auditEvent := newDeleteRuleAuditLogEvent(rule, user)

	return auditEvent, nil
}

const (
	// minPositionDelta is the minimum distance between positions before we need rebalancing.
	// This value is set at 1e-6 to ensure that we can perform millions of fractional moves
	// before exhausting floating-point precision. With float64's ~15 decimal digits of precision,
	// this threshold allows for approximately 1 million sequential moves between two positions
	// before requiring rebalancing.
	minPositionDelta = 0.000001

	// RulePositionStep is the spacing between positions when rebalancing or creating new rules.
	// Using 100.0 provides ample room for fractional indexing between positions while
	// keeping position values human-readable in logs and debugging.
	RulePositionStep = 100.0
)

func (impl *BusinessStoreImpl) MoveDifficultyRule(
	ctx context.Context,
	org *dbgen.Organization,
	rule *dbgen.DifficultyRule,
	newIndex int,
	user *dbgen.User,
) (*dbgen.DifficultyRule, *common.AuditLogEvent, error) {
	if impl.querier == nil {
		return nil, nil, ErrMaintenance
	}

	if (org == nil) || (rule == nil) || (user == nil) || (newIndex < 0) {
		return nil, nil, ErrInvalidInput
	}

	neighbors, err := impl.querier.GetDifficultyRulePositionNeighbors(ctx, &dbgen.GetDifficultyRulePositionNeighborsParams{
		ID:      rule.ID,
		Column2: int32(newIndex),
	})
	if err != nil {
		slog.ErrorContext(ctx, "Failed to get position neighbors", "ruleID", rule.ID, "newIndex", newIndex, common.ErrAttr(err))
		return nil, nil, err
	}

	// Extract position values from pgtype.Float8 (will be invalid/null if no neighbor exists)
	var prevPos, nextPos *float64
	if neighbors.PrevPosition.Valid {
		prevPos = &neighbors.PrevPosition.Float64
	}
	if neighbors.NextPosition.Valid {
		nextPos = &neighbors.NextPosition.Float64
	}

	// Check if position is already correctly ordered (no-op optimization)
	// The rule is correctly positioned if:
	// - For first position: rule.Position < nextPos (or no next)
	// - For last position: prevPos < rule.Position (or no prev)
	// - For middle position: prevPos < rule.Position < nextPos
	currentPos := rule.Position
	isCorrectlyOrdered := false

	if newIndex == 0 {
		if nextPos == nil {
			isCorrectlyOrdered = true
		} else {
			isCorrectlyOrdered = currentPos < *nextPos
		}
	} else if nextPos == nil {
		if prevPos == nil {
			isCorrectlyOrdered = false
		} else {
			isCorrectlyOrdered = *prevPos < currentPos
		}
	} else {
		isCorrectlyOrdered = *prevPos < currentPos && currentPos < *nextPos
	}

	if isCorrectlyOrdered {
		slog.InfoContext(ctx, "Rule already in correct position, skipping update", "ruleID", rule.ID, "position", currentPos, "newIndex", newIndex)
		return rule, nil, nil
	}

	// Calculate new position using fractional indexing
	var newPosition float64
	if newIndex == 0 {
		if nextPos == nil {
			newPosition = 0
		} else {
			newPosition = *nextPos - RulePositionStep
			// Trigger rebalancing if position would become too negative
			if newPosition < -10*RulePositionStep {
				slog.WarnContext(ctx, "Position would become too negative, need rebalancing",
					"ruleID", rule.ID, "nextPos", *nextPos, "newPosition", newPosition)
				return nil, nil, errRulesNeedRebalancing
			}
		}
	} else if nextPos == nil {
		if prevPos == nil {
			newPosition = 0
		} else {
			newPosition = *prevPos + RulePositionStep
		}
	} else {
		newPosition = (*prevPos + *nextPos) / 2.0

		// Check if we have enough precision
		if delta := *nextPos - *prevPos; delta < minPositionDelta {
			slog.WarnContext(ctx, "Insufficient position delta, need rebalancing", "ruleID", rule.ID,
				"prevPos", *prevPos, "nextPos", *nextPos, "delta", delta)
			return nil, nil, errRulesNeedRebalancing
		}
	}

	updatedRule, err := impl.querier.MoveDifficultyRule(ctx, &dbgen.MoveDifficultyRuleParams{
		ID:        rule.ID,
		Position:  newPosition,
		CreatorID: Int(user.ID),
		Column4:   org.UserID.Int32,
		OrgID:     Int(org.ID),
	})
	if err != nil {
		slog.ErrorContext(ctx, "Failed to move difficulty rule", "ruleID", rule.ID, "newPosition", newPosition, common.ErrAttr(err))
		return nil, nil, err
	}

	slog.InfoContext(ctx, "Moved difficulty rule", "ruleID", rule.ID, "oldPosition", rule.Position, "newPosition", newPosition, "newIndex", newIndex)

	// Clear caches
	if updatedRule.PropertyID.Valid {
		propertyID := updatedRule.PropertyID.Int32
		_ = impl.cache.Delete(ctx, RawPropertyRulesCacheKey(propertyID))
		_ = impl.cache.Delete(ctx, CompiledPropertyRulesCacheKey(propertyID))
	}
	if updatedRule.OrgID.Valid {
		orgID := updatedRule.OrgID.Int32
		_ = impl.cache.Delete(ctx, RawOrgRulesCacheKey(orgID))
		_ = impl.cache.Delete(ctx, CompiledOrgRulesCacheKey(orgID))
	}
	_ = impl.cache.Set(ctx, DifficultyRuleCacheKey(updatedRule.ID), updatedRule)

	// Create audit event
	auditEvent := &common.AuditLogEvent{
		UserID:    user.ID,
		Action:    common.AuditLogActionUpdate,
		EntityID:  int64(updatedRule.ID),
		TableName: TableNameDifficultyRules,
		OldValue:  NewAuditLogDifficultyRule(rule),
		NewValue:  NewAuditLogDifficultyRule(updatedRule),
	}

	return updatedRule, auditEvent, nil
}

func (impl *BusinessStoreImpl) RebalanceDifficultyRulesForProperty(ctx context.Context, propertyID int32) error {
	if impl.querier == nil {
		return ErrMaintenance
	}

	ruleIDs, err := impl.querier.RebalanceDifficultyRules(ctx, &dbgen.RebalanceDifficultyRulesParams{
		PropertyID: Int(propertyID),
		OrgID:      pgtype.Int4{Valid: false},
		Column3:    RulePositionStep,
	})
	if err != nil {
		slog.ErrorContext(ctx, "Failed to rebalance difficulty rules for property", "propertyID", propertyID, common.ErrAttr(err))
		return err
	}

	slog.InfoContext(ctx, "Rebalanced difficulty rules for property", "propertyID", propertyID, "count", len(ruleIDs))

	// Evict per-rule cache entries using IDs returned by the rebalance query
	for _, ruleID := range ruleIDs {
		_ = impl.cache.Delete(ctx, DifficultyRuleCacheKey(ruleID))
	}

	// Clear list and compiled caches
	_ = impl.cache.Delete(ctx, RawPropertyRulesCacheKey(propertyID))
	_ = impl.cache.Delete(ctx, CompiledPropertyRulesCacheKey(propertyID))

	return nil
}

func (impl *BusinessStoreImpl) RebalanceDifficultyRulesForOrg(ctx context.Context, orgID int32) error {
	if impl.querier == nil {
		return ErrMaintenance
	}

	ruleIDs, err := impl.querier.RebalanceDifficultyRules(ctx, &dbgen.RebalanceDifficultyRulesParams{
		PropertyID: pgtype.Int4{Valid: false},
		OrgID:      Int(orgID),
		Column3:    RulePositionStep,
	})
	if err != nil {
		slog.ErrorContext(ctx, "Failed to rebalance difficulty rules for org", "orgID", orgID, common.ErrAttr(err))
		return err
	}

	slog.InfoContext(ctx, "Rebalanced difficulty rules for org", "orgID", orgID, "count", len(ruleIDs))

	// Evict per-rule cache entries using IDs returned by the rebalance query
	for _, ruleID := range ruleIDs {
		_ = impl.cache.Delete(ctx, DifficultyRuleCacheKey(ruleID))
	}

	// Clear list and compiled caches
	_ = impl.cache.Delete(ctx, RawOrgRulesCacheKey(orgID))
	_ = impl.cache.Delete(ctx, CompiledOrgRulesCacheKey(orgID))

	return nil
}

func (impl *BusinessStoreImpl) MoveDifficultyRuleWithRebalancing(
	ctx context.Context,
	org *dbgen.Organization,
	rule *dbgen.DifficultyRule,
	newIndex int,
	user *dbgen.User,
) (*dbgen.DifficultyRule, *common.AuditLogEvent, error) {
	// Move the rule
	updatedRule, auditEvent, err := impl.MoveDifficultyRule(ctx, org, rule, newIndex, user)
	if err != nil {
		// Check if we need rebalancing
		if errors.Is(err, errRulesNeedRebalancing) {
			var rebalanceErr error
			if rule.PropertyID.Valid {
				propertyID := rule.PropertyID.Int32
				slog.InfoContext(ctx, "Rules need rebalancing, performing rebalance", "propertyID", propertyID)
				rebalanceErr = impl.RebalanceDifficultyRulesForProperty(ctx, propertyID)
			} else if rule.OrgID.Valid {
				orgID := rule.OrgID.Int32
				slog.InfoContext(ctx, "Rules need rebalancing, performing rebalance", "orgID", orgID)
				rebalanceErr = impl.RebalanceDifficultyRulesForOrg(ctx, orgID)
			} else {
				return nil, nil, errors.New("rule has neither property_id nor org_id")
			}

			if rebalanceErr != nil {
				slog.ErrorContext(ctx, "Failed to rebalance rules", "ruleID", rule.ID, common.ErrAttr(rebalanceErr))
				return nil, nil, rebalanceErr
			}

			// Re-fetch to get the current position assigned by rebalancing
			ruleID := rule.ID
			_ = impl.cache.Delete(ctx, DifficultyRuleCacheKey(ruleID))
			refreshedRule, err := impl.RetrieveDifficultyRule(ctx, ruleID)
			if err != nil {
				slog.ErrorContext(ctx, "Failed to re-fetch rule after rebalancing", "ruleID", ruleID, common.ErrAttr(err))
				return nil, nil, err
			}
			rule = refreshedRule

			// Try moving again after rebalancing
			updatedRule, auditEvent, err = impl.MoveDifficultyRule(ctx, org, rule, newIndex, user)
			if err != nil {
				slog.ErrorContext(ctx, "Failed to move rule after rebalancing", "ruleID", rule.ID, common.ErrAttr(err))
				return nil, nil, err
			}
		} else {
			return nil, nil, err
		}
	}

	return updatedRule, auditEvent, nil
}

func (impl *BusinessStoreImpl) RetrieveUserSettings(ctx context.Context, userID int32) (*dbgen.UserSettings, error) {
	reader := &StoreOneReader[int32, dbgen.UserSettings]{
		CacheKey:    UserSettingsCacheKey(userID),
		Cache:       impl.cache,
		DropInvalid: true,
	}

	if impl.querier != nil {
		reader.QueryKeyFunc = QueryKeyInt
		reader.QueryFunc = impl.querier.GetUserSettings
	}

	return reader.Read(ctx)
}

func (impl *BusinessStoreImpl) UpsertUserSettings(ctx context.Context, params *dbgen.UpsertUserSettingsParams) (*dbgen.UserSettings, *common.AuditLogEvent, error) {
	if impl.querier == nil {
		return nil, nil, ErrMaintenance
	}

	settings, err := impl.querier.UpsertUserSettings(ctx, params)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to upsert user settings", "userID", params.UserID, common.ErrAttr(err))
		return nil, nil, err
	}

	_ = impl.cache.Set(ctx, UserSettingsCacheKey(params.UserID), settings)

	slog.DebugContext(ctx, "Upserted user settings", "userID", params.UserID)

	auditEvent := &common.AuditLogEvent{
		UserID:    params.UserID,
		Action:    common.AuditLogActionUpdate,
		EntityID:  int64(settings.ID),
		TableName: TableNameUserSettings,
		NewValue:  settings,
		Timestamp: time.Now().UTC(),
	}

	return settings, auditEvent, nil
}

func (impl *BusinessStoreImpl) RetrieveUsersWithPendingWeeklyReport(
	ctx context.Context,
	limit, lastSeenUserID int32,
	referencePrefix, referenceSuffix string,
	expiredStatus string,
) ([]*dbgen.GetUsersWithPendingWeeklyReportRow, error) {
	if limit <= 0 || lastSeenUserID < 0 || len(referencePrefix) == 0 || len(referenceSuffix) == 0 {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	users, err := impl.querier.GetUsersWithPendingWeeklyReport(ctx, &dbgen.GetUsersWithPendingWeeklyReportParams{
		Limit:           limit,
		UserID:          lastSeenUserID,
		ReferencePrefix: referencePrefix,
		ReferenceSuffix: referenceSuffix,
		ExpiredStatus:   expiredStatus,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return []*dbgen.GetUsersWithPendingWeeklyReportRow{}, nil
		}
		slog.ErrorContext(
			ctx,
			"Failed to retrieve users with pending weekly report",
			"limit",
			limit,
			"lastSeenUserID",
			lastSeenUserID,
			"prefix",
			referencePrefix,
			"suffix",
			referenceSuffix,
			common.ErrAttr(err),
		)
		return nil, err
	}

	slog.DebugContext(ctx, "Fetched users with pending weekly report", "count", len(users), "limit", limit, "lastSeenUserID", lastSeenUserID, "prefix", referencePrefix, "suffix", referenceSuffix)

	return users, nil
}

func (impl *BusinessStoreImpl) RetrieveUsersWithPendingMonthlyReport(
	ctx context.Context,
	limit, lastSeenUserID int32,
	referencePrefix, referenceSuffix string,
	expiredStatus string,
) ([]*dbgen.GetUsersWithPendingMonthlyReportRow, error) {
	if limit <= 0 || lastSeenUserID < 0 || len(referencePrefix) == 0 || len(referenceSuffix) == 0 {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	users, err := impl.querier.GetUsersWithPendingMonthlyReport(ctx, &dbgen.GetUsersWithPendingMonthlyReportParams{
		Limit:           limit,
		UserID:          lastSeenUserID,
		ReferencePrefix: referencePrefix,
		ReferenceSuffix: referenceSuffix,
		ExpiredStatus:   expiredStatus,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return []*dbgen.GetUsersWithPendingMonthlyReportRow{}, nil
		}
		slog.ErrorContext(
			ctx,
			"Failed to retrieve users with pending monthly report",
			"limit",
			limit,
			"lastSeenUserID",
			lastSeenUserID,
			"prefix",
			referencePrefix,
			"suffix",
			referenceSuffix,
			common.ErrAttr(err),
		)
		return nil, err
	}

	slog.DebugContext(ctx, "Fetched users with pending monthly report", "count", len(users), "limit", limit, "lastSeenUserID", lastSeenUserID, "prefix", referencePrefix, "suffix", referenceSuffix)

	return users, nil
}

func (impl *BusinessStoreImpl) RetrievePropertyAccessViolations(ctx context.Context, ids []int32, user *dbgen.User) (map[int32]struct{}, error) {
	if len(ids) == 0 {
		return nil, nil
	}

	if user == nil {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	params := &dbgen.GetPropertyAccessViolationsParams{
		Column1: ids,
		UserID:  Int(user.ID),
	}

	violations, err := impl.querier.GetPropertyAccessViolations(ctx, params)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to get property access violations", "count", len(ids), "userID", user.ID, common.ErrAttr(err))
		return nil, err
	}

	slog.DebugContext(ctx, "Retrieve property access violations", "count", len(violations))

	violationSet := make(map[int32]struct{}, len(violations))
	for _, v := range violations {
		violationSet[v] = struct{}{}
	}

	return violationSet, nil
}

func (impl *BusinessStoreImpl) GetCachedUser(ctx context.Context, userID int32) (*dbgen.User, error) {
	cacheKey := UserCacheKey(userID)

	if user, err := FetchCachedOne[dbgen.User](ctx, impl.cache, cacheKey); err == nil {
		if user.DeletedAt.Valid {
			return user, ErrSoftDeleted
		}

		if !user.Enabled {
			return user, ErrDisabled
		}

		return user, nil
	} else if err == ErrNegativeCacheHit {
		return nil, ErrNegativeCacheHit
	} else {
		return nil, err
	}
}
