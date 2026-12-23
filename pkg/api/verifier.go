package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"math/bits"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/config"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/db"
	dbgen "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/generated"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/difficulty"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/leakybucket"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/puzzle"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/rules"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/medama-io/go-useragent"
	"golang.org/x/crypto/blake2b"
	"golang.org/x/sync/semaphore"
)

var (
	errUninitialized            = errors.New("not initialized")
	errInvalidPropertyChallenge = errors.New("invalid property challenge")
	errVerificationBusy         = errors.New("verification capacity exhausted")
)

type PuzzleEngine interface {
	Create(puzzleID uint64, propertyID [puzzle.PropertyIDSize]byte, difficulty uint8) puzzle.Puzzle
	Write(ctx context.Context, p puzzle.Puzzle, extraSalt []byte, w http.ResponseWriter) error
	ParseSolutionPayload(ctx context.Context, payload []byte) (puzzle.SolutionPayload, error)
	Verify(ctx context.Context, payload puzzle.SolutionPayload, expectedOwner puzzle.OwnerIDSource, tnow time.Time) (*puzzle.VerifyResult, *dbgen.Property, error)
}

// Publish the header and its tracking policy together so puzzle requests never wait for Argon2id admission.
type puzzleSettings struct {
	fingerprintHeader string
	trackNetwork      bool
	argon2IDEnabled   bool
}

type Verifier struct {
	Salt                    *puzzleSalt
	UserFingerprintKey      *userFingerprintKey
	FingerprintHeaderKey    common.ConfigItem
	Argon2IDMemoryBudgetKey common.ConfigItem
	MinSolveTimeAtMediumKey common.ConfigItem
	UAParser                *useragent.Parser
	Store                   db.Implementor
	TestPuzzle              puzzle.Puzzle
	TestPuzzleData          *puzzle.PuzzlePayload
	TestSolutions           puzzle.SolutionPayload
	PropertyStats           *leakybucket.CircularBucketManager
	rateLimitHeader         string
	puzzleSettings          atomic.Pointer[puzzleSettings]
	verificationMu          sync.RWMutex
	verificationSemaphore   *semaphore.Weighted
	verificationCapacityKiB int64
	minSolveTimeAtMedium    atomic.Pointer[time.Duration]
}

var _ PuzzleEngine = (*Verifier)(nil)

func NewVerifier(cfg common.ConfigStore, store db.Implementor, fingerprintHeaderKey common.ConfigItem, uaParser *useragent.Parser) *Verifier {
	if uaParser == nil {
		uaParser = useragent.NewParser()
	}

	testPuzzle := puzzle.NewComputePuzzle(0 /*puzzle ID*/, db.TestPropertyUUID.Bytes, 0 /*difficulty*/)
	budgetKey := cfg.Get(common.Argon2IDMemoryBudgetKey)
	minSolveTimeKey := cfg.Get(common.MinSolveTimeAtMediumKey)
	capacity := config.Argon2IDMemoryBudgetKiB(context.Background(), budgetKey, int64(puzzle.Argon2IDMemoryKiB))
	v := &Verifier{
		Salt:                    NewPuzzleSalt(cfg.Get(common.APISaltKey)),
		UserFingerprintKey:      NewUserFingerprintKey(cfg.Get(common.UserFingerprintIVKey)),
		FingerprintHeaderKey:    fingerprintHeaderKey,
		Argon2IDMemoryBudgetKey: budgetKey,
		MinSolveTimeAtMediumKey: minSolveTimeKey,
		rateLimitHeader:         cfg.Get(common.RateLimitHeaderKey).Value(),
		UAParser:                uaParser,
		Store:                   store,
		TestPuzzle:              testPuzzle,
		TestSolutions:           puzzle.NewStubPayload(testPuzzle),
		PropertyStats:           leakybucket.NewCircularBucketManager(PropertyBucketSize),
		verificationSemaphore:   semaphore.NewWeighted(capacity),
		verificationCapacityKiB: capacity,
	}
	v.puzzleSettings.Store(&puzzleSettings{
		argon2IDEnabled: capacity > 0,
	})
	return v
}

