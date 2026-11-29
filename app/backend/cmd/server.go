// Package cmd implements the zcrypt HTTP API.
package cmd

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/zcrypt/zcrypt/adapters"
	"github.com/zcrypt/zcrypt/config"
	"github.com/zcrypt/zcrypt/crypto"
	"github.com/zcrypt/zcrypt/geoip"
	"github.com/zcrypt/zcrypt/index"
	"github.com/zcrypt/zcrypt/netguard"
	"github.com/zcrypt/zcrypt/pipeline"
	"github.com/zcrypt/zcrypt/reppool"
	"github.com/zcrypt/zcrypt/types"
)

// Server holds shared state for all HTTP handlers.
type Server struct {
	db        *index.DB
	cfg       *config.Config
	progress  *pipeline.ProgressEmitter
	masterKey []byte

	allowedOrigins map[string]bool

	// Per-user adapter cache: userID → (platform:username → adapter)
	adapterMu    sync.RWMutex
	adapterCache map[string]map[string]adapters.PlatformAdapter
	// adapterOwn marks which cached adapter keys are the user's OWN connected
	// accounts (userID → key → true); the rest are the shared pool. Rewritten
	// with adapterCache on every rebuild, so it never outlives a stale entry.
	adapterOwn map[string]map[string]bool
	poolCache  map[string]map[string]*reppool.Manager
	// adapterCacheExpiry marks cache entries built with ≥1 failed adapter so the
	// failed tokens get retried after a short TTL instead of being negative-cached
	// until restart. Entries with zero failures never appear here (no expiry).
	adapterCacheExpiry map[string]time.Time
	// adapterErrors records why an adapter failed to build (userID → platform →
	// short token-free reason) so handlers can surface WHY instead of a generic 500.
	adapterErrors map[string]map[string]string

	// Cached plan configurations
	planMu    sync.RWMutex
	planCache *types.PlanConfigs

	// Auth-specific rate limiter: stricter limits for login/register (5 req per 5 min per IP)
	authLimiter *rateLimiter
	// appSignupLimiter caps accounts created per person per day by requests
	// marked as the desktop or Android app, which skip Turnstile.
	appSignupLimiter *rateLimiter
	// stepUp counts public links made per account and network for the
	// step-up Turnstile check (step_up.go).
	stepUp stepUpState
	// Failed-login limiter keyed on (email, IP): counts only failures, so a
	// stranger's bad guesses cannot lock the owner out from their own IP.
	loginFailLimiter *rateLimiter
	geo              *geoip.DB
	netGuard         *netguard.Guard
	turnstileURL     string
	// Per-email send limiter for reset, verification and magic-link emails,
	// keyed on (flow, email) so one flow never starves another or login.
	emailSendLimiter *rateLimiter
	// Per-user rate limiter: 100 req per 1 min for authenticated API calls
	userLimiter *rateLimiter
	// Share endpoint rate limiter: 30 req per 1 min per IP (prevents brute-force)
	shareLimiter *rateLimiter
	// shareChunkLimiter bounds chunk downloads from public links per IP. A large
	// file is hundreds of chunks, far past shareLimiter's 30 a minute.
	shareChunkLimiter *rateLimiter
	// releases memoises the GitHub releases API behind /api/download/{target},
	// so a burst of installer downloads doesn't exhaust its 60/hr unauthenticated
	// rate limit.
	releases *releaseCache

	// Web Push: cached signing keys, the endpoint allowlist check (a field so
	// tests can point it at a local server) and a client that won't redirect.
	push             pushState
	pushHostOK       func(endpoint string) bool
	pushHTTP         *http.Client
	pushSink         func(userID string, msg pushMessage)
	filesAdded       *filesAddedBatcher
	linkViewNotice   *rateLimiter
	keyLookupLimiter *rateLimiter
	inviteLimiter    *rateLimiter
	// 2FA code limiters: per-IP caps code-spraying across accounts; per-user
	// caps brute-forcing one account across rotating IPs. Deliberately separate
	// from authLimiter so a 2FA login doesn't consume login-attempt budget.
	twoFAIPLimiter   *rateLimiter
	twoFAUserLimiter *rateLimiter
	// Send init rate limiter: 5 inits per hour per IP (anonymous upload)
	sendLimiter *rateLimiter
	// Pad create rate limiter: 10 creates per hour per IP
	padLimiter *rateLimiter
	// Transfer-join rate limiter: 5 join attempts per 10 min per IP (pairing-code brute-force guard)
	transferJoinLimiter   *rateLimiter
	transferCreateLimiter *rateLimiter
	// Desktop-OAuth poll limiter: 30 polls per minute per IP
	desktopPollLimiter *rateLimiter
	// Analytics limiter: 100 req per 5 min per USER (not IP), shared across every
	// /api/analytics/* route. Each new backend aggregation is a real DB query, not
	// a free cache read, so this is a hard per-account ceiling on top of (not
	// instead of) the frontend's own refresh cooldown: it holds even against extra
	// tabs, another device, or a direct API call with a stolen/valid JWT. One page
	// mount fires 4 parallel requests (doubled to 8 by React Strict Mode in dev),
	// so 100 leaves headroom for a dozen-plus reloads/range-switches in a 5 min
	// window without ever being a realistic ceiling for a human clicking around,
	// while still being nowhere near what a scripted scrape/DoS attempt would want.
	analyticsLimiter   *rateLimiter
	credentialsLimiter *rateLimiter
	// Recovery-kit blob reads: the brute-force surface for a stolen session
	recoveryLimiter *rateLimiter
	// Bug-report limiters: per-IP and per-user, 10 reports per hour each
	bugIPLimiter   *rateLimiter
	bugUserLimiter *rateLimiter
	// Anonymous feedback: 5 per IP per hour and 200 per day across everyone
	bugAnonIPLimiter     *rateLimiter
	bugAnonGlobalLimiter *rateLimiter

	// sseTickets holds the short-lived, single-use tickets that authenticate
	// an /api/events stream, so the access token never rides in a URL.
	sseTickets *sseTicketStore

	// tokenVersions enforces JWT revocation by checking each access token's
	// version against the user's current token_version (bumped on password
	// reset and admin role change).
	tokenVersions *tokenVersionCache
	// revokedSessions rejects access tokens of sessions signed out from
	// another device until those tokens expire.
	revokedSessions *revokedSessions
	// sessionLive confirms a session still has refresh tokens, so revocation
	// survives a restart.
	sessionLive *sessionLiveCache
	// newDeviceMailer, when set, replaces the Resend email for new-device
	// alerts (integration tests capture the alerts through it).
	newDeviceMailer func(to, device, location string, when time.Time, baseURL string) error

	// Global adapter cache for anonymous sends (uses global platform tokens)
	globalAdapterMu    sync.RWMutex
	globalAdapterCache map[string]adapters.PlatformAdapter

	// WebSocket transfer hub for real-time device-to-device transfer
	transferHub *transferHub

	// Desktop OAuth: temporary token store for poll-based auth flow
	bgWG sync.WaitGroup
	// notifySem bounds concurrent admin-change notification sends.
	notifySem chan struct{}

	desktopSessionsMu sync.Mutex
	desktopSessions   map[string]*desktopOAuthResult

	// syncCh is signaled by upload handlers when a new chunk is staged.
	// The sync worker wakes immediately instead of waiting for the next poll.
	syncCh chan struct{}

	// deletionCh is signaled by delete handlers when chunk refs are queued into
	// pending_deletions. The deletion worker drains the queue immediately instead
	// of waiting up to its (now idle-backed-off) periodic poll.
	deletionCh chan struct{}

	// devMode disables all per-route rate limiting when DEV_MODE=true.
	devMode bool

	// maintenanceMode, when set, makes the top-level maintenanceGate wrapper
	// (main.go) reject mutating requests with 503. Toggled at runtime via
	// POST /api/internal/maintenance (X-Maintenance-Secret header, checked
	// against cfg.MaintenanceSecret) — used by scripts/neon-rotate.sh to
	// freeze writes for the dump→cutover window. See docs/DB_SCALING_100_PROJECTS.md §6.1.
	maintenanceMode atomic.Bool

	// pushLimiter throttles the sync worker's per-platform push volume to stay
	// under a platform's rate cap (e.g. GitHub's ~7GB/hour), so a large upload
	// can't blow the budget and get the whole account throttled/blocked.
	pushLimiter *pushLimiter
}

// defaultPushLimits caps bytes pushed per platform per hour. GitHub enforces a
// ~7GB/hour push rate; other platforms are unlimited here (absent = no cap).
func defaultPushLimits() map[string]int64 {
	const gb = int64(1) << 30
	return map[string]int64{
		types.PlatformGitHub: 7 * gb,
	}
}

type desktopOAuthResult struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	Requires2FA  bool      `json:"requires_2fa,omitempty"`
	TempToken    string    `json:"temp_token,omitempty"`
	Error        string    `json:"error,omitempty"`
	CreatedAt    time.Time `json:"-"`
	Challenge    string    `json:"-"`
	Approved     bool      `json:"-"`
	ApprovalTok  string    `json:"-"`
}

