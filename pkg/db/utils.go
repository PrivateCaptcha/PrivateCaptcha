package db

import (
	"context"
	"encoding/hex"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	dbgen "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/generated"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/puzzle"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/maypok86/otter/v2"
	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

const (
	SitekeyLen   = 32
	APIKeyPrefix = "pc_"
	SecretLen    = len(APIKeyPrefix) + SitekeyLen
)

var (
	invalidUUID = pgtype.UUID{Valid: false}
	InvalidInt  = pgtype.Int4{Valid: false}
)

func IsInternalSubscription(source dbgen.SubscriptionSource) bool {
	switch source {
	case dbgen.SubscriptionSourceExternal:
		return false
	default:
		return true
	}
}

func Text(text string) pgtype.Text {
	return pgtype.Text{
		String: text,
		Valid:  true,
	}
}

func Int(i int32) pgtype.Int4 {
	return pgtype.Int4{Int32: i, Valid: true}
}

func Int8(i int64) pgtype.Int8 {
	return pgtype.Int8{Int64: i, Valid: true}
}

func Int2(i int16) pgtype.Int2 {
	return pgtype.Int2{Int16: i, Valid: true}
}

func Bool(b bool) pgtype.Bool {
	return pgtype.Bool{
		Bool:  b,
		Valid: true,
	}
}

func Timestampz(t time.Time) pgtype.Timestamptz {
	if t.IsZero() {
		return pgtype.Timestamptz{Valid: false}
	}

	return pgtype.Timestamptz{
		Time:             t,
		InfinityModifier: pgtype.Finite,
		Valid:            true,
	}
}

func UUIDToSiteKey(uuid pgtype.UUID) string {
	if !uuid.Valid {
		return ""
	}

	return hex.EncodeToString(uuid.Bytes[:])
}

func UUIDFromSiteKey(s string) pgtype.UUID {
	if len(s) != SitekeyLen {
		return invalidUUID
	}

	var result pgtype.UUID

	byteArray, err := hex.DecodeString(s)

	if (err == nil) && (len(byteArray) == len(result.Bytes)) {
		copy(result.Bytes[:], byteArray)
		result.Valid = true
		return result
	}

	return invalidUUID
}

func CanBeValidSitekey(sitekey string) bool {
	if len(sitekey) != SitekeyLen {
		return false
	}

	for _, c := range sitekey {
		//nolint:staticcheck
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}

	return true
}

func UUIDToSecret(uuid pgtype.UUID) string {
	if !uuid.Valid {
		return ""
	}

	return APIKeyPrefix + hex.EncodeToString(uuid.Bytes[:])
}

func UUIDToString(uuid pgtype.UUID) string {
	if !uuid.Valid {
		return ""
	}

	return hex.EncodeToString(uuid.Bytes[:])
}

func UUIDFromSecret(s string) pgtype.UUID {
	if !strings.HasPrefix(s, APIKeyPrefix) {
		return invalidUUID
	}

	s = strings.TrimPrefix(s, APIKeyPrefix)

	if len(s) != SitekeyLen {
		return invalidUUID
	}

	var result pgtype.UUID

	byteArray, err := hex.DecodeString(s)

	if (err == nil) && (len(byteArray) == len(result.Bytes)) {
		copy(result.Bytes[:], byteArray)
		result.Valid = true
		return result
	}

	return invalidUUID
}

func UUIDFromString(s string) pgtype.UUID {
	if len(s) != hex.EncodedLen(len(invalidUUID.Bytes)) {
		return invalidUUID
	}

	for _, c := range s {
		//nolint:staticcheck
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return invalidUUID
		}
	}

	var result pgtype.UUID

	byteArray, err := hex.DecodeString(s)

	if (err == nil) && (len(byteArray) == len(result.Bytes)) {
		copy(result.Bytes[:], byteArray)
		result.Valid = true
		return result
	}

	return invalidUUID
}