func (v *Verifier) Update(ctx context.Context) error {
	if err := v.Salt.Update(); err != nil {
		slog.ErrorContext(ctx, "Failed to update puzzle salt", common.ErrAttr(err))
		return err
	}

	var err error
	v.TestPuzzleData, err = v.TestPuzzle.Serialize(ctx, v.Salt.Value(), nil /*property salt*/)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to serialize test puzzle", common.ErrAttr(err))
		return err
	}

	if err := v.UserFingerprintKey.Update(); err != nil {
		slog.ErrorContext(ctx, "Failed to update user fingerprint key", common.ErrAttr(err))
		return err
	}

	v.UpdateConfigs(ctx)
	return nil
}

func shouldTrackNetwork(header, rateLimitHeader string) bool {
	switch strings.ToLower(header) {
	case "", strings.ToLower(rateLimitHeader),
		"client-ip", "x-client-ip", "x-real-ip", "x-cluster-client-ip", "x-original-client-ip",
		"forwarded", "forwarded-for", "x-forwarded-for", "x-original-forwarded-for", "x-forwarded-ip",
		"cf-connecting-ip", "cf-connecting-ipv6", "cf-pseudo-ipv4", "true-client-ip", "fastly-client-ip",
		"fly-client-ip", "x-envoy-external-address", "x-azure-clientip", "x-appengine-user-ip", "cloudfront-viewer-address":
		return false
	}
	return true
}

func (v *Verifier) UpdateConfigs(ctx context.Context) {
	v.updateMinSolveTimeAtMedium(ctx)
	header := http.CanonicalHeaderKey(v.FingerprintHeaderKey.Value())
	// Match NewIPAddrRateLimiter's startup header until restart, even when the fingerprint header reloads.
	track := shouldTrackNetwork(header, v.rateLimitHeader)
	if header != "" {
		slog.DebugContext(ctx, "Using fingerprint header", "header", header, "track_networks", track)
	}
	capacity := config.Argon2IDMemoryBudgetKiB(ctx, v.Argon2IDMemoryBudgetKey, int64(puzzle.Argon2IDMemoryKiB))

	v.verificationMu.Lock()
	defer v.verificationMu.Unlock()
	if v.verificationSemaphore == nil || capacity != v.verificationCapacityKiB {
		v.verificationSemaphore = semaphore.NewWeighted(capacity)
		v.verificationCapacityKiB = capacity
	}
	v.puzzleSettings.Store(&puzzleSettings{
		fingerprintHeader: header,
		trackNetwork:      track,
		argon2IDEnabled:   capacity > 0,
	})
}

func (v *Verifier) updateMinSolveTimeAtMedium(ctx context.Context) {
	v.minSolveTimeAtMedium.Store(config.MinSolveTimeAtMedium(ctx, v.MinSolveTimeAtMediumKey))
}

func (v *Verifier) argon2IDEnabled() bool {
	return v.puzzleSettings.Load().argon2IDEnabled
}

func (v *Verifier) WriteTestPuzzle(w io.Writer) error {
	if v.TestPuzzleData == nil {
		return errUninitialized
	}

	return v.TestPuzzleData.Write(w)
}

func (v *Verifier) Create(puzzleID uint64, propertyID [puzzle.PropertyIDSize]byte, difficulty uint8) puzzle.Puzzle {
	return puzzle.NewComputePuzzle(puzzleID, propertyID, difficulty)
}

func (v *Verifier) Write(ctx context.Context, p puzzle.Puzzle, extraSalt []byte, w http.ResponseWriter) error {
	payload, err := p.Serialize(ctx, v.Salt.Value(), extraSalt)
	if err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return err
	}

	common.WriteHeaders(w, common.NoCacheHeaders)
	common.WriteHeaders(w, headersContentPlain)
	return payload.Write(w)
}