// NewServer creates a new API server.
func NewServer(db *index.DB, cfg *config.Config, progress *pipeline.ProgressEmitter, masterKey []byte) *Server {
	s := &Server{
		db:                    db,
		cfg:                   cfg,
		progress:              progress,
		masterKey:             masterKey,
		allowedOrigins:        AllowedOrigins(),
		adapterCache:          make(map[string]map[string]adapters.PlatformAdapter),
		adapterOwn:            make(map[string]map[string]bool),
		poolCache:             make(map[string]map[string]*reppool.Manager),
		adapterCacheExpiry:    make(map[string]time.Time),
		adapterErrors:         make(map[string]map[string]string),
		pushLimiter:           newPushLimiter(defaultPushLimits(), time.Hour),
		authLimiter:           newRateLimiter(5, 5*time.Minute),
		appSignupLimiter:      newRateLimiter(appSignupsPerDay, 24*time.Hour),
		stepUp:                newStepUpState(),
		loginFailLimiter:      newRateLimiter(3, 15*time.Minute),
		emailSendLimiter:      newRateLimiter(3, 15*time.Minute),
		userLimiter:           newRateLimiter(600, time.Minute),
		shareLimiter:          newRateLimiter(30, time.Minute),
		shareChunkLimiter:     newRateLimiter(600, time.Minute),
		releases:              newReleaseCache(),
		pushHostOK:            isPushServiceEndpoint,
		pushHTTP:              newPushHTTPClient(),
		filesAdded:            newFilesAddedBatcher(filesAddedWindow),
		linkViewNotice:        newRateLimiter(1, 10*time.Minute),
		keyLookupLimiter:      newRateLimiter(keyLookupLimit, keyLookupWindow),
		inviteLimiter:         newRateLimiter(inviteLimit, inviteWindow),
		twoFAIPLimiter:        newRateLimiter(10, 5*time.Minute),
		twoFAUserLimiter:      newRateLimiter(5, 5*time.Minute),
		sendLimiter:           newRateLimiter(5, time.Hour),
		padLimiter:            newRateLimiter(10, time.Hour),
		transferJoinLimiter:   newRateLimiter(5, 10*time.Minute),
		transferCreateLimiter: newRateLimiter(20, 10*time.Minute),
		desktopPollLimiter:    newRateLimiter(30, time.Minute),
		analyticsLimiter:      newRateLimiter(100, 5*time.Minute),
		credentialsLimiter:    newRateLimiter(20, 10*time.Minute),
		recoveryLimiter:       newRateLimiter(10, 10*time.Minute),
		bugIPLimiter:          newRateLimiter(10, time.Hour),
		bugUserLimiter:        newRateLimiter(10, time.Hour),
		bugAnonIPLimiter:      newRateLimiter(5, time.Hour),
		bugAnonGlobalLimiter:  newRateLimiter(200, 24*time.Hour),
		notifySem:             make(chan struct{}, 4),
		globalAdapterCache:    make(map[string]adapters.PlatformAdapter),
		transferHub:           newTransferHub(),
		desktopSessions:       make(map[string]*desktopOAuthResult),
		sseTickets:            newSSETicketStore(),
		syncCh:                make(chan struct{}, 1),
		deletionCh:            make(chan struct{}, 1),
		devMode:               os.Getenv("DEV_MODE") == "true",
		revokedSessions:       newRevokedSessions(),
	}
	// Back JWT revocation with a 30s-TTL cache over the user's token_version.
	// The TTL bounds how long a revoked-but-cached token can linger on paths
	// other than the ones that invalidate explicitly (reset / role change).
	s.tokenVersions = newTokenVersionCache(30*time.Second, func(ctx context.Context, userID string) (int, error) {
		u, err := s.db.GetUserByID(ctx, userID)
		if err != nil {
			return 0, err
		}
		return u.TokenVersion, nil
	})
	s.sessionLive = newSessionLiveCache(30*time.Second, func(ctx context.Context, userID, sessionID string) (bool, error) {
		if _, err := uuid.Parse(sessionID); err != nil {
			return false, nil
		}
		return s.db.SessionExists(ctx, userID, sessionID)
	})
	s.geo = openGeoIP(cfg.GeoIPDB)
	s.netGuard = newNetGuard(cfg)
	return s
}

// openGeoIP loads the location database. Without it sign-ins still work and
// only the admin console's location columns stay empty.
func openGeoIP(path string) *geoip.DB {
	if path == "" {
		return nil
	}
	db, err := geoip.Open(path)
	if err != nil {
		log.Printf("geoip: %v (locations disabled)", err)
		return nil
	}
	return db
}

// signalDeletion nudges the deletion worker to drain pending_deletions now instead
// of waiting for its periodic poll. Non-blocking: a full buffer means a drain is
// already pending, so dropping the extra signal is correct.
func (s *Server) signalDeletion() {
	select {
	case s.deletionCh <- struct{}{}:
	default:
	}
}

// adapterRetryTTL is how long an adapter map built with ≥1 creation failure is
// cached before the failed tokens are retried.
const adapterRetryTTL = 60 * time.Second

// failedAdapter marks a token whose adapter could not be built, carrying why.
type failedAdapter struct {
	adapters.PlatformAdapter
	reason string
}

// getUserAdapters returns all adapters for a user (own tokens + global tokens).
// Results are cached per userID. A map built with ≥1 failed adapter (e.g. the
// platform is unreachable from this server) is still cached, the working
// adapters stay usable, but only for adapterRetryTTL, so failures aren't
// negative-cached until process restart.
func (s *Server) getUserAdapters(ctx context.Context, userID string) (map[string]adapters.PlatformAdapter, error) {
	s.adapterMu.RLock()
	if cached, ok := s.adapterCache[userID]; ok {
		expiry, hasExpiry := s.adapterCacheExpiry[userID]
		if !hasExpiry || time.Now().Before(expiry) {
			s.adapterMu.RUnlock()
			return cached, nil
		}
	}
	s.adapterMu.RUnlock()

	// Load tokens from DB (user's own + global)
	tokens, err := s.db.GetPlatformTokens(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("get platform tokens: %w", err)
	}

	userAdapters := make(map[string]adapters.PlatformAdapter)
	own := make(map[string]bool)
	failures := make(map[string]string) // platform → short reason

	// Each adapter checks its token with the platform, so build them in
	// parallel: a cold load costs the slowest platform, not the sum. Results
	// merge in token order, as the sequential loop did.
	built := make([]adapters.PlatformAdapter, len(tokens))
	var wg sync.WaitGroup
	for i, tok := range tokens {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Derive KEK for the token owner (not the current user, since global tokens belong to their creator)
			kek, err := crypto.DeriveUserKEK(s.masterKey, tok.UserID)
			if err != nil {
				log.Printf("warn: derive KEK for token %s: %v", logSafe(tok.ID), err) // #nosec G706 -- control chars stripped via logSafe
				return
			}
			plaintext, err := crypto.DecryptToken(kek, tok.TokenEncrypted, tok.TokenNonce)
			if err != nil {
				log.Printf("warn: decrypt token %s: %v", logSafe(tok.ID), err) // #nosec G706 -- control chars stripped via logSafe
				return
			}
			adapter, err := createAdapter(tok.Platform, plaintext)
			if err != nil {
				log.Printf("warn: create adapter for %s/%s: %v", logSafe(tok.Platform), logSafe(tok.Username), err) // #nosec G706 -- control chars stripped via logSafe
				built[i] = failedAdapter{reason: shortAdapterError(err)}
				return
			}
			built[i] = adapter
		}()
	}
	wg.Wait()

	for i, tok := range tokens {
		adapter := built[i]
		if adapter == nil {
			continue
		}
		if f, ok := adapter.(failedAdapter); ok {
			failures[tok.Platform] = f.reason
			continue
		}
		username := getAdapterUsername(adapter)
		key := tok.Platform + ":" + username
		userAdapters[key] = adapter
		if tok.UserID == userID && !tok.IsGlobal {
			own[key] = true
		}
	}

	s.adapterMu.Lock()
	s.adapterCache[userID] = userAdapters
	s.adapterOwn[userID] = own
	if len(failures) > 0 {
		s.adapterCacheExpiry[userID] = time.Now().Add(adapterRetryTTL)
		s.adapterErrors[userID] = failures
	} else {
		delete(s.adapterCacheExpiry, userID)
		delete(s.adapterErrors, userID)
	}
	// Pools are derived from the adapter map. Drop them so they rebuild from
	// this fresh map (a retried adapter that now works must get a pool too).
	delete(s.poolCache, userID)
	s.adapterMu.Unlock()

	return userAdapters, nil
}

// adapterError returns the recorded reason an adapter failed to build for
// user+platform, or "" if none is recorded.
func (s *Server) adapterError(userID, platform string) string {
	s.adapterMu.RLock()
	defer s.adapterMu.RUnlock()
	return s.adapterErrors[userID][platform]
}