func FetchCachedOne[T any](ctx context.Context, cache common.Cache[CacheKey, any], key CacheKey) (*T, error) {
	data, err := cache.Get(ctx, key)
	if err != nil {
		return nil, err
	}

	if t, ok := data.(*T); ok {
		return t, nil
	} else if data != nil {
		var expected *T
		slog.ErrorContext(ctx, "Cache record type does not match", "cacheKey", key, "expected", fmt.Sprintf("%T", expected), "actual", fmt.Sprintf("%T", data))
	}

	return nil, errInvalidCacheType
}

func FetchCachedArray[T any](ctx context.Context, cache common.Cache[CacheKey, any], key CacheKey) ([]*T, error) {
	data, err := cache.Get(ctx, key)
	if err != nil {
		return nil, err
	}

	if t, ok := data.([]*T); ok {
		return t, nil
	} else if data != nil {
		var expected []*T
		slog.ErrorContext(ctx, "Cache record type does not match", "cacheKey", key, "expected", fmt.Sprintf("%T", expected), "actual", fmt.Sprintf("%T", data))
	}

	return nil, errInvalidCacheType
}

func QueryKeyInt(ck CacheKey) (int32, error) {
	return ck.IntValue, nil
}

func QueryKeyString(ck CacheKey) (string, error) {
	return ck.StrValue, nil
}

func queryKeySecretUUID(key CacheKey) (pgtype.UUID, error) {
	result := UUIDFromSecret(key.StrValue)
	if !result.Valid {
		return result, ErrInvalidInput
	}

	return result, nil
}

func queryKeySitekeyUUID(key CacheKey) (pgtype.UUID, error) {
	result := UUIDFromSiteKey(key.StrValue)
	if !result.Valid {
		return result, ErrInvalidInput
	}

	return result, nil
}

func queryKeyStringUUID(key CacheKey) (pgtype.UUID, error) {
	result := UUIDFromString(key.StrValue)
	if !result.Valid {
		return result, ErrInvalidInput
	}

	return result, nil
}

func stringKeySitekeyUUID(key string) (pgtype.UUID, error) {
	result := UUIDFromSiteKey(key)
	if !result.Valid {
		return result, ErrInvalidInput
	}

	return result, nil
}

func stringKeyUUID(key string) (pgtype.UUID, error) {
	result := UUIDFromString(key)
	if !result.Valid {
		return result, ErrInvalidInput
	}

	return result, nil
}

func IdentityKeyFunc[TKey any](key TKey) (TKey, error) {
	return key, nil
}

func propertySitekeyFunc(p *dbgen.Property) string {
	return UUIDToSiteKey(p.ExternalID)
}

func propertyIDFunc(p *dbgen.Property) int32 {
	return p.ID
}

func formExternalIDFunc(f *dbgen.Form) string {
	return UUIDToString(f.ExternalID)
}

func formIDFunc(f *dbgen.Form) int32 {
	return f.ID
}

func QueryKeyPgInt(key CacheKey) (pgtype.Int4, error) {
	return Int(key.IntValue), nil
}

type StoreOneReader[TKey any, T any] struct {
	CacheKey     CacheKey
	QueryFunc    func(context.Context, TKey) (*T, error)
	QueryKeyFunc func(CacheKey) (TKey, error)
	Cache        common.Cache[CacheKey, any]
	TTL          time.Duration
	Refresh      time.Duration
	readFlag     int32
	DropInvalid  bool
}

func (sf *StoreOneReader[TKey, T]) Reload(ctx context.Context, key CacheKey, old any) (any, error) {
	return sf.Load(ctx, key)
}