func (v *Verifier) ParseSolutionPayload(ctx context.Context, data []byte) (puzzle.SolutionPayload, error) {
	data = bytes.TrimRight(data, " \t\r\n")
	// this is faster than doing base64 decoding and parsing of zero puzzle
	if v.TestPuzzleData.IsSuffixFor(data) {
		// lazy roughly check solutions (without "dot" and puzzle)
		solutionsBase64Size := len(data) - v.TestPuzzleData.Size() - 1
		slog.Log(ctx, common.LevelTrace, "Detected test puzzle suffix in verify payload", "remaining", solutionsBase64Size)
		solutionsMaxSize := base64.StdEncoding.DecodedLen(solutionsBase64Size)
		if solutionsMaxSize < v.TestPuzzle.SolutionsCount()*puzzle.SolutionLength {
			return nil, errTestSolutions
		}
		return v.TestSolutions, nil
	}

	return puzzle.ParseVerifyPayload[puzzle.ComputePuzzle](ctx, data)
}

func (v *Verifier) verifyPuzzleValid(ctx context.Context, payload puzzle.SolutionPayload, tnow time.Time) (puzzle.Puzzle, *dbgen.Property, puzzle.VerifyError) {
	p := payload.Puzzle()

	propertyID := p.PropertyID()
	if p.IsZero() && bytes.Equal(propertyID[:], db.TestPropertyUUID.Bytes[:]) {
		slog.Log(ctx, common.LevelTrace, "Verifying test puzzle", common.PuzzleIDAttr(p.PuzzleID()))
		return p, nil, puzzle.TestPropertyError
	}

	if expiration := p.Expiration(); !tnow.Before(expiration) {
		slog.WarnContext(ctx, "Puzzle is expired", "expiration", expiration, "now", tnow, common.PuzzleIDAttr(p.PuzzleID()))
		return p, nil, puzzle.PuzzleExpiredError
	}

	// "else" branch is handled below _after_ we fetch the property from DB
	if !payload.NeedsExtraSalt() {
		if serr := payload.VerifySignature(ctx, v.Salt.Value(), nil /*extra salt*/); serr != nil {
			return p, nil, puzzle.IntegrityError
		}
	}

	// the reason we delay accessing DB for API key and not for sitekey is that sitekey comes from a signed puzzle payload
	// and API key is a rather random string in HTTP header so has a higher chance of misuse
	sitekey := db.UUIDToSiteKey(pgtype.UUID{Valid: true, Bytes: propertyID})
	property, err := v.Store.Impl().RetrievePropertyBySitekey(ctx, sitekey)
	if err != nil {
		switch err {
		case db.ErrNegativeCacheHit, db.ErrRecordNotFound, db.ErrSoftDeleted:
			return p, nil, puzzle.InvalidPropertyError
		case db.ErrDisabled:
			return p, nil, puzzle.VerifyErrorOther
		case db.ErrMaintenance:
			if payload.NeedsExtraSalt() {
				// Cannot verify signature without property salt - reject to prevent forgery attacks
				return p, nil, puzzle.IntegrityError
			}
			return p, nil, puzzle.MaintenanceModeError
		default:
			slog.ErrorContext(ctx, "Failed to find property by sitekey", "sitekey", sitekey, common.PuzzleIDAttr(p.PuzzleID()), common.ErrAttr(err))
			return p, nil, puzzle.VerifyErrorOther
		}
	}

	if payload.NeedsExtraSalt() {
		if serr := payload.VerifySignature(ctx, v.Salt.Value(), property.Salt); serr != nil {
			return p, nil, puzzle.IntegrityError
		}
	}

	return p, property, puzzle.VerifyNoError
}