// adapterErrorsFor returns a copy of the recorded adapter-construction
// failures for a user (platform → short reason), or nil if none.
func (s *Server) adapterErrorsFor(userID string) map[string]string {
	s.adapterMu.RLock()
	defer s.adapterMu.RUnlock()
	errs := s.adapterErrors[userID]
	if len(errs) == 0 {
		return nil
	}
	out := make(map[string]string, len(errs))
	for platform, reason := range errs {
		out[platform] = reason
	}
	return out
}

// shortAdapterError classifies an adapter-construction failure into a short,
// token-free reason safe to surface to clients. Never return err.Error()
// verbatim: transport errors embed the full request URL, which for Telegram
// contains the bot token.
func shortAdapterError(err error) string {
	var netErr net.Error
	msg := err.Error()
	switch {
	case strings.Contains(msg, "no such host"):
		return "unreachable: DNS lookup failed"
	case strings.Contains(msg, "connection refused"):
		return "unreachable: connection refused"
	case strings.Contains(msg, "TLS handshake timeout"):
		return "unreachable: TLS handshake timeout"
	case strings.Contains(msg, "connection reset"):
		return "unreachable: connection reset"
	case strings.Contains(msg, "context deadline exceeded"),
		errors.As(err, &netErr) && netErr.Timeout():
		return "unreachable: connection timed out"
	case strings.Contains(msg, "401"), strings.Contains(msg, "Unauthorized"):
		return "authentication failed (token may be revoked)"
	}
	return "connection failed"
}

// getUserPools returns repo pool managers for a user's adapters.
func (s *Server) getUserPools(ctx context.Context, userID string) (map[string]*reppool.Manager, error) {
	s.adapterMu.RLock()
	if cached, ok := s.poolCache[userID]; ok {
		s.adapterMu.RUnlock()
		return cached, nil
	}
	s.adapterMu.RUnlock()

	userAdapters, err := s.getUserAdapters(ctx, userID)
	if err != nil {
		return nil, err
	}

	pools := make(map[string]*reppool.Manager)
	for key, adapter := range userAdapters {
		parts := strings.SplitN(key, ":", 2)
		platform := parts[0]
		account := parts[1]

		threshold := s.cfg.Thresholds[platform]
		if threshold == 0 {
			threshold = config.DefaultConfig().Thresholds[platform]
		}

		pools[key] = reppool.NewManager(s.db, adapter, userID, account, threshold)
	}

	s.adapterMu.Lock()
	s.poolCache[userID] = pools
	s.adapterMu.Unlock()

	return pools, nil
}

// invalidateUserCache clears the adapter/pool cache for a user (on connect/disconnect).
func (s *Server) invalidateUserCache(userID string) {
	s.adapterMu.Lock()
	delete(s.adapterCache, userID)
	delete(s.poolCache, userID)
	delete(s.adapterCacheExpiry, userID)
	delete(s.adapterErrors, userID)
	s.adapterMu.Unlock()
}

// selectAdapter picks an adapter for a user, optionally filtering by platform.
func (s *Server) selectAdapter(ctx context.Context, userID, targetPlatform string) (string, adapters.PlatformAdapter, *reppool.Manager, error) {
	userAdapters, err := s.getUserAdapters(ctx, userID)
	if err != nil {
		return "", nil, nil, err
	}
	pools, err := s.getUserPools(ctx, userID)
	if err != nil {
		return "", nil, nil, err
	}

	if len(userAdapters) == 0 {
		return "", nil, nil, fmt.Errorf("no platform connected")
	}

	// Candidate keys are sorted so the choice is deterministic even among
	// multiple accounts on the same platform (map iteration order is random).
	keys := make([]string, 0, len(userAdapters))
	for key := range userAdapters {
		if _, ok := pools[key]; ok {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)

	// The user's own accounts come first, so an upload only lands on the
	// shared pool (and its cap) when they haven't connected that storage.
	var own, shared []string
	for _, key := range keys {
		if s.isOwnAdapterKey(userID, key) {
			own = append(own, key)
		} else {
			shared = append(shared, key)
		}
	}

	for _, group := range [][]string{own, shared} {
		if targetPlatform != "" {
			for _, key := range group {
				if strings.HasPrefix(key, targetPlatform+":") {
					return key, userAdapters[key], pools[key], nil
				}
			}
			continue
		}
		// No explicit platform: pick by fixed preference order instead of
		// random map iteration. Telegram first. It is the primary storage
		// backend (effectively unlimited capacity); git platforms are fallbacks.
		if key := preferredAdapterKey(group); key != "" {
			return key, userAdapters[key], pools[key], nil
		}
	}
	if targetPlatform != "" {
		return "", nil, nil, fmt.Errorf("no %s account connected", targetPlatform)
	}
	return "", nil, nil, fmt.Errorf("no platform connected")
}

// adapterPreferenceOrder is the product decision for "Auto" uploads: Telegram
// is the primary storage backend (no capacity ceiling), then github, gitlab,
// huggingface (HF last: its free tier is a 100 GB per-ACCOUNT cap).
var adapterPreferenceOrder = types.AllPlatforms

// preferredAdapterKey picks the first key (from a pre-sorted "platform:account"
// list) whose platform appears earliest in adapterPreferenceOrder. Keys for
// unknown platforms are considered last, in sorted order. Returns "" when keys
// is empty.
func preferredAdapterKey(keys []string) string {
	for _, platform := range adapterPreferenceOrder {
		for _, key := range keys {
			if strings.HasPrefix(key, platform+":") {
				return key
			}
		}
	}
	// Unknown platform keys (future adapters): fall back to the first sorted key.
	if len(keys) > 0 {
		return keys[0]
	}
	return ""
}

// isOwnAdapterKey reports whether a cached adapter key is one of the user's own
// connected accounts rather than the shared pool.
func (s *Server) isOwnAdapterKey(userID, key string) bool {
	s.adapterMu.RLock()
	defer s.adapterMu.RUnlock()
	return s.adapterOwn[userID][key]
}

// uploadQuota is the storage cap for an upload that lands on the user's own
// account (own) or on the shared pool, and whether it counts only shared-pool
// files. An admin-set quota always applies to everything; own storage is
// otherwise unlimited; the shared cap counts only what sits on the shared pool,
// so files on the user's own accounts never use it up. Admins run the shared
// pool on their own tokens, so it is not capped for them, as the transfer
// allowance isn't.
func (s *Server) uploadQuota(ctx context.Context, userID string, own bool) (quota int64, sharedOnly bool) {
	user, err := s.db.GetUserByID(ctx, userID)
	if err != nil {
		return sharedStorageQuotaBytes(), true
	}
	if user.StorageQuota != nil {
		return *user.StorageQuota, false
	}
	if own || user.Role == types.RoleAdmin {
		return 0, false
	}
	return sharedStorageQuotaBytes(), true
}

// resolveAdapterForUser finds the right adapter for a platform:account key.
func (s *Server) resolveAdapterForUser(ctx context.Context, userID, platform, account string) adapters.PlatformAdapter {
	userAdapters, err := s.getUserAdapters(ctx, userID)
	if err != nil {
		return nil
	}

	// Try exact match
	if account != "" {
		if a, ok := userAdapters[platform+":"+account]; ok {
			return a
		}
	}
	// Fallback: any adapter for that platform
	for key, a := range userAdapters {
		if strings.HasPrefix(key, platform+":") {
			return a
		}
	}
	return nil
}

// sharedStorageQuotaBytes caps a user who is riding somebody else's global
// token. Storage on your OWN connected account stays unlimited, because it
// costs us nothing: it is your account and your quota with the platform. The
// shared pool is different. It runs on an admin's personal token, so every
// byte a user stores there is a byte charged against a real person's real
// account, and an unbounded free tier on someone else's credentials is a bill
// waiting to happen.
//
// 1 GiB is enough to try the product properly, and connecting your own storage
// removes the cap entirely, which is exactly the behaviour we want to
// encourage.
const defaultSharedStorageQuotaBytes = int64(1) << 30

// sharedStorageQuotaBytes is the shared-pool cap, ZCRYPT_SHARED_QUOTA_BYTES
// when set to a positive integer.
func sharedStorageQuotaBytes() int64 {
	return config.EnvPositiveInt64("ZCRYPT_SHARED_QUOTA_BYTES", defaultSharedStorageQuotaBytes)
}

// getEffectiveQuota returns the effective storage quota in bytes for a user,
// where 0 means unlimited. A failed lookup falls back to the shared cap, never
// to unlimited.
func (s *Server) getEffectiveQuota(ctx context.Context, userID string) int64 {
	user, err := s.db.GetUserByID(ctx, userID)
	if err != nil {
		return sharedStorageQuotaBytes()
	}
	if user.StorageQuota != nil {
		return *user.StorageQuota
	}
	hasPersonal, err := s.db.UserHasPersonalTokens(ctx, userID)
	if err != nil {
		return sharedStorageQuotaBytes()
	}
	return effectiveQuota(nil, user.Role, hasPersonal)
}

// effectiveQuota is the storage quota shown to a user, 0 = unlimited:
//  1. an admin-set quota always wins, including 0;
//  2. own storage connected, or an admin (who runs the shared pool), is unlimited;
//  3. everyone else gets the shared cap.
func effectiveQuota(override *int64, role types.Role, hasPersonal bool) int64 {
	if override != nil {
		return *override
	}
	if hasPersonal || role == types.RoleAdmin {
		return 0
	}
	return sharedStorageQuotaBytes()
}

// getGlobalAdapters returns adapters created from global platform tokens (for anonymous send).
func (s *Server) getGlobalAdapters(ctx context.Context) (map[string]adapters.PlatformAdapter, error) {
	s.globalAdapterMu.RLock()
	if len(s.globalAdapterCache) > 0 {
		cached := s.globalAdapterCache
		s.globalAdapterMu.RUnlock()
		return cached, nil
	}
	s.globalAdapterMu.RUnlock()

	tokens, err := s.db.GetGlobalPlatformTokens(ctx)
	if err != nil {
		return nil, fmt.Errorf("get global platform tokens: %w", err)
	}

	result := make(map[string]adapters.PlatformAdapter)
	for _, tok := range tokens {
		kek, err := crypto.DeriveUserKEK(s.masterKey, tok.UserID)
		if err != nil {
			log.Printf("warn: derive KEK for global token %s: %v", tok.ID, err)
			continue
		}
		plaintext, err := crypto.DecryptToken(kek, tok.TokenEncrypted, tok.TokenNonce)
		if err != nil {
			log.Printf("warn: decrypt global token %s: %v", tok.ID, err)
			continue
		}
		adapter, err := createAdapter(tok.Platform, plaintext)
		if err != nil {
			log.Printf("warn: create global adapter for %s/%s: %v", tok.Platform, tok.Username, err)
			continue
		}
		username := getAdapterUsername(adapter)
		key := tok.Platform + ":" + username
		result[key] = adapter
	}

	s.globalAdapterMu.Lock()
	s.globalAdapterCache = result
	s.globalAdapterMu.Unlock()

	return result, nil
}

// selectGlobalAdapter picks the global adapter for a Send. The admin's
// send_platform setting ("auto" or unset = any) narrows it to one platform; when
// that platform has no connected global adapter it fails rather than silently
// storing elsewhere. Selection is deterministic (first key in sorted order) so
// the admin view shows exactly where the next Send lands.
func (s *Server) selectGlobalAdapter(ctx context.Context) (string, adapters.PlatformAdapter, error) {
	adaptersMap, err := s.getGlobalAdapters(ctx)
	if err != nil {
		return "", nil, err
	}
	if len(adaptersMap) == 0 {
		return "", nil, fmt.Errorf("no global platform tokens configured")
	}
	want := ""
	if v, serr := s.db.GetSystemSetting(ctx, sendPlatformSetting); serr == nil && v != "auto" {
		want = v
	}
	keys := make([]string, 0, len(adaptersMap))
	for key := range adaptersMap {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if want == "" || strings.HasPrefix(key, want+":") {
			return key, adaptersMap[key], nil
		}
	}
	return "", nil, fmt.Errorf("no global adapter for the configured send platform %q", want)
}

// resolveGlobalAdapter returns the global adapter matching a specific
// platform:account key: the account a chunk was actually uploaded with. Picking
// a random global adapter on download/cleanup can land on a different account
// whose token can't see the chunk's private repo, causing intermittent
// "Repository not found" 404s. Falls back to any adapter for the same platform.
func (s *Server) resolveGlobalAdapter(ctx context.Context, platform, account string) (adapters.PlatformAdapter, error) {
	adaptersMap, err := s.getGlobalAdapters(ctx)
	if err != nil {
		return nil, err
	}
	if account != "" {
		if a, ok := adaptersMap[platform+":"+account]; ok {
			return a, nil
		}
	}
	for key, a := range adaptersMap {
		if strings.HasPrefix(key, platform+":") {
			return a, nil
		}
	}
	return nil, fmt.Errorf("no global adapter for %s:%s", platform, account)
}

// invalidateGlobalAdapterCache clears the global adapter cache.
func (s *Server) invalidateGlobalAdapterCache() {
	s.globalAdapterMu.Lock()
	s.globalAdapterCache = make(map[string]adapters.PlatformAdapter)
	s.globalAdapterMu.Unlock()
}

// SendRateLimitMiddleware applies IP-based rate limiting for anonymous send endpoints.
func (s *Server) SendRateLimitMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ip := s.clientIP(r)
		if !s.devMode && !s.sendLimiter.allow(ip) {
			http.Error(w, `{"error":"too many send requests, try again later"}`, http.StatusTooManyRequests)
			return
		}
		next.ServeHTTP(w, r)
	}
}