func (sf *StoreOneReader[TKey, T]) Load(ctx context.Context, key CacheKey) (any, error) {
	if sf.QueryFunc == nil {
		// in case of otter's refreshing, this should cause silent failure and eligibility for new refresh until item is expired
		// old item should be returned meanwhile
		return nil, ErrMaintenance
	}

	queryKey, err := sf.QueryKeyFunc(key)
	if err != nil {
		return nil, err
	}

	t, err := sf.QueryFunc(ctx, queryKey)
	if err != nil {
		if err == pgx.ErrNoRows {
			// this will cause cache to store this missing value and ultimately return ErrNegativeCacheHit
			// we do not return otter.ErrNotFound (as per docs), because in such case item will be purged from cache
			return sf.Cache.Missing(), nil
		}

		if err != otter.ErrNotFound {
			slog.ErrorContext(ctx, "Failed to query value from DB", "cacheKey", key, common.ErrAttr(err))
		}

		return nil, err
	}

	slog.Log(ctx, common.LevelTrace, "Retrieved entity from DB", "cacheKey", key)
	atomic.StoreInt32(&sf.readFlag, 1)

	return t, nil
}

func (sf *StoreOneReader[TKey, T]) Read(ctx context.Context) (*T, error) {
	// GetEx should not return errTransactionCache
	data, err := sf.Cache.GetEx(ctx, sf.CacheKey, sf)
	if err != nil {
		return nil, err
	}

	if t, ok := data.(*T); ok {
		slog.Log(ctx, common.LevelTrace, "Read object through cache", "cacheKey", sf.CacheKey)

		// NOTE: skipped on stale-hit background refresh; Load hasn't set flag yet (Load runs in background on Refresh only)
		if atomic.LoadInt32(&sf.readFlag) == 1 {
			if sf.TTL > 0 {
				_ = sf.Cache.SetTTL(ctx, sf.CacheKey, sf.TTL)
			}

			if sf.Refresh > 0 {
				_ = sf.Cache.SetRefresh(ctx, sf.CacheKey, sf.Refresh)
			}
		}

		return t, nil
	} else if data != nil {
		var expected *T
		slog.ErrorContext(ctx, "Cache record type does not match", "cacheKey", sf.CacheKey, "expected", fmt.Sprintf("%T", expected), "actual", fmt.Sprintf("%T", data))

		if sf.DropInvalid {
			_ = sf.Cache.Delete(ctx, sf.CacheKey)
		}
	}

	return nil, errInvalidCacheType
}

func (sf *StoreOneReader[TKey, T]) Query(ctx context.Context) (*T, error) {
	if sf.QueryFunc == nil {
		return nil, ErrMaintenance
	}

	queryKey, err := sf.QueryKeyFunc(sf.CacheKey)
	if err != nil {
		return nil, err
	}

	t, err := sf.QueryFunc(ctx, queryKey)
	if err != nil {
		if err == pgx.ErrNoRows {
			_ = sf.Cache.SetMissing(ctx, sf.CacheKey)
		}

		slog.ErrorContext(ctx, "Failed to query value from DB", "cacheKey", sf.CacheKey, common.ErrAttr(err))

		return nil, err
	}

	atomic.StoreInt32(&sf.readFlag, 1)
	slog.Log(ctx, common.LevelTrace, "Retrieved entity from DB", "cacheKey", sf.CacheKey)

	if (sf.TTL > 0) || (sf.Refresh > 0) {
		_ = sf.Cache.SetEx(ctx, sf.CacheKey, t, sf.TTL, sf.Refresh)
	} else {
		_ = sf.Cache.Set(ctx, sf.CacheKey, t)
	}

	return t, nil
}

type StoreArrayReader[TKey any, T any] struct {
	CacheKey     CacheKey
	QueryFunc    func(context.Context, TKey) ([]*T, error)
	QueryKeyFunc func(CacheKey) (TKey, error)
	Cache        common.Cache[CacheKey, any]
	TTL          time.Duration
	Refresh      time.Duration
	readFlag     int32
	DropInvalid  bool
}

func (sf *StoreArrayReader[TKey, T]) Reload(ctx context.Context, key CacheKey, old any) (any, error) {
	return sf.Load(ctx, key)
}