func (v *Verifier) checkUserPermissions(ctx context.Context, property *dbgen.Property, userID int32) bool {
	// TODO: User should only access property that belongs to active subscriber
	// currently we just allow all access and rely on userLimiter logic in APIs but we should somehow check
	// this here as well. So if user has inactive subscription, they shouldn't access their own properties
	// but they can access properties from other ("valid") orgs where they are a member
	if property.OrgOwnerID.Int32 == userID {
		return true
	}

	if property.CreatorID.Int32 == userID {
		// A property creator keeps access only while they are still a member of the
		// organization that owns the property: leaving the organization or being
		// removed from it must revoke verification access.
		if !property.OrgID.Valid || v.Store.CheckUserPropertyAccess(ctx, property, userID) {
			return true
		}

		slog.WarnContext(ctx, "Property creator is not a member of the owning organization", "userID", userID,
			"propID", property.ID, "orgID", property.OrgID.Int32)

		return false
	}

	slog.DebugContext(ctx, "Org owner does not match expected owner", "expectedOwner", userID,
		"orgOwner", property.OrgOwnerID.Int32, "propertyCreator", property.CreatorID.Int32)

	// at this point we know user is a legit user (due to OwnerIDSource found someone) and we only need to check if
	// they are the org member, because currently they are NOT an org/property owner

	if v.Store.CheckUserPropertyAccess(ctx, property, userID) {
		return true
	}

	slog.WarnContext(ctx, "User does not have permissions to access property", "userID", userID, "propID", property.ID)

	return false
}

func (v *Verifier) Verify(ctx context.Context, verifyPayload puzzle.SolutionPayload, expectedOwner puzzle.OwnerIDSource, tnow time.Time) (*puzzle.VerifyResult, *dbgen.Property, error) {
	return v.verify(ctx, verifyPayload, expectedOwner, tnow, false /*skip memory semaphore*/)
}

// VerifyUnsafe skips Argon2id memory admission. Callers must bound concurrent verifications themselves.
func (v *Verifier) VerifyUnsafe(ctx context.Context, verifyPayload puzzle.SolutionPayload, expectedOwner puzzle.OwnerIDSource, tnow time.Time) (*puzzle.VerifyResult, *dbgen.Property, error) {
	return v.verify(ctx, verifyPayload, expectedOwner, tnow, true /*skip memory semaphore*/)
}