func (s *Server) PadRateLimitMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ip := s.clientIP(r)
		if !s.devMode && !s.padLimiter.allow(ip) {
			http.Error(w, `{"error":"too many pad requests, try again later"}`, http.StatusTooManyRequests)
			return
		}
		next.ServeHTTP(w, r)
	}
}

// createAdapter creates a PlatformAdapter for a given platform and token.
func createAdapter(platform, token string) (adapters.PlatformAdapter, error) {
	switch platform {
	case types.PlatformGitHub:
		return adapters.NewGithubAdapter(token)
	case types.PlatformGitLab:
		return adapters.NewGitlabAdapter(token)
	case types.PlatformHuggingFace:
		return adapters.NewHuggingFaceAdapter(token)
	case types.PlatformTelegram:
		return adapters.NewTelegramAdapter(token)
	case types.PlatformMock:
		// Load-testing sandbox only (docker-compose.loadtest.yml). Never
		// reachable unless the operator explicitly opts in, so this can
		// never appear in a real deployment by accident.
		if os.Getenv("ZCRYPT_ENABLE_MOCK_ADAPTER") != "true" {
			return nil, fmt.Errorf("unsupported platform: %s", platform)
		}
		return adapters.NewMockAdapter(token)
	default:
		return nil, fmt.Errorf("unsupported platform: %s", platform)
	}
}