func (sf *StoreArrayReader[TKey, T]) Load(ctx context.Context, key CacheKey) (any, error) {
	if sf.QueryFunc == nil {
		// in case of otter's refreshing, this should cause silent failure and eligibility for new refresh until item is expired
		// old item should be returned meanwhile
		return nil, ErrMaintenance
	}

	queryKey, err := sf.QueryKeyFunc(key)
	if err != nil {
		return nil, err
	}

	t, err := sf.QueryFunc(ctx, queryKey)
	if err != nil {
		if err == pgx.ErrNoRows {
			// unlike in case of one, we want to store empty array here and not "missing" value
			// because "no rows" is a valid result for "WHERE" query
			return []*T{}, nil
		}

		if err != otter.ErrNotFound {
			slog.ErrorContext(ctx, "Failed to query entities from DB", "cacheKey", key, common.ErrAttr(err))
		}

		return nil, err
	}

	slog.Log(ctx, common.LevelTrace, "Retrieved entities from DB", "cacheKey", key, "count", len(t))
	atomic.StoreInt32(&sf.readFlag, 1)

	return t, nil
}

func (sf *StoreArrayReader[TKey, T]) Read(ctx context.Context) ([]*T, error) {
	// GetEx should not return errTransactionCache
	data, err := sf.Cache.GetEx(ctx, sf.CacheKey, sf)
	if err != nil {
		return nil, err
	}

	if t, ok := data.([]*T); ok {
		slog.Log(ctx, common.LevelTrace, "Read array through cache", "cacheKey", sf.CacheKey, "count", len(t))

		if atomic.LoadInt32(&sf.readFlag) == 1 {
			if sf.TTL > 0 {
				_ = sf.Cache.SetTTL(ctx, sf.CacheKey, sf.TTL)
			}

			if sf.Refresh > 0 {
				_ = sf.Cache.SetRefresh(ctx, sf.CacheKey, sf.Refresh)
			}
		}

		return t, nil
	} else if data != nil {
		var expected []*T
		slog.ErrorContext(ctx, "Cache record type does not match", "cacheKey", sf.CacheKey, "expected", fmt.Sprintf("%T", expected), "actual", fmt.Sprintf("%T", data))

		if sf.DropInvalid {
			_ = sf.Cache.Delete(ctx, sf.CacheKey)
		}
	}

	return nil, errInvalidCacheType
}

func (sf *StoreArrayReader[TKey, T]) Query(ctx context.Context) ([]*T, error) {
	if sf.QueryFunc == nil {
		return nil, ErrMaintenance
	}

	queryKey, err := sf.QueryKeyFunc(sf.CacheKey)
	if err != nil {
		return nil, err
	}

	tt, err := sf.QueryFunc(ctx, queryKey)
	if err != nil {
		if err == pgx.ErrNoRows {
			tt = []*T{}
			// err = nil
		} else {
			slog.ErrorContext(ctx, "Failed to query value from DB", "cacheKey", sf.CacheKey, common.ErrAttr(err))
			return nil, err
		}
	}

	atomic.StoreInt32(&sf.readFlag, 1)
	slog.Log(ctx, common.LevelTrace, "Retrieved entities from DB", "cacheKey", sf.CacheKey, "count", len(tt))

	if (sf.TTL > 0) || (sf.Refresh > 0) {
		_ = sf.Cache.SetEx(ctx, sf.CacheKey, tt, sf.TTL, sf.Refresh)
	} else {
		_ = sf.Cache.Set(ctx, sf.CacheKey, tt)
	}

	return tt, nil
}

type CachedRefreshReader[TKey any, T any] struct {
	Key          TKey
	Cache        common.Cache[CacheKey, any]
	CacheKeyFunc func(TKey) CacheKey
	DropInvalid  bool
}