func (v *Verifier) verify(
	ctx context.Context,
	verifyPayload puzzle.SolutionPayload,
	expectedOwner puzzle.OwnerIDSource,
	tnow time.Time,
	skipMemorySemaphore bool,
) (*puzzle.VerifyResult, *dbgen.Property, error) {
	puzzleObject, property, perr := v.verifyPuzzleValid(ctx, verifyPayload, tnow)
	result := puzzle.NewVerifyResult(perr)
	createdAtFishy := false
	if puzzleObject != nil && !puzzleObject.IsZero() {
		result.PuzzleID = puzzleObject.PuzzleID()
		// The puzzle bytes are untrusted until their signature is verified (and expiration is parsed from those bytes)
		// Zero CreatedAt means the result is not reportable so we protect DB from attacker-controlled rows (and previously
		// we used result.Valid() which checks IDs and CreatedAt, but not the verification error)
		// So we want to establish fact of: "Non-zero analytics timestamps came from a signature-validated puzzle"
		if perr == puzzle.VerifyNoError || perr == puzzle.MaintenanceModeError {
			result.ExpiresAt = puzzleObject.Expiration().UTC()
			validityPeriod := puzzle.DefaultValidityPeriod
			if property != nil && !puzzleObject.IsStub() {
				validityPeriod = property.ValidityInterval
			}
			validityPeriod = min(validityPeriod, puzzle.MaxValidityPeriod)
			// If the property's interval was lowered after issuance, the inferred CreatedAt lands in the future; the timing heuristic is unreliable then, so we skip it and record the MaxValidityPeriod bound.
			result.CreatedAt = result.ExpiresAt.Add(-validityPeriod)
			if result.CreatedAt.After(tnow) {
				createdAtFishy = true
				result.CreatedAt = result.ExpiresAt.Add(-puzzle.MaxValidityPeriod)
			}
		}
	}
	if property != nil {
		result.UserID = property.OrgOwnerID.Int32
		result.OrgID = property.OrgID.Int32
		result.PropertyID = property.ID
		result.Domain = property.Domain
	}
	if perr != puzzle.VerifyNoError && perr != puzzle.MaintenanceModeError {
		return result, property, nil
	}

	if property != nil {
		// position in code where expected owner is checked is a tradeoff between compute for verifying solutions (below)
		// and IO for accessing DB of potentially malicious request (in case not-yet-checked API key turns out invalid)
		if ownerID, ownerOrgID, err := expectedOwner.OwnerID(ctx, tnow); err == nil {
			if !v.checkUserPermissions(ctx, property, ownerID) {
				result.SetError(puzzle.WrongOwnerError)
				return result, property, nil
			}

			// for scoped API keys, we want to take org ID into account
			if (ownerOrgID != nil) && property.OrgID.Valid && (property.OrgID.Int32 != *ownerOrgID) {
				slog.WarnContext(ctx, "Owner org scope does not match property org", "propertyOrgID", property.OrgID.Int32, "ownerOrgID", *ownerOrgID)
				result.SetError(puzzle.OrgScopeError)
				return result, property, nil
			}
		} else {
			slog.ErrorContext(ctx, "Failed to fetch valid owner ID", "puzzleID", puzzleObject.PuzzleID(), common.ErrAttr(err))
			// Only genuine auth failures collapse to errPuzzleOwner (-> 403). Infrastructure
			// errors propagate as-is so the verify handlers' default branch returns 5xx,
			// matching how the AuthMiddleware classifies the same lookup.
			if errors.Is(err, errInvalidAPIKey) || errors.Is(err, errAPIKeyScope) || errors.Is(err, errAPIKeyNotSet) {
				return nil, property, errPuzzleOwner
			}
			return nil, property, err
		}
	}

	var maxCount uint32 = 1
	if property != nil && property.MaxReplayCount > 0 {
		maxCount = uint32(property.MaxReplayCount)
	}
	reservation, reserved := v.Store.ReserveVerifiedPuzzle(ctx, puzzleObject, maxCount, tnow)
	if !reserved {
		slog.WarnContext(ctx, "Puzzle is already cached", "count", maxCount, common.PuzzleIDAttr(puzzleObject.PuzzleID()))
		result.SetError(puzzle.VerifiedBeforeError)
		return result, property, nil
	}

	var maxSolveTime *time.Duration
	// Skip the solution-timing heuristic when CreatedAt is fishy (see above).
	if !result.CreatedAt.IsZero() && !createdAtFishy {
		// Bound client-reported time by the age inferred from the signed expiration.
		maxSolveTime = new(tnow.Sub(result.CreatedAt))
	}
	metadata, verr, err := v.verifyPayload(ctx, verifyPayload, maxSolveTime, skipMemorySemaphore)
	if err != nil || (verr != puzzle.VerifyNoError && verr != puzzle.SolutionTimingError) {
		reservation.Release()
	}
	if err != nil {
		return nil, property, err
	}

	result.EdgeTokenValidity = puzzleObject.EdgeTokenValidity()
	result.PuzzleVersion = puzzleObject.Version()

	if verr != puzzle.VerifyNoError {
		// NOTE: unlike solutions/puzzle, diagnostics bytes can be totally tampered
		vlog := slog.With("result", verr.String(), "clientError", metadata.ErrorCode(), "elapsedMillis", metadata.ElapsedMillis(), "puzzleID", puzzleObject.PuzzleID())
		if property != nil {
			vlog = vlog.With("userID", property.OrgOwnerID.Int32, "propID", property.ID)
		}
		vlog.WarnContext(ctx, "Puzzle verification returned a diagnostic")

		result.SetError(verr)
		return result, property, nil
	}

	return result, property, nil
}