// RegisterRoutes wires every HTTP route onto mux. Both main.go and the
// integration test harness call this, so tests exercise the exact production
// route table. There is no second, drifting copy to keep in sync.
func (s *Server) RegisterRoutes(mux *http.ServeMux) {
	// maxJSON wraps a handler with a 1MB request body limit for JSON endpoints.
	maxJSON := func(h http.HandlerFunc) http.HandlerFunc {
		return MaxBodyMiddleware(1<<20, h)
	}

	// Public auth routes
	mux.HandleFunc("POST /api/auth/register", maxJSON(s.HandleRegister))
	mux.HandleFunc("POST /api/auth/login", maxJSON(s.HandleLogin))
	mux.HandleFunc("POST /api/auth/refresh", maxJSON(s.HandleRefreshToken))
	mux.HandleFunc("POST /api/auth/forgot-password", maxJSON(s.HandleForgotPassword))
	mux.HandleFunc("POST /api/auth/reset-password", maxJSON(s.HandleResetPassword))
	mux.HandleFunc("POST /api/auth/verify-email", maxJSON(s.HandleVerifyEmail))
	mux.HandleFunc("POST /api/auth/resend-verification", maxJSON(s.HandleResendVerification))
	mux.HandleFunc("POST /api/auth/2fa/verify", maxJSON(s.Handle2FAVerify))
	mux.HandleFunc("POST /api/auth/magic-link", maxJSON(s.HandleMagicLinkRequest))
	mux.HandleFunc("POST /api/auth/magic-link/verify", maxJSON(s.HandleMagicLinkVerify))

	// OAuth routes (public, redirect-based)
	mux.HandleFunc("GET /api/auth/oauth/config", s.HandleOAuthConfig)
	mux.HandleFunc("GET /api/auth/oauth/{provider}", s.HandleOAuthStart)
	mux.HandleFunc("GET /api/auth/oauth/{provider}/callback", s.HandleOAuthCallback)
	mux.HandleFunc("GET /api/auth/oauth/desktop-poll", s.HandleDesktopOAuthPoll)
	mux.HandleFunc("POST /api/auth/oauth/desktop-approve", maxJSON(s.HandleDesktopOAuthApprove))

	// Protected auth routes
	mux.HandleFunc("POST /api/auth/logout", maxJSON(s.OptionalAuthMiddleware(s.HandleLogout)))
	mux.HandleFunc("POST /api/auth/2fa/setup", maxJSON(s.AuthMiddleware(s.Handle2FASetup)))
	mux.HandleFunc("POST /api/auth/2fa/enable", maxJSON(s.AuthMiddleware(s.Handle2FAEnable)))
	mux.HandleFunc("POST /api/auth/2fa/disable", maxJSON(s.AuthMiddleware(s.Handle2FADisable)))
	mux.HandleFunc("POST /api/auth/2fa/backup-codes", maxJSON(s.AuthMiddleware(s.Handle2FARegenerateBackupCodes)))
	mux.HandleFunc("GET /api/auth/me", s.AuthMiddleware(s.HandleGetMe))
	mux.HandleFunc("DELETE /api/auth/me", maxJSON(s.AuthMiddleware(s.HandleDeleteAccount)))
	mux.HandleFunc("POST /api/auth/me/deletion/cancel", maxJSON(s.AuthMiddleware(s.HandleCancelAccountDeletion)))
	mux.HandleFunc("GET /api/auth/me/export", s.AuthMiddleware(s.HandleExportAccount))
	mux.HandleFunc("GET /api/auth/sessions", s.AuthMiddleware(s.HandleListSessions))
	mux.HandleFunc("GET /api/push/key", s.AuthMiddleware(s.HandlePushKey))
	mux.HandleFunc("POST /api/push/subscribe", maxJSON(s.AuthMiddleware(s.HandlePushSubscribe)))
	mux.HandleFunc("POST /api/push/unsubscribe", maxJSON(s.AuthMiddleware(s.HandlePushUnsubscribe)))
	mux.HandleFunc("POST /api/auth/sessions/revoke-others", maxJSON(s.AuthMiddleware(s.HandleRevokeOtherSessions)))
	mux.HandleFunc("POST /api/auth/sessions/background", maxJSON(s.AuthMiddleware(s.HandleBackgroundSession)))
	mux.HandleFunc("DELETE /api/auth/sessions/{id}", maxJSON(s.AuthMiddleware(uuidPathParams(s.HandleRevokeSession, "id"))))
	mux.HandleFunc("PATCH /api/auth/profile", maxJSON(s.AuthMiddleware(s.HandleUpdateProfile)))
	mux.HandleFunc("POST /api/auth/change-password", maxJSON(s.AuthMiddleware(s.HandleChangePassword)))
	mux.HandleFunc("GET /api/auth/activity", s.AuthMiddleware(s.HandleUserActivity))
	mux.HandleFunc("GET /api/auth/linked-accounts", s.AuthMiddleware(s.HandleLinkedAccounts))
	mux.HandleFunc("DELETE /api/auth/linked-accounts/{provider}", maxJSON(s.AuthMiddleware(s.HandleUnlinkAccount)))

	// Protected data routes (all require auth)
	mux.HandleFunc("GET /api/files", s.AuthMiddleware(s.HandleListFiles))
	mux.HandleFunc("DELETE /api/files/{id}", maxJSON(s.AuthMiddleware(uuidPathParams(s.HandleDeleteFile, "id"))))
	mux.HandleFunc("POST /api/files/bulk-delete", maxJSON(s.AuthMiddleware(s.HandleBulkDeleteFiles)))
	mux.HandleFunc("POST /api/files/bulk-purge", maxJSON(s.AuthMiddleware(s.HandleBulkPurgeFiles)))
	mux.HandleFunc("POST /api/files/bulk-restore", maxJSON(s.AuthMiddleware(s.HandleBulkRestoreFiles)))
	mux.HandleFunc("GET /api/platforms/status", s.AuthMiddleware(s.HandlePlatformStatus))
	mux.HandleFunc("POST /api/platforms/connect", maxJSON(s.AuthMiddleware(s.HandleConnectPlatform)))
	mux.HandleFunc("POST /api/platforms/telegram/probe", maxJSON(s.AuthMiddleware(s.HandleTelegramProbe)))
	mux.HandleFunc("DELETE /api/platforms/disconnect", maxJSON(s.AuthMiddleware(s.HandleDisconnectPlatform)))
	mux.HandleFunc("GET /api/platforms/credentials", s.AuthMiddleware(s.HandlePlatformCredentials))
	mux.HandleFunc("PUT /api/platforms/tokens/{id}/scope", maxJSON(s.AuthMiddleware(uuidPathParams(s.HandleToggleTokenScope, "id"))))
	mux.HandleFunc("GET /api/repos", s.AuthMiddleware(s.HandleListRepos))
	mux.HandleFunc("POST /api/repos/register", maxJSON(s.AuthMiddleware(s.HandleRegisterRepo)))
	mux.HandleFunc("POST /api/repos/{id}/deactivate", maxJSON(s.AuthMiddleware(s.HandleDeactivateRepo)))
	mux.HandleFunc("GET /api/config", s.AuthMiddleware(s.HandleGetConfig))
	mux.HandleFunc("PUT /api/config", maxJSON(s.AdminMiddleware(s.HandleUpdateConfig)))
	mux.HandleFunc("POST /api/sse/ticket", s.AuthMiddleware(s.HandleSSETicket))
	mux.HandleFunc("GET /api/events", s.HandleSSE) // SSE auth via single-use ticket
	mux.HandleFunc("GET /api/quota", s.AuthMiddleware(s.HandleGetQuota))
	mux.HandleFunc("POST /api/onboarding/complete", maxJSON(s.AuthMiddleware(s.HandleMarkOnboarded)))

	// Insights/analytics: backend-aggregated (not full-file-list-to-client) so
	// KPIs stay cheap at any vault size. Rate-limited per user on top of auth
	// (see AnalyticsRateLimitMiddleware) since each hit is a real DB aggregation.
	mux.HandleFunc("GET /api/analytics/summary", s.AuthMiddleware(s.AnalyticsRateLimitMiddleware(s.HandleAnalyticsSummary)))
	mux.HandleFunc("GET /api/analytics/timeseries", s.AuthMiddleware(s.AnalyticsRateLimitMiddleware(s.HandleAnalyticsTimeseries)))
	mux.HandleFunc("GET /api/analytics/storage-growth", s.AuthMiddleware(s.AnalyticsRateLimitMiddleware(s.HandleAnalyticsStorageGrowth)))
	mux.HandleFunc("GET /api/analytics/file-types", s.AuthMiddleware(s.AnalyticsRateLimitMiddleware(s.HandleAnalyticsFileTypes)))

	// Client-side encrypted upload (chunked)
	mux.HandleFunc("POST /api/upload/init", maxJSON(s.AuthMiddleware(s.HandleUploadInit)))
	mux.HandleFunc("PUT /api/upload/{sid}/chunk/{idx}", s.AuthMiddleware(idleStream(s.HandleChunkUpload)))
	mux.HandleFunc("POST /api/upload/{sid}/presign/{idx}", maxJSON(s.AuthMiddleware(s.HandlePresignChunk)))
	mux.HandleFunc("POST /api/upload/{sid}/confirm/{idx}", maxJSON(s.AuthMiddleware(s.HandleConfirmChunk)))
	mux.HandleFunc("POST /api/upload/{sid}/complete", maxJSON(s.AuthMiddleware(s.HandleUploadComplete)))
	mux.HandleFunc("DELETE /api/upload/{sid}", maxJSON(s.AuthMiddleware(s.HandleUploadCancel)))
	mux.HandleFunc("GET /api/upload/{sid}/status", s.AuthMiddleware(s.HandleUploadStatus))
	mux.HandleFunc("GET /api/upload/incomplete", s.AuthMiddleware(s.HandleListIncompleteUploads))

	// Client-side decrypted download (chunked)
	mux.HandleFunc("GET /api/files/{id}/meta", s.AuthMiddleware(uuidPathParams(s.HandleGetFileMeta, "id")))
	mux.HandleFunc("POST /api/files/meta", maxJSON(s.AuthMiddleware(s.HandleBatchFileMeta)))
	mux.HandleFunc("GET /api/files/{id}/chunks/{idx}", s.AuthMiddleware(uuidPathParams(idleStream(s.HandleGetChunk), "id")))
	mux.HandleFunc("GET /api/files/{id}/chunks/{idx}/link", s.AuthMiddleware(uuidPathParams(s.HandleGetChunkLink, "id")))
	mux.HandleFunc("GET /api/files/{id}/locators", s.AuthMiddleware(uuidPathParams(s.HandleGetFileLocators, "id")))
	mux.HandleFunc("GET /api/changes", s.AuthMiddleware(s.HandleGetChanges))

	// Share management (authenticated)
	mux.HandleFunc("POST /api/shares", maxJSON(s.AuthMiddleware(s.HandleCreateShare)))
	mux.HandleFunc("GET /api/shares", s.AuthMiddleware(s.HandleListShares))
	mux.HandleFunc("DELETE /api/shares/{id}", maxJSON(s.AuthMiddleware(s.HandleRevokeShare)))

	// Installer downloads of the app itself (no auth, rate-limited). One stable
	// URL per platform; records the click, then redirects to the release asset.
	mux.HandleFunc("GET /api/download/{target}", s.ShareRateLimitMiddleware(s.HandleAppDownload))
	mux.HandleFunc("GET /api/downloads/stats", s.ShareRateLimitMiddleware(s.HandleDownloadStats))

	// Public share access (no auth, rate-limited)
	mux.HandleFunc("GET /api/share/{token}", s.ShareRateLimitMiddleware(s.HandleGetShareInfo))
	mux.HandleFunc("GET /api/share/{token}/meta", s.ShareRateLimitMiddleware(s.HandleGetShareFileMeta))
	mux.HandleFunc("GET /api/share/{token}/chunks/{idx}", s.ShareChunkRateLimitMiddleware(idleStream(s.HandleGetShareChunk)))
	mux.HandleFunc("POST /api/share/{token}/complete", maxJSON(s.ShareRateLimitMiddleware(s.HandleCompleteShareDownload)))

	// Folder shares: public link for a whole folder (management is authed;
	// access mirrors the single-file public share above)
	mux.HandleFunc("POST /api/folder-shares", maxJSON(s.AuthMiddleware(s.HandleCreateFolderShare)))
	mux.HandleFunc("GET /api/folder-shares", s.AuthMiddleware(s.HandleListFolderShares))
	mux.HandleFunc("DELETE /api/folder-shares/{id}", maxJSON(s.AuthMiddleware(uuidPathParams(s.HandleRevokeFolderShare, "id"))))
	mux.HandleFunc("GET /api/folder-share/{token}", s.ShareRateLimitMiddleware(s.HandleGetFolderShareInfo))
	mux.HandleFunc("GET /api/folder-share/{token}/files/{fid}/meta", s.ShareRateLimitMiddleware(s.HandleGetFolderShareFileMeta))
	mux.HandleFunc("GET /api/folder-share/{token}/files/{fid}/chunks/{idx}", s.ShareChunkRateLimitMiddleware(idleStream(s.HandleGetFolderShareChunk)))
	mux.HandleFunc("POST /api/folder-share/{token}/files/{fid}/complete", maxJSON(s.ShareRateLimitMiddleware(s.HandleCompleteFolderShareDownload)))

	// Anonymous send (no auth, rate-limited by IP)
	mux.HandleFunc("POST /api/send/init", maxJSON(s.SendRateLimitMiddleware(s.OptionalAuthMiddleware(s.HandleSendInit))))
	mux.HandleFunc("PUT /api/send/{sid}/chunk/{idx}", s.ShareRateLimitMiddleware(idleStream(s.HandleSendChunkUpload)))
	mux.HandleFunc("DELETE /api/send/{sid}", s.ShareRateLimitMiddleware(s.OptionalAuthMiddleware(s.HandleSendCancel)))
	mux.HandleFunc("POST /api/send/{sid}/complete", maxJSON(s.ShareRateLimitMiddleware(s.HandleSendComplete)))
	mux.HandleFunc("GET /api/send/{token}", s.ShareRateLimitMiddleware(s.HandleGetSendInfo))
	mux.HandleFunc("GET /api/send/{token}/meta", s.ShareRateLimitMiddleware(s.HandleGetSendMeta))
	mux.HandleFunc("GET /api/send/{token}/chunks/{idx}", s.ShareRateLimitMiddleware(idleStream(s.HandleGetSendChunk)))

	// Encrypted pads (no auth, rate-limited by IP)
	mux.HandleFunc("POST /api/pad", MaxBodyMiddleware(2<<20, s.PadRateLimitMiddleware(s.HandleCreatePad)))
	mux.HandleFunc("GET /api/pad/{token}", s.ShareRateLimitMiddleware(s.HandleGetPadInfo))
	mux.HandleFunc("GET /api/pad/{token}/content", s.ShareRateLimitMiddleware(s.HandleGetPadContent))

	// Clipboard sync (authenticated)
	mux.HandleFunc("POST /api/clipboard", maxJSON(s.AuthMiddleware(s.HandleClipboardPush)))
	mux.HandleFunc("GET /api/clipboard", s.AuthMiddleware(s.HandleClipboardList))
	mux.HandleFunc("GET /api/clipboard/{id}", s.AuthMiddleware(uuidPathParams(s.HandleClipboardGet, "id")))
	mux.HandleFunc("DELETE /api/clipboard/{id}", maxJSON(s.AuthMiddleware(uuidPathParams(s.HandleClipboardDelete, "id"))))

	// Selective folder sync (authenticated)
	mux.HandleFunc("GET /api/sync/folders", s.AuthMiddleware(s.HandleListSyncFolders))
	mux.HandleFunc("POST /api/sync/folders", maxJSON(s.AuthMiddleware(s.HandleCreateSyncFolder)))
	mux.HandleFunc("PUT /api/sync/folders/{id}", maxJSON(s.AuthMiddleware(uuidPathParams(s.HandleUpdateSyncFolder, "id"))))
	mux.HandleFunc("PUT /api/sync/folders/{id}/stats", maxJSON(s.AuthMiddleware(uuidPathParams(s.HandleUpdateSyncFolderStats, "id"))))
	mux.HandleFunc("DELETE /api/sync/folders/{id}", maxJSON(s.AuthMiddleware(uuidPathParams(s.HandleDeleteSyncFolder, "id"))))

	// Plausible deniability: decoy vault (authenticated)
	mux.HandleFunc("GET /api/decoy", s.AuthMiddleware(s.HandleGetDecoyStatus))
	mux.HandleFunc("POST /api/decoy/setup", maxJSON(s.AuthMiddleware(s.HandleSetupDecoy)))
	mux.HandleFunc("DELETE /api/decoy", maxJSON(s.AuthMiddleware(s.HandleDeleteDecoy)))
	mux.HandleFunc("GET /api/decoy/files", s.AuthMiddleware(s.HandleListDecoyFiles))
	mux.HandleFunc("POST /api/decoy/files", maxJSON(s.AuthMiddleware(s.HandleAddDecoyFile)))
	mux.HandleFunc("DELETE /api/decoy/files/{id}", maxJSON(s.AuthMiddleware(uuidPathParams(s.HandleDeleteDecoyFile, "id"))))
	mux.HandleFunc("PATCH /api/decoy/files/{id}", maxJSON(s.AuthMiddleware(uuidPathParams(s.HandleRenameDecoyFile, "id"))))

	// Dead man's switch (authenticated)
	mux.HandleFunc("GET /api/deadman", s.AuthMiddleware(s.HandleGetDeadManSwitch))
	mux.HandleFunc("POST /api/deadman", maxJSON(s.AuthMiddleware(s.HandleSetupDeadManSwitch)))
	mux.HandleFunc("POST /api/deadman/checkin", maxJSON(s.AuthMiddleware(s.HandleCheckinDeadManSwitch)))
	mux.HandleFunc("DELETE /api/deadman", maxJSON(s.AuthMiddleware(s.HandleDeleteDeadManSwitch)))

	// Expiring vaults (authenticated)
	mux.HandleFunc("GET /api/vaults", s.AuthMiddleware(s.HandleListExpiringVaults))
	mux.HandleFunc("POST /api/vaults", maxJSON(s.AuthMiddleware(s.HandleCreateExpiringVault)))
	mux.HandleFunc("GET /api/vaults/{id}", s.AuthMiddleware(uuidPathParams(s.HandleGetExpiringVault, "id")))
	mux.HandleFunc("DELETE /api/vaults/{id}", maxJSON(s.AuthMiddleware(uuidPathParams(s.HandleDeleteExpiringVault, "id"))))

	// Secure notes (authenticated)
	mux.HandleFunc("GET /api/notes", s.AuthMiddleware(s.HandleListNotes))
	mux.HandleFunc("POST /api/notes", maxJSON(s.AuthMiddleware(s.HandleCreateNote)))
	mux.HandleFunc("GET /api/notes/{id}", s.AuthMiddleware(uuidPathParams(s.HandleGetNote, "id")))
	mux.HandleFunc("PUT /api/notes/{id}", maxJSON(s.AuthMiddleware(uuidPathParams(s.HandleUpdateNote, "id"))))
	mux.HandleFunc("DELETE /api/notes/{id}", maxJSON(s.AuthMiddleware(uuidPathParams(s.HandleDeleteNote, "id"))))

	// Folders + trash (soft-delete) + file moves (authenticated)
	mux.HandleFunc("GET /api/folders", s.AuthMiddleware(s.HandleListFolders))
	mux.HandleFunc("GET /api/folders/tree", s.AuthMiddleware(s.HandleListFolderSubtree))
	mux.HandleFunc("POST /api/folders", maxJSON(s.AuthMiddleware(s.HandleCreateFolder)))
	mux.HandleFunc("PATCH /api/folders/{id}", maxJSON(s.AuthMiddleware(uuidPathParams(s.HandleRenameFolder, "id"))))
	mux.HandleFunc("PATCH /api/folders/{id}/move", maxJSON(s.AuthMiddleware(uuidPathParams(s.HandleMoveFolder, "id"))))
	mux.HandleFunc("PATCH /api/folders/{id}/style", maxJSON(s.AuthMiddleware(uuidPathParams(s.HandleUpdateFolderStyle, "id"))))
	// Folder (un)protect carries one re-wrapped envelope per file in the folder.
	mux.HandleFunc("POST /api/folders/{id}/password", MaxBodyMiddleware(16<<20, s.AuthMiddleware(uuidPathParams(s.HandleSetFolderPassword, "id"))))
	mux.HandleFunc("DELETE /api/folders/{id}/password", MaxBodyMiddleware(16<<20, s.AuthMiddleware(uuidPathParams(s.HandleRemoveFolderPassword, "id"))))
	mux.HandleFunc("DELETE /api/folders/{id}", maxJSON(s.AuthMiddleware(uuidPathParams(s.HandleDeleteFolder, "id"))))
	mux.HandleFunc("GET /api/files/trash", s.AuthMiddleware(s.HandleListTrash))
	mux.HandleFunc("PATCH /api/files/{id}/move", maxJSON(s.AuthMiddleware(uuidPathParams(s.HandleMoveFile, "id"))))
	mux.HandleFunc("PATCH /api/files/{id}/style", maxJSON(s.AuthMiddleware(uuidPathParams(s.HandleUpdateFileStyle, "id"))))
	mux.HandleFunc("PATCH /api/files/{id}/name", maxJSON(s.AuthMiddleware(uuidPathParams(s.HandleSetFileName, "id"))))
	mux.HandleFunc("PUT /api/files/{id}/rekey", maxJSON(s.AuthMiddleware(uuidPathParams(s.HandleRekeyFile, "id"))))
	mux.HandleFunc("PUT /api/files/{id}/thumb", s.AuthMiddleware(uuidPathParams(s.HandleSetFileThumb, "id")))
	mux.HandleFunc("POST /api/files/thumbs", maxJSON(s.AuthMiddleware(s.HandleFileThumbs)))
	mux.HandleFunc("POST /api/files/{id}/retry-sync", maxJSON(s.AuthMiddleware(uuidPathParams(s.HandleRetryFileSync, "id"))))
	mux.HandleFunc("POST /api/files/verify", maxJSON(s.AuthMiddleware(s.HandleVerifyFiles)))
	mux.HandleFunc("POST /api/files/{id}/restore", maxJSON(s.AuthMiddleware(uuidPathParams(s.HandleRestoreFile, "id"))))
	mux.HandleFunc("DELETE /api/files/{id}/purge", maxJSON(s.AuthMiddleware(uuidPathParams(s.HandlePurgeFile, "id"))))

	// File integrity monitor (authenticated)
	mux.HandleFunc("GET /api/integrity", s.AuthMiddleware(s.HandleListIntegritySnapshots))
	mux.HandleFunc("POST /api/integrity", maxJSON(s.AuthMiddleware(s.HandleCreateIntegritySnapshot)))
	mux.HandleFunc("POST /api/integrity/check", maxJSON(s.AuthMiddleware(s.HandleCheckIntegrity)))
	mux.HandleFunc("GET /api/integrity/changes", s.AuthMiddleware(s.HandleGetChangedFiles))

	// Vault snapshots / time travel (authenticated)
	mux.HandleFunc("GET /api/snapshots", s.AuthMiddleware(s.HandleListVaultSnapshots))
	mux.HandleFunc("POST /api/snapshots", maxJSON(s.AuthMiddleware(s.HandleCreateVaultSnapshot)))
	mux.HandleFunc("GET /api/snapshots/{id}", s.AuthMiddleware(uuidPathParams(s.HandleGetVaultSnapshot, "id")))
	mux.HandleFunc("DELETE /api/snapshots/{id}", maxJSON(s.AuthMiddleware(uuidPathParams(s.HandleDeleteVaultSnapshot, "id"))))

	// Shared vaults (authenticated)
	mux.HandleFunc("GET /api/shared-vaults", s.AuthMiddleware(s.HandleListSharedVaults))
	mux.HandleFunc("POST /api/shared-vaults", maxJSON(s.AuthMiddleware(s.HandleCreateSharedVault)))
	mux.HandleFunc("GET /api/shared-vaults/{id}", s.AuthMiddleware(uuidPathParams(s.HandleGetSharedVault, "id")))
	mux.HandleFunc("DELETE /api/shared-vaults/{id}", maxJSON(s.AuthMiddleware(uuidPathParams(s.HandleDeleteSharedVault, "id"))))
	mux.HandleFunc("PATCH /api/shared-vaults/{id}", maxJSON(s.AuthMiddleware(uuidPathParams(s.HandleUpdateSharedVault, "id"))))
	mux.HandleFunc("PATCH /api/shared-vaults/{id}/members/{uid}", maxJSON(s.AuthMiddleware(uuidPathParams(s.HandleUpdateSharedVaultMemberRole, "id", "uid"))))
	mux.HandleFunc("POST /api/shared-vaults/{id}/members", maxJSON(s.AuthMiddleware(uuidPathParams(s.HandleAddSharedVaultMember, "id"))))
	mux.HandleFunc("POST /api/shared-vaults/{id}/members/{uid}/key", maxJSON(s.AuthMiddleware(uuidPathParams(s.HandleCompleteSharedVaultMember, "id", "uid"))))
	mux.HandleFunc("DELETE /api/shared-vaults/{id}/members/{uid}", maxJSON(s.AuthMiddleware(uuidPathParams(s.HandleRemoveSharedVaultMember, "id", "uid"))))
	mux.HandleFunc("POST /api/shared-vaults/{id}/files", maxJSON(s.AuthMiddleware(uuidPathParams(s.HandleAddSharedVaultFile, "id"))))
	mux.HandleFunc("POST /api/shared-vaults/{id}/files/batch", maxJSON(s.AuthMiddleware(uuidPathParams(s.HandleAddSharedVaultFiles, "id"))))
	mux.HandleFunc("DELETE /api/shared-vaults/{id}/files/{fid}", maxJSON(s.AuthMiddleware(uuidPathParams(s.HandleRemoveSharedVaultFile, "id", "fid"))))
	mux.HandleFunc("POST /api/shared-vaults/{id}/rotate", maxJSON(s.AuthMiddleware(uuidPathParams(s.HandleRotateSharedVault, "id"))))

	// Offline pins (authenticated)
	mux.HandleFunc("GET /api/offline", s.AuthMiddleware(s.HandleListOfflinePins))
	mux.HandleFunc("POST /api/offline", maxJSON(s.AuthMiddleware(s.HandlePinOffline)))
	mux.HandleFunc("DELETE /api/offline/{fileId}", maxJSON(s.AuthMiddleware(uuidPathParams(s.HandleUnpinOffline, "fileId"))))

	// Per-device UI preferences (color theme + light/dark mode)
	mux.HandleFunc("GET /api/preferences", s.AuthMiddleware(s.HandleGetPreferences))
	mux.HandleFunc("PUT /api/preferences", maxJSON(s.AuthMiddleware(s.HandleSavePreferences)))

	// Per-user X25519 keypairs (zero-knowledge sharing foundation)
	mux.HandleFunc("GET /api/keys/me", s.AuthMiddleware(s.HandleGetMyKey))
	mux.HandleFunc("POST /api/keys", maxJSON(s.AuthMiddleware(s.HandlePublishKey)))
	mux.HandleFunc("PUT /api/keys/master", maxJSON(s.AuthMiddleware(s.HandleSetMasterKey)))
	mux.HandleFunc("GET /api/keys/recovery", s.AuthMiddleware(s.HandleGetRecoveryKit))
	mux.HandleFunc("PUT /api/keys/recovery", maxJSON(s.AuthMiddleware(s.HandleSetRecoveryKit)))
	mux.HandleFunc("DELETE /api/keys/recovery", s.AuthMiddleware(s.HandleDeleteRecoveryKit))
	mux.HandleFunc("GET /api/users/{id}/avatar", s.AuthMiddleware(s.HandleGetUserAvatar))
	mux.HandleFunc("GET /api/keys/lookup", s.AuthMiddleware(s.HandleLookupUserKey))
	mux.HandleFunc("GET /api/keys/user/{id}", s.AuthMiddleware(uuidPathParams(s.HandleGetUserPublicKey, "id")))

	// Real-time device-to-device transfer (WebSocket)
	mux.HandleFunc("GET /api/transfer/ws", s.HandleTransferWS)

	// Public plan configs (for landing/pricing pages)
	mux.HandleFunc("GET /api/plans", s.HandleGetPlans)

	// Admin routes
	mux.HandleFunc("GET /api/admin/users", s.AdminMiddleware(s.HandleAdminListUsers))
	mux.HandleFunc("GET /api/admin/stats", s.AdminMiddleware(s.HandleAdminStats))
	mux.HandleFunc("GET /api/admin/health/details", s.AdminMiddleware(s.HandleAdminHealthDetails))
	mux.HandleFunc("GET /api/admin/send/storage", s.AdminMiddleware(s.HandleAdminSendStorage))
	mux.HandleFunc("PUT /api/admin/send/platform", maxJSON(s.AdminMiddleware(s.HandleAdminSetSendPlatform)))
	mux.HandleFunc("GET /api/admin/downloads", s.AdminMiddleware(s.HandleAdminDownloads))
	mux.HandleFunc("GET /api/admin/reconcile", s.AdminMiddleware(s.HandleAdminReconcile))
	mux.HandleFunc("PUT /api/admin/users/{id}/role", maxJSON(s.AdminMiddleware(uuidPathParams(s.HandleAdminSetRole, "id"))))
	mux.HandleFunc("DELETE /api/admin/users/{id}", maxJSON(s.AdminMiddleware(uuidPathParams(s.HandleAdminDeleteUser, "id"))))
	mux.HandleFunc("GET /api/admin/tokens", s.AdminMiddleware(s.HandleAdminListTokens))
	mux.HandleFunc("POST /api/admin/tokens", maxJSON(s.AdminMiddleware(s.HandleAdminCreateToken)))
	mux.HandleFunc("DELETE /api/admin/tokens/{id}", maxJSON(s.AdminMiddleware(uuidPathParams(s.HandleAdminDeleteToken, "id"))))
	mux.HandleFunc("PUT /api/admin/tokens/{id}/scope", maxJSON(s.AdminMiddleware(uuidPathParams(s.HandleAdminToggleTokenScope, "id"))))
	mux.HandleFunc("GET /api/admin/quota", s.AdminMiddleware(s.HandleAdminGetDefaultQuota))
	mux.HandleFunc("PUT /api/admin/quota", maxJSON(s.AdminMiddleware(s.HandleAdminSetDefaultQuota)))
	mux.HandleFunc("PUT /api/admin/users/{id}/quota", maxJSON(s.AdminMiddleware(uuidPathParams(s.HandleAdminSetUserQuota, "id"))))
	mux.HandleFunc("PUT /api/admin/users/{id}/plan", maxJSON(s.AdminMiddleware(uuidPathParams(s.HandleAdminSetPlan, "id"))))
	mux.HandleFunc("GET /api/admin/settings/master-key-writes", s.AdminMiddleware(s.HandleAdminGetMasterKeyWrites))
	mux.HandleFunc("PUT /api/admin/settings/master-key-writes", maxJSON(s.AdminMiddleware(s.HandleAdminSetMasterKeyWrites)))
	mux.HandleFunc("GET /api/admin/audit", s.AdminMiddleware(s.HandleAdminAuditLog))
	mux.HandleFunc("GET /api/admin/audit/verify", s.AdminMiddleware(s.HandleAdminVerifyAuditChain))
	mux.HandleFunc("GET /api/admin/feedback", s.AdminMiddleware(s.HandleAdminListFeedback))
	mux.HandleFunc("GET /api/admin/plans", s.AdminMiddleware(s.HandleAdminGetPlans))
	mux.HandleFunc("PUT /api/admin/plans", maxJSON(s.AdminMiddleware(s.HandleAdminSetPlans)))
	mux.HandleFunc("GET /api/admin/users/{id}", s.AdminMiddleware(uuidPathParams(s.HandleAdminGetUser, "id")))
	mux.HandleFunc("GET /api/admin/users/countries", s.AdminMiddleware(s.HandleAdminUserCountries))
	mux.HandleFunc("GET /api/admin/users/{id}/journey", s.AdminMiddleware(uuidPathParams(s.HandleAdminUserJourney, "id")))
	mux.HandleFunc("GET /api/admin/users/{id}/report", s.AdminMiddleware(uuidPathParams(s.HandleAdminUserReport, "id")))
	mux.HandleFunc("DELETE /api/admin/users/{id}/sessions/{sid}", s.AdminMiddleware(uuidPathParams(s.HandleAdminRevokeUserSession, "id", "sid")))
	mux.HandleFunc("GET /api/admin/overview", s.AdminMiddleware(s.HandleAdminOverview))
	mux.HandleFunc("POST /api/admin/users/bulk", maxJSON(s.AdminMiddleware(s.HandleAdminBulkUsers)))
	mux.HandleFunc("POST /api/admin/emails", maxJSON(s.AdminMiddleware(s.HandleAdminSendEmail)))
	mux.HandleFunc("GET /api/admin/emails", s.AdminMiddleware(s.HandleAdminListEmails))
	mux.HandleFunc("GET /api/admin/emails/{id}", s.AdminMiddleware(uuidPathParams(s.HandleAdminGetEmail, "id")))
	mux.HandleFunc("GET /api/email/unsubscribe", s.HandleEmailUnsubscribe)
	mux.HandleFunc("POST /api/email/unsubscribe", s.HandleEmailUnsubscribe)
	mux.HandleFunc("GET /api/email/preferences", s.AuthMiddleware(s.HandleGetEmailPrefs))
	mux.HandleFunc("PUT /api/email/preferences", maxJSON(s.AuthMiddleware(s.HandleSetEmailPrefs)))

	// Feedback (authenticated)
	mux.HandleFunc("POST /api/feedback", maxJSON(s.AuthMiddleware(s.HandleSubmitFeedback)))
	mux.HandleFunc("GET /api/feedback/status", s.AuthMiddleware(s.HandleGetFeedbackStatus))

	// Bug reports: submit works signed-in or signed-out; triage is admin-only.
	mux.HandleFunc("POST /api/feedback/bug", MaxBodyMiddleware(bugReportMaxBody, s.OptionalAuthMiddleware(s.HandleSubmitBugReport)))
	mux.HandleFunc("GET /api/admin/bug-reports", s.AdminMiddleware(s.HandleAdminListBugReports))
	mux.HandleFunc("POST /api/admin/bug-reports/{id}/reply", maxJSON(s.AdminMiddleware(s.HandleAdminReplyBugReport)))
	mux.HandleFunc("GET /api/feedback/replies", s.AuthMiddleware(s.HandleListBugReplies))
	mux.HandleFunc("POST /api/feedback/replies/seen", s.AuthMiddleware(s.HandleSeenBugReplies))
	mux.HandleFunc("PATCH /api/admin/bug-reports/{id}", maxJSON(s.AdminMiddleware(uuidPathParams(s.HandleAdminUpdateBugReport, "id"))))
	mux.HandleFunc("GET /api/admin/bug-reports/{id}/screenshot", s.AdminMiddleware(uuidPathParams(s.HandleAdminBugReportScreenshot, "id")))

	// Reviews: members submit one, admins moderate, only approved public ones are served unauthenticated.
	mux.HandleFunc("POST /api/reviews", maxJSON(s.AuthMiddleware(s.HandleSubmitReview)))
	mux.HandleFunc("GET /api/reviews/me", s.AuthMiddleware(s.HandleGetMyReview))
	mux.HandleFunc("GET /api/reviews/public", s.HandlePublicReviews)
	mux.HandleFunc("GET /api/admin/reviews", s.AdminMiddleware(s.HandleAdminListReviews))
	mux.HandleFunc("PATCH /api/admin/reviews/{id}", maxJSON(s.AdminMiddleware(uuidPathParams(s.HandleAdminUpdateReview, "id"))))

	// Health check (public)
	mux.HandleFunc("GET /api/health", s.HandleHealth)
	mux.HandleFunc("GET /api/geo/country", s.HandleGeoCountry)

	// Maintenance-mode toggle for the Neon rotation write-freeze (internal use
	// only; authenticated by static secret, see HandleMaintenanceToggle).
	mux.HandleFunc("POST /api/internal/maintenance", maxJSON(s.HandleMaintenanceToggle))
	mux.HandleFunc("GET /api/internal/metrics", s.HandleMetrics)

	for _, register := range testRoutes {
		register(s, mux)
	}
}