func (sf *CachedRefreshReader[TKey, T]) Read(ctx context.Context) (*T, bool, error) {
	cacheKey := sf.CacheKeyFunc(sf.Key)

	data, needsRefresh, err := sf.Cache.GetWithRefresh(ctx, cacheKey)
	if err != nil {
		return nil, false, err
	}

	if t, ok := data.(*T); ok {
		slog.Log(ctx, common.LevelTrace, "Read object through cache", "cacheKey", cacheKey)

		return t, needsRefresh, nil
	} else if data != nil {
		var expected *T
		slog.ErrorContext(ctx, "Cache record type does not match", "cacheKey", cacheKey, "expected", fmt.Sprintf("%T", expected), "actual", fmt.Sprintf("%T", data))

		if sf.DropInvalid {
			_ = sf.Cache.Delete(ctx, cacheKey)
		}
	}

	return nil, false, errInvalidCacheType
}

// TODO: Refactor this to use otter.Cache BulkGet() API
type StoreBulkReader[TArg comparable, TKey any, T any] struct {
	ArgFunc         func(*T) TArg
	QueryFunc       func(context.Context, []TKey) ([]*T, error)
	QueryKeyFunc    func(TArg) (TKey, error)
	Cache           common.Cache[CacheKey, any]
	CacheKeyFunc    func(TArg) CacheKey
	MinMissingCount uint
	DropInvalid     bool
}

// We convert []TArg -> []TKey so that QueryFunc for DB query can return []*T
// (before doing so we filter out cached entries using TArg -> CacheKey (CacheKeyFunc)).
// We mark missing items with reverse operation T -> TArg -> CacheKey (ArgFunc into CacheKeyFunc).
// Returns cached and fetched items separately
func (br *StoreBulkReader[TArg, TKey, T]) Read(ctx context.Context, args map[TArg]uint) ([]*T, []*T, error) {
	if len(args) == 0 {
		return []*T{}, []*T{}, nil
	}

	queryKeys := make([]TKey, 0, len(args))
	argsMap := make(map[TArg]struct{}, len(args))
	cached := make([]*T, 0, len(args))
	anyInputError := false

	for arg := range args {
		reader := &CachedRefreshReader[TArg, T]{
			Key:          arg,
			Cache:        br.Cache,
			CacheKeyFunc: br.CacheKeyFunc,
			DropInvalid:  br.DropInvalid,
		}

		if t, needsRefresh, err := reader.Read(ctx); err == nil {
			if (br.QueryFunc == nil) || !needsRefresh {
				cached = append(cached, t)
				continue
			}
		} else if err == ErrNegativeCacheHit {
			continue
		}

		if key, err := br.QueryKeyFunc(arg); err == nil {
			queryKeys = append(queryKeys, key)
			argsMap[arg] = struct{}{}
		} else {
			slog.ErrorContext(ctx, "Failed to create query key", "arg", arg, common.ErrAttr(err))
			anyInputError = true
		}
	}

	if len(queryKeys) == 0 {
		if len(cached) > 0 {
			slog.DebugContext(ctx, "All items are cached", "count", len(cached))
			return cached, []*T{}, nil
		}

		slog.WarnContext(ctx, "No valid keys to fetch from DB")
		if anyInputError {
			return nil, nil, ErrInvalidInput
		}
		return nil, nil, ErrNegativeCacheHit
	}

	if br.QueryFunc == nil {
		return cached, []*T{}, ErrMaintenance
	}

	items, err := br.QueryFunc(ctx, queryKeys)
	if err != nil && err != pgx.ErrNoRows {
		slog.ErrorContext(ctx, "Failed to query items", "keys", len(queryKeys), common.ErrAttr(err))
		return cached, nil, err
	}

	slog.DebugContext(ctx, "Fetched items from DB", "count", len(items))

	for _, item := range items {
		arg := br.ArgFunc(item)
		delete(argsMap, arg)
	}

	for missingKey := range argsMap {
		// TODO: Switch to a probabilistic logic via an interface for negative caching
		if count, ok := args[missingKey]; ok && (count >= br.MinMissingCount) {
			cacheKey := br.CacheKeyFunc(missingKey)
			_ = br.Cache.SetMissing(ctx, cacheKey)
		}
	}

	return cached, items, nil
}