func (v *Verifier) verifyPayload(ctx context.Context, payload puzzle.SolutionPayload, maxSolveTime *time.Duration, skipMemorySemaphore bool) (*puzzle.Metadata, puzzle.VerifyError, error) {
	minimum := v.minSolveTimeAtMedium.Load()
	if payload.Puzzle().Challenge() != puzzle.ChallengeArgon2ID {
		metadata, result := payload.VerifySolutions(ctx, minimum, maxSolveTime)
		return metadata, result, nil
	}
	v.verificationMu.RLock()
	defer v.verificationMu.RUnlock()
	if v.verificationCapacityKiB == 0 {
		return nil, puzzle.VerifyErrorOther, nil
	}
	if skipMemorySemaphore {
		if err := ctx.Err(); err != nil {
			return nil, puzzle.VerifyNoError, err
		}
		metadata, result := payload.VerifySolutions(ctx, minimum, maxSolveTime)
		return metadata, result, nil
	}
	if v.verificationSemaphore == nil {
		return nil, puzzle.VerifyNoError, errUninitialized
	}
	weight := int64(puzzle.Argon2IDMemoryKiB)
	if ctx.Err() != nil {
		return nil, puzzle.VerifyNoError, ctx.Err()
	}
	acquireCtx, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
	err := v.verificationSemaphore.Acquire(acquireCtx, weight)
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return nil, puzzle.VerifyNoError, ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) {
			slog.WarnContext(ctx, "Verification capacity exhausted", "weightKiB", weight, "capacityKiB", v.verificationCapacityKiB)
			return nil, puzzle.VerifyNoError, errVerificationBusy
		}
		return nil, puzzle.VerifyNoError, err
	}
	defer v.verificationSemaphore.Release(weight)
	if ctx.Err() != nil {
		return nil, puzzle.VerifyNoError, ctx.Err()
	}
	metadata, result := payload.VerifySolutions(ctx, minimum, maxSolveTime)
	return metadata, result, nil
}

func (v *Verifier) recordPuzzleStats(property *dbgen.Property, tnow time.Time) {
	if property != nil {
		v.PropertyStats.RecordPuzzles(property.ID, 1, tnow)
	}
}

func (v *Verifier) recordVerificationStats(result *puzzle.VerifyResult, tnow time.Time) {
	if result == nil || result.PropertyID == 0 || result.Error == puzzle.WrongOwnerError || result.Error == puzzle.OrgScopeError {
		return
	}
	if result.PuzzleID == 0 {
		v.PropertyStats.RecordPuzzles(result.PropertyID, 1, tnow)
	}
	// NOTE: we don't filter out `result.Success()`, like in other places, because here we are interested in ALL attempts
	v.PropertyStats.RecordVerifications(result.PropertyID, 1, tnow)
}

func selectPropertyChallenge(selected dbgen.ChallengeType, logical uint8, captchaVersion string, argonEnabled bool) (challenge puzzle.Challenge, wireDifficulty uint8, fallback bool, err error) {
	switch selected {
	case "", dbgen.ChallengeTypeBlake2b:
		return puzzle.ChallengeBlake2b, logical, false, nil
	case dbgen.ChallengeTypeArgon2ID:
		if !argonEnabled {
			return puzzle.ChallengeBlake2b, logical, false, nil
		}
		if captchaVersion == "1" {
			return puzzle.ChallengeBlake2b, logical, true, nil
		}
		if wire, ok := puzzle.Argon2IDWireDifficulty(logical); ok {
			return puzzle.ChallengeArgon2ID, wire, false, nil
		}
		return puzzle.ChallengeBlake2b, logical, true, nil
	default:
		return 0, 0, false, errInvalidPropertyChallenge
	}
}