// testRoutes is populated only by files built under the `integration` tag.
var testRoutes []func(s *Server, mux *http.ServeMux)

// maintenancePassthroughPaths are exempt from the maintenance-mode 503 gate
// even during a freeze: the toggle endpoint itself (or it could never be
// turned back off) and the health check (so monitoring doesn't flap red for
// the deliberate duration of a rotation).
var maintenancePassthroughPaths = map[string]bool{
	"/api/internal/maintenance": true,
	"/api/health":               true,
}

// getAdapterUsername extracts the username from any adapter type.
func getAdapterUsername(adapter adapters.PlatformAdapter) string {
	switch a := adapter.(type) {
	case *adapters.GithubAdapter:
		return a.GetUsername()
	case *adapters.GitlabAdapter:
		return a.GetUsername()
	case *adapters.HuggingFaceAdapter:
		return a.GetUsername()
	case *adapters.TelegramAdapter:
		return a.GetUsername()
	case *adapters.MockAdapter:
		return a.GetUsername()
	}
	return "unknown"
}

// goBackground runs fn on a goroutine that shutdown waits for. Use it for
// request-spawned work that touches the database and must outlive the request.
func (s *Server) goBackground(fn func()) {
	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		fn()
	}()
}

// WaitBackground blocks until request-spawned background work finishes or ctx ends.
func (s *Server) WaitBackground(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		s.bgWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}