// containsInvalidNameChars checks if name contains characters that are not letters, digits, spaces, or allowed punctuation.
// Returns the position and rune of the first invalid character, or -1 if all valid.
func containsInvalidNameChars(name string, allowedPunctuation string) (int, rune) {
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
			return i, r
		}
	}
	return -1, 0
}

func CanonicalPropertyDomain(ctx context.Context, domain string) (string, bool) {
	if domain == "" {
		return "", true
	}
	ascii, err := idna.Lookup.ToASCII(domain)
	ascii = strings.TrimSuffix(ascii, ".")
	if err != nil {
		slog.WarnContext(ctx, "Failed to normalize property domain", "domain", domain, common.ErrAttr(err))
		return domain, false
	}
	if ascii == "" || strings.HasPrefix(ascii, ".") || strings.HasSuffix(ascii, ".") || strings.Contains(ascii, "..") {
		return ascii, false
	}
	return ascii, true
}

// Lowercasing Unicode before IDNA can change the hostname (for example, U+0130).
func PropertyDomainForStorage(domain string) string {
	domain = strings.TrimSuffix(domain, ".")
	if utf8.RuneCountInString(domain) == len(domain) {
		return strings.ToLower(domain)
	}
	return domain
}

func propertyDomainOverride(ctx context.Context, domain string) pgtype.Text {
	ascii, ok := CanonicalPropertyDomain(ctx, domain)
	if !ok {
		return pgtype.Text{}
	}
	if ascii == domain {
		return Text("")
	}
	return Text(ascii)
}

// Keep origin checks working for properties awaiting the on-demand backfill.
func normalizePropertyDomain(ctx context.Context, property *dbgen.Property) {
	if property != nil && !property.DomainASCII.Valid {
		property.DomainASCII = propertyDomainOverride(ctx, property.Domain)
	}
}

// Stop at the registrable domain so a shared suffix cannot claim other tenants.
func propertyParentDomains(domain string) []string {
	root, err := publicsuffix.EffectiveTLDPlusOne(domain)
	if err != nil {
		return nil
	}
	var parents []string
	for domain != root {
		_, domain, _ = strings.Cut(domain, ".")
		parents = append(parents, domain)
	}
	return parents
}

func NewDefaultPropertyParams(name, domain string, userID int32) *dbgen.CreatePropertyParams {
	return &dbgen.CreatePropertyParams{
		Name:             name,
		CreatorID:        Int(userID),
		Domain:           domain,
		Level:            Int2(int16(common.DifficultyLevelMedium)),
		Growth:           dbgen.DifficultyGrowthMedium,
		ValidityInterval: 6 * time.Hour,
		AllowSubdomains:  false,
		AllowLocalhost:   false,
		MaxReplayCount:   1,
	}
}

func NewUpdatePropertyParams(property *dbgen.Property) *dbgen.UpdatePropertyParams {
	return &dbgen.UpdatePropertyParams{
		ID:                        property.ID,
		Name:                      property.Name,
		Level:                     property.Level,
		Growth:                    property.Growth,
		Challenge:                 dbgen.NullChallengeType{ChallengeType: property.Challenge, Valid: true},
		ValidityInterval:          property.ValidityInterval,
		EdgeTokenValidityInterval: property.EdgeTokenValidityInterval,
		AllowSubdomains:           property.AllowSubdomains,
		AllowLocalhost:            property.AllowLocalhost,
		MaxReplayCount:            property.MaxReplayCount,
		CreatorID:                 property.CreatorID,
		OrgID:                     property.OrgID,
	}
}

// EdgeTokenValidityIndex picks the nearest supported duration (ties round down),
// returning its one-based index or zero when disabled.
func EdgeTokenValidityIndex(period time.Duration) int {
	if period <= 0 {
		return 0
	}
	for i, duration := range puzzle.ValidityDurations {
		if period <= duration {
			if i > 0 && period-puzzle.ValidityDurations[i-1] <= duration-period {
				return i
			}
			return i + 1
		}
	}
	return len(puzzle.ValidityDurations)
}