func (v *Verifier) requestFingerprint(r *http.Request, contextIP any) (fingerprint, userKey common.TFingerprint, trackNetworks bool) {
	hash, err := blake2b.New256(v.UserFingerprintKey.Value())
	if err != nil {
		slog.ErrorContext(r.Context(), "Failed to create blake2b hmac", common.ErrAttr(err))
		id := common.RandomFingerprint()
		return id, id, false
	}

	settings := v.puzzleSettings.Load()
	ip, hasIP := contextIP.(netip.Addr)
	var headerValue string
	if settings.fingerprintHeader != "" {
		headerValue = r.Header.Get(settings.fingerprintHeader)
	}
	if len(headerValue) > 0 && len(headerValue) <= 256 {
		hash.Write([]byte(headerValue))
		trackNetworks = settings.trackNetwork
	} else if hasIP {
		hash.Write(ip.AsSlice())
	} else {
		slog.ErrorContext(r.Context(), "Rate limit context key type mismatch", "ip", contextIP)
		hash.Write([]byte(r.RemoteAddr))
	}
	sum := hash.Sum(nil)
	fingerprint = binary.BigEndian.Uint64(sum)
	userKey = fingerprint
	if trackNetworks && ip.IsValid() {
		// Mix both IP halves with unused digest bytes for a stable, IP-specific bucket across cache reloads.
		addr := ip.As16()
		hi, lo := bits.Mul64(
			binary.BigEndian.Uint64(addr[:8])^binary.BigEndian.Uint64(sum[8:16]),
			binary.BigEndian.Uint64(addr[8:])^binary.BigEndian.Uint64(sum[16:24]),
		)
		userKey = hi ^ lo
	}
	return fingerprint, userKey, trackNetworks
}

func (v *Verifier) PuzzleForRequest(r *http.Request, levels *difficulty.Levels, rulesPair *rules.RulesPair, ri *rules.RequestInfo) (puzzle.Puzzle, *dbgen.Property, error) {
	ctx := r.Context()
	property, isProperty := ctx.Value(common.PropertyContextKey).(*dbgen.Property)
	contextIP := ctx.Value(common.RateLimitKeyContextKey)

	// property will not be cached for auth.backfillDelay and we return an "average" puzzle instead
	// this is done in order to not check the DB on the hot path (decrease attack surface)
	// and if IP address is missing from context, something is fishy
	if !isProperty || (property == nil) || (contextIP == nil) {
		sitekey, ok := ctx.Value(common.SitekeyContextKey).(string)
		if !ok || len(sitekey) == 0 {
			// this shouldn't happen as we sort this in Sitekey() auth middleware, but just in case
			return nil, nil, errInvalidArg
		}

		if sitekey == db.TestPropertySitekey {
			return nil, nil, db.ErrTestProperty
		}

		uuid := db.UUIDFromSiteKey(sitekey)
		// NOTE: we potentially can include user fingerprint stats into the calculation of difficulty
		// but it's besides the point of "quickly returning smth valid from public endpoint"
		// (all valid properties should be more or less aggressively cached all of the time anyways)
		stubPuzzle := v.Create(0 /*puzzle ID*/, uuid.Bytes, uint8(common.DifficultyLevelMedium))
		// if it's a legit request, then puzzle will be also legit (verifiable) with this PropertyID
		if err := stubPuzzle.Init(puzzle.DefaultValidityPeriod); err != nil {
			slog.ErrorContext(ctx, "Failed to init stub puzzle", common.ErrAttr(err))
		}

		slog.Log(ctx, common.LevelTrace, "Returning stub puzzle before auth is backfilled", "puzzleID", stubPuzzle.PuzzleID(),
			"sitekey", sitekey, "difficulty", stubPuzzle.Difficulty())
		return stubPuzzle, nil, nil
	}

	fingerprint, userKey, trackNetworks := v.requestFingerprint(r, contextIP)
	tnow := time.Now()

	var difficultyProperty difficulty.Property = difficulty.NewDBProperty(property)
	if rulesPair != nil {
		difficultyProperty = rulesPair.Apply(ri, difficultyProperty)
	}

	traffic := v.PropertyStats.Snapshot(property.ID, tnow)
	breakdown, _, err := levels.DifficultyEx(ctx, fingerprint, userKey, difficultyProperty, tnow, traffic)
	puzzleDifficulty := breakdown.Total()
	// Solver capability is independent of the supported puzzle wire format.
	captchaVersion := r.Header.Get(common.HeaderCaptchaVersion)
	challenge, wireDifficulty, fallback, challengeErr := selectPropertyChallenge(property.Challenge, puzzleDifficulty, captchaVersion, v.argon2IDEnabled())
	if challengeErr != nil {
		slog.ErrorContext(ctx, "Invalid property challenge", "propID", property.ID, "challenge", property.Challenge, common.ErrAttr(challengeErr))
		return nil, property, challengeErr
	}

	puzzleID := puzzle.NextPuzzleID()
	result, challengeErr := puzzle.NewComputePuzzleForChallenge(puzzleID, property.ExternalID.Bytes, wireDifficulty, challenge)
	if challengeErr != nil {
		return nil, property, challengeErr
	}
	if err := result.Init(property.ValidityInterval); err != nil {
		slog.ErrorContext(ctx, "Failed to init puzzle", common.ErrAttr(err))
	}
	// Older "1"/"2" senders cannot parse v3 unless they separately advertise it.
	// Preserve the existing v3 behavior for other captcha-version values and omission.
	supportsV3 := r.Header.Get(common.HeaderPuzzleVersion) == "3" || (captchaVersion != "1" && captchaVersion != "2")
	if property.EdgeTokenValidityInterval > 0 && supportsV3 {
		result.SetEdgeTokenValidity(difficultyProperty.EdgeTokenValidity())
	}

	accessRecord := v.createPuzzleAccess(difficultyProperty, fingerprint, result, tnow, ri)
	accessRecord.Difficulty = breakdown
	accessRecord.TrackNetwork = trackNetworks
	if accessErr := levels.RecordAccess(ctx, accessRecord); err == nil {
		err = accessErr
	}

	slog.Log(ctx, common.LevelTrace, "Prepared new puzzle", "propID", property.ID, "requestedChallenge", property.Challenge,
		"challenge", result.Challenge(), "logicalDifficulty", puzzleDifficulty, "wireDifficulty", wireDifficulty,
		"blakeFallback", fallback,
		"puzzleID", result.PuzzleID(), "userID", property.OrgOwnerID.Int32)

	return result, property, err
}

func (v *Verifier) createPuzzleAccess(difficultyProperty difficulty.Property, fingerprint common.TFingerprint, result puzzle.Puzzle, tnow time.Time, ri *rules.RequestInfo) *common.AccessRecord {
	accessRecord := &common.AccessRecord{
		Fingerprint: fingerprint,
		UserID:      difficultyProperty.OwnerID(),
		OrgID:       difficultyProperty.OrgID(),
		PropertyID:  difficultyProperty.ID(),
		RuleID:      difficultyProperty.RuleID(),
		Timestamp:   tnow,
		PuzzleID:    result.PuzzleID(),
		ExpiresAt:   result.Expiration(),
	}
	if ri != nil {
		parsedUA := ri.ParsedUserAgent(v.UAParser)
		accessRecord.Browser = parsedUA.Browser().String()
		accessRecord.OS = parsedUA.OS().String()
		accessRecord.Device = parsedUA.Device().String()
		if major, err := strconv.ParseUint(parsedUA.BrowserVersionMajor(), 10, 16); err == nil {
			accessRecord.BrowserMajor = uint16(major)
		}
		accessRecord.IPFamily, accessRecord.IPPrefix = common.MaskedIPPrefix(ri.IPAddr())
	}

	return accessRecord
}
