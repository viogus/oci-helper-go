// Package handler implements the HTTP API and SPA frontend server for oci-helper.
package handler

import (
	"bufio"
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/viogus/oci-helper-go/internal/ai"
	"github.com/viogus/oci-helper-go/internal/auth"
	"github.com/viogus/oci-helper-go/internal/config"
	"github.com/viogus/oci-helper-go/internal/db"
	ociclient "github.com/viogus/oci-helper-go/internal/oci"
)

//go:embed all:dist/*
var staticFiles embed.FS

// version is the current application version, settable via -ldflags at build time.
// Defaults to "dev" for local development.
var version = "dev"

// oauthHTTPClient is shared across all Google OAuth callbacks for connection reuse.
var oauthHTTPClient = &http.Client{
	Timeout: 15 * time.Second,
	Transport: &http.Transport{
		MaxIdleConnsPerHost: 5,
		IdleConnTimeout:     90 * time.Second,
	},
}

type Server struct {
	cfg       *config.Config
	store     *db.Store
	auth      *auth.Service
	mux       *http.ServeMux
	worker    *Worker
	ratelimit *loginRateLimiter
	startTime  time.Time
	stopping   chan struct{}
	stopOnce   sync.Once
	stopCtx    context.Context
	stopCancel context.CancelFunc

	// bgWG tracks long-lived background goroutines so Shutdown can wait for
	// them before the database is closed by main. The audit flusher runs in a
	// separate goroutine because it only exits after auditCh is closed.
	bgWG      sync.WaitGroup
	auditDone chan struct{}

	// DNS auto-sync
	dnsAutoSyncTrigger chan struct{}
	dnsSyncState       dnsAutoSyncState
	// dnsOpMu serializes Cloudflare DNS write/reconcile phases across
	// runDNSAutoSync, updateCfDNSAfterChangeIP, and handleCloudflareOCISync.
	// Never acquire dnsSyncState.mu while holding dnsOpMu.
	dnsOpMu        sync.Mutex
	dnsOverridesMu sync.Mutex               // guards dnsIPOverrides independently of CF HTTP I/O
	dnsIPOverrides map[string]dnsIPOverride // guarded by dnsOverridesMu
	cfBaseURL      string                   // optional override for tests
	cfZoneNamesMu  sync.RWMutex
	cfZoneNames    map[string]string

	conversationCache   map[string]conversationEntry
	conversationCacheMu sync.Mutex

	mfaCache   mfaCacheEntry
	mfaCacheMu sync.RWMutex

	// Per-public-IP geolocation for the dashboard world map, keyed by IP.
	geoCache map[string]geoEntry
	geoMu    sync.Mutex
	// geoLimiter caps upstream geolocation calls globally (the map fan-out and
	// /api/ip-info share providers with strict free-tier limits).
	geoLimiter *windowLimiter
	// ipInfoCache caches /api/ip-info lookups separately from the instance map
	// cache so unauthenticated callers cannot pollute/evict dashboard data.
	ipInfoCache   map[string]geoEntry
	ipInfoMu      sync.Mutex
	ipInfoLimiter *keyedWindowLimiter
	mfaLimiter    *keyedWindowLimiter

	// auditCh is guarded by auditMu: audit() takes the read lock and closeAudit
	// takes the write lock, so a send can never race with close(auditCh).
	auditMu     sync.RWMutex
	auditCh     chan *db.AuditLog
	auditClosed bool

	// notifyCh decouples notification network calls from API responses.
	notifyCh chan notifyJob

	// tenantInfoCache caches enriched tenant info responses for 10 minutes.
	// Per-server so tests / multiple instances never share tenant data.
	tenantInfoCache map[int64]tenantInfoCacheEntry
	tenantInfoMu    sync.RWMutex

	createTaskRunning sync.Map
	rescueRunning     sync.Map
	loadOCIRunning    atomic.Bool

	// SSH private-key encryption key, loaded once per process and persisted
	// to the DB config table so restarts don't orphan existing private keys.
	sshKeyMu     sync.Mutex
	sshKeyLoaded bool
	sshKeyBytes  []byte
}

type mfaCacheEntry struct {
	enabled bool
	secret  string
}

type conversationEntry struct {
	messages   []ai.ChatMessage
	lastAccess time.Time
}

const (
	maxConversationEntries  = 200
	maxConversationMessages = 40
	maxConversationBytes    = 64 << 10
	conversationTTL         = 1 * time.Hour
)

// conversationKey scopes an AI session to the authenticated user. Session IDs
// come from the client and must never be usable to read another user's history.
func conversationKey(user, sessionID string) string {
	if user == "" || sessionID == "" {
		return ""
	}
	return user + "\x00" + sessionID
}

// trimConversation keeps the newest messages within both the count and byte
// limits. It never stores search/system context injected for a single request.
func trimConversation(messages []ai.ChatMessage) []ai.ChatMessage {
	if len(messages) > maxConversationMessages {
		messages = messages[len(messages)-maxConversationMessages:]
	}
	total := 0
	for _, m := range messages {
		total += len(m.Role) + len(m.Content)
	}
	for len(messages) > 1 && total > maxConversationBytes {
		total -= len(messages[0].Role) + len(messages[0].Content)
		messages = messages[1:]
	}
	return append([]ai.ChatMessage(nil), messages...)
}

func (s *Server) loadConversation(key string) []ai.ChatMessage {
	if key == "" {
		return nil
	}
	s.conversationCacheMu.Lock()
	defer s.conversationCacheMu.Unlock()
	entry, ok := s.conversationCache[key]
	if !ok {
		return nil
	}
	return append([]ai.ChatMessage(nil), entry.messages...)
}

func (s *Server) saveConversation(key string, messages []ai.ChatMessage) {
	if key == "" {
		return
	}
	messages = trimConversation(messages)
	now := time.Now()
	s.conversationCacheMu.Lock()
	defer s.conversationCacheMu.Unlock()
	s.conversationCache[key] = conversationEntry{messages: messages, lastAccess: now}
	// Enforce the global entry cap at insert time, not only on the 30-minute
	// cleanup tick, so a burst of sessions cannot grow memory unbounded.
	for len(s.conversationCache) > maxConversationEntries {
		oldestKey := ""
		var oldest time.Time
		for k, v := range s.conversationCache {
			if oldestKey == "" || v.lastAccess.Before(oldest) {
				oldestKey, oldest = k, v.lastAccess
			}
		}
		delete(s.conversationCache, oldestKey)
	}
}

func New(cfg *config.Config, store *db.Store) *Server {
	stopCtx, stopCancel := context.WithCancel(context.Background())
	s := &Server{
		cfg:                 cfg,
		store:               store,
		auth:                auth.New(cfg.Username, cfg.Password, cfg.MFASecret, cfg.MFA, cfg.SecureCookies, cfg.SessionKey),
		mux:                 http.NewServeMux(),
		worker:              NewWorker(store, cfg.KeysDir),
		ratelimit:           newLoginRateLimiter(),
		startTime:           time.Now(),
		stopping:            make(chan struct{}),
		stopCtx:             stopCtx,
		stopCancel:          stopCancel,
		dnsAutoSyncTrigger:  make(chan struct{}, 1),
		dnsSyncState:        dnsAutoSyncState{},
		dnsIPOverrides:      make(map[string]dnsIPOverride),
		cfZoneNames:         make(map[string]string),
		conversationCache:   make(map[string]conversationEntry),
		conversationCacheMu: sync.Mutex{},
		geoLimiter:          newWindowLimiter(40, time.Minute),
		ipInfoCache:         make(map[string]geoEntry),
		ipInfoLimiter:       newKeyedWindowLimiter(20, time.Minute),
		mfaLimiter:          newKeyedWindowLimiter(5, 5*time.Minute),
		notifyCh:            make(chan notifyJob, 128),
		tenantInfoCache:     make(map[int64]tenantInfoCacheEntry),
	}
	s.auditCh = make(chan *db.AuditLog, 1000)
	s.auditDone = make(chan struct{})
	trustedProxyNets = buildTrustedProxies(cfg.TrustedProxies)
	s.auth.SetTrustedProxyFunc(func(r *http.Request) bool { return isTrustedProxy(r.RemoteAddr) })
	s.auth.SetPersistence(
		s.store.RevokeSession,
		s.store.IsSessionRevoked,
		s.store.PruneRevokedSessions,
		s.validateSession,
	)
	// Install the at-rest secret key so sensitive columns (e.g. create-task
	// root passwords) are encrypted before any handler or worker touches them.
	if key, err := s.getSSHEncryptionKey(); err == nil {
		s.store.SetSecretKey(key)
	} else {
		log.Printf("[crypto] at-rest encryption disabled (no key): %v", err)
	}
	s.refreshMFACache()
	s.routes()
	s.safeGo(s.worker.Run)
	s.safeGo(s.startDNSAutoSync)
	s.safeGo(s.startStockMonitor)
	s.safeGo(s.conversationCacheCleanup)
	s.safeGo(s.startCreateTaskScheduler)
	s.safeGo(s.startDailyBroadcast)
	s.safeGo(s.startVersionUpdateNotify)
	s.safeGo(s.startupNotify)
	s.safeGo(s.cleanLogTask)
	s.safeGo(s.cleanTGSSHConns)
	s.safeGo(func() { captchaCleanup(s.stopping) })
	s.safeGo(s.notifyLoop)
	// The flusher is not part of bgWG: it only exits once auditCh is closed,
	// so waiting for bgWG before closeAudit would deadlock.
	go func() {
		defer close(s.auditDone)
		defer recoverBackground("flushAuditLogs")
		s.flushAuditLogs()
	}()
	return s
}

// refreshMFACache reloads the MFA config from the DB into the in-memory cache.
func (s *Server) refreshMFACache() {
	enabled, _ := s.store.GetConfig("mfa_enabled")
	secret, _ := s.store.GetConfig("mfa_secret")
	s.mfaCacheMu.Lock()
	s.mfaCache = mfaCacheEntry{enabled: enabled == "true", secret: secret}
	s.mfaCacheMu.Unlock()
}

// validateSession enforces global and per-user session revocation cutoffs
// (persisted in SQLite config so revocations survive restarts), fails closed on
// DB/parse errors, rejects deleted "db" users, and rejects sessions whose DB
// user role changed.
func (s *Server) validateSession(sess *auth.Session) bool {
	if sess == nil {
		return false
	}
	iat := sess.CreatedAt.UnixNano()
	raw, err := s.store.GetConfig("global_session_min_iat")
	if err != nil {
		log.Printf("[auth] validateSession global_session_min_iat error: %v", err)
		return false
	}
	if raw != "" {
		minIAT, parseErr := strconv.ParseInt(raw, 10, 64)
		if parseErr != nil || iat < minIAT {
			return false
		}
	}
	if sess.User != "" {
		uRaw, uErr := s.store.GetConfig("user_session_min_iat_" + sess.User)
		if uErr != nil {
			log.Printf("[auth] validateSession user_session_min_iat error: %v", uErr)
			return false
		}
		if uRaw != "" {
			minIAT, parseErr := strconv.ParseInt(uRaw, 10, 64)
			if parseErr != nil || iat < minIAT {
				return false
			}
		}
		if sess.User != s.cfg.Username {
			u, err := s.store.GetUserByUsername(sess.User)
			if err != nil {
				log.Printf("[auth] validateSession GetUserByUsername error: %v", err)
				return false
			}
			if sess.Source == "db" && u == nil {
				return false
			}
			if u != nil {
				role := "user"
				if u.Role == "admin" {
					role = "admin"
				}
				if sess.Role != role {
					return false
				}
			}
		}
	}
	return true
}

// Shutdown gracefully stops background workers. It is safe to call more than
// once. HTTP handlers should already be drained (srv.Shutdown) before this is
// called so no in-flight request is still using the store.
func (s *Server) Shutdown() {
	s.stopOnce.Do(func() {
		close(s.stopping)
		if s.stopCancel != nil {
			s.stopCancel()
		}

		// Signal HTTP-independent workers first so they stop writing to the DB.
		s.worker.Shutdown()
		s.ratelimit.stop()
		s.auth.Close()

		// Wait for schedulers / task runners to exit. Bounded so a task stuck
		// inside a slow OCI call cannot block process exit forever.
		if !waitGroupTimeout(&s.bgWG, 5*time.Second) {
			slog.Warn("background shutdown timed out; some goroutines are still running")
		}

		// Close the audit channel only after producers have stopped, then give
		// the flusher a moment to drain the queue into SQLite.
		s.closeAudit()
		select {
		case <-s.auditDone:
		case <-time.After(2 * time.Second):
			slog.Warn("audit log flush timed out")
		}
	})
}

// closeAudit marks the audit channel closed under the write lock. audit()
// holds the read lock across its send, so it cannot panic with
// "send on closed channel".
func (s *Server) closeAudit() {
	s.auditMu.Lock()
	if !s.auditClosed {
		s.auditClosed = true
		close(s.auditCh)
	}
	s.auditMu.Unlock()
}

// waitGroupTimeout waits for wg, returning false if the timeout expires first.
func waitGroupTimeout(wg *sync.WaitGroup, timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

// clientForTenant resolves the tenant's key file path (may be relative filename)
// to an absolute path under keysDir before creating the OCI client.
// Shared by Server.clientFor and Worker.newClient.
func clientForTenant(t *db.Tenant, keysDir, proxyURL string) (*ociclient.Client, error) {
	keyPath := t.KeyFile
	if keyPath != "" && !filepath.IsAbs(keyPath) {
		keyPath = filepath.Join(keysDir, keyPath)
	}
	// Prevent path traversal: resolved path must stay within keysDir.
	if keyPath != "" {
		cleanKey := filepath.Clean(keyPath)
		cleanDir := filepath.Clean(keysDir)
		if !strings.HasPrefix(cleanKey, cleanDir+string(os.PathSeparator)) {
			return nil, fmt.Errorf("key file path escapes keys directory: %s", t.KeyFile)
		}
		if _, err := os.Stat(keyPath); err != nil {
			return nil, fmt.Errorf("key file not found: %s", keyPath)
		}
		if evalDir, err := filepath.EvalSymlinks(cleanDir); err == nil {
			evalKey, kErr := filepath.EvalSymlinks(cleanKey)
			if kErr != nil || !strings.HasPrefix(evalKey, evalDir+string(os.PathSeparator)) {
				return nil, fmt.Errorf("key file path escapes keys directory: %s", t.KeyFile)
			}
		}
	}

	resolved := *t
	resolved.KeyFile = keyPath
	return ociclient.NewClient(&resolved, proxyURL)
}

// clientFor delegates to clientForTenant with the server's configured KeysDir.
func (s *Server) clientFor(t *db.Tenant) (*ociclient.Client, error) {
	proxyURL, _ := s.store.GetConfig(fmt.Sprintf("tenant_proxy_%d", t.ID))
	return clientForTenant(t, s.cfg.KeysDir, proxyURL)
}

// getTenantClient fetches the tenant and creates an OCI client for it.
// Writes an error response and returns (nil, nil, false) on failure.
// Caller must return immediately when ok is false.
func (s *Server) getTenantClient(tenantID int64, w http.ResponseWriter) (*ociclient.Client, *db.Tenant, bool) {
	tenant, err := s.store.GetTenant(tenantID)
	if err != nil || tenant == nil {
		jsonErr(w, "tenant not found")
		return nil, nil, false
	}
	client, err := s.clientFor(tenant)
	if err != nil {
		s.clientSafeErr(w, "OCI client error", err)
		return nil, nil, false
	}
	return client, tenant, true
}

// clientForInstance gets the OCI client for the tenant, then sets its region
// to match the instance's actual region from the DB. Falls back to tenant's
// default region if the instance has no region stored or can't be found.
func (s *Server) clientForInstance(tenantID int64, instanceID string, w http.ResponseWriter) (*ociclient.Client, *db.Tenant, bool) {
	client, tenant, ok := s.getTenantClient(tenantID, w)
	if !ok {
		return nil, nil, false
	}
	if inst, err := s.store.GetInstanceByID(compositeInstanceID(tenantID, instanceID)); err == nil && inst != nil {
		// The instance DB key is "tenantID:ocid"; reject a mismatch instead of
		// silently operating with the wrong tenant's client/region.
		if inst.TenantID != 0 && inst.TenantID != tenantID {
			jsonErr(w, "instance does not belong to the selected tenant")
			return nil, nil, false
		}
		if inst.Region != "" {
			client.SetRegion(inst.Region)
		}
	}
	return client, tenant, true
}

// safeGo runs fn in a tracked background goroutine and recovers from panics,
// logging the stack. Use it instead of a bare `go func()` for background work
// spawned from a request or scheduler: a panic there would otherwise crash the
// whole process (net/http only recovers panics on the serving goroutine), and
// Shutdown would not wait for it.
//
// Request-scoped goroutines that are already joined by a local WaitGroup (WS
// bridges, parallel API fan-out) should use `defer recoverBackground(...)`
// instead so shutdown is not delayed by a client-held WebSocket.
func (s *Server) safeGo(fn func()) {
	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		defer recoverBackground("safeGo")
		fn()
	}()
}

// recoverBackground logs a recovered panic from a background goroutine with a
// stack trace. Intended for use as `defer recoverBackground("name")` inside
// goroutines that must not crash the process.
func recoverBackground(where string) {
	if r := recover(); r != nil {
		slog.Error("panic in background goroutine", "where", where, "panic", r, "stack", string(debug.Stack()))
	}
}

func (s *Server) routes() {
	// API — exact paths
	s.mux.HandleFunc("/api/health", s.handleHealth)
	s.mux.HandleFunc("/api/login", s.handleLogin)
	s.mux.HandleFunc("/api/logout", s.withAuth(s.handleLogout))
	s.mux.HandleFunc("/api/config", s.withAuth(s.handleConfig))
	s.mux.HandleFunc("/api/oauth/google/login", s.handleGoogleLogin)
	s.mux.HandleFunc("/api/oauth/google/callback", s.handleGoogleCallback)
	s.mux.HandleFunc("/api/csrf-token", s.withAuth(s.handleCSRFToken))
	s.mux.HandleFunc("/api/mfa/setup", s.withAdmin(s.handleMFASetup))
	s.mux.HandleFunc("/api/mfa/verify", s.withAdmin(s.handleMFAVerify))
	s.mux.HandleFunc("/api/mfa/disable", s.withAdmin(s.handleMFADisable))
	s.mux.HandleFunc("/api/tenants", s.withAuth(s.handleTenants))
	s.mux.HandleFunc("/api/instances", s.withAuth(s.handleInstances))
	s.mux.HandleFunc("/api/instances/map", s.withAuth(s.handleInstanceMap))
	s.mux.HandleFunc("/api/tasks", s.withAuth(s.handleTasks))
	s.mux.HandleFunc("/api/audit", s.withAdmin(s.handleAudit))
	s.mux.HandleFunc("/api/ai/chat", s.withAdmin(s.handleAIChat))
	s.mux.HandleFunc("/api/telegram/webhook", s.handleTelegramWebhook)
	s.mux.HandleFunc("/api/backup", s.withAdmin(s.handleBackup))
	s.mux.HandleFunc("/api/restore", s.withAdmin(s.handleRestore))
	s.mux.HandleFunc("/api/public-ips", s.withAuth(s.handlePublicIPs))
	s.mux.HandleFunc("/api/images", s.withAuth(s.handleListImages))
	s.mux.HandleFunc("/api/shapes", s.withAuth(s.handleListShapes))
	s.mux.HandleFunc("/api/vcns", s.withAuth(s.handleListVCNs))
	s.mux.HandleFunc("/api/subnets", s.withAuth(s.handleListSubnets))
	s.mux.HandleFunc("/api/availability-domains", s.withAuth(s.handleListADs))
	s.mux.HandleFunc("/api/instances/batch-start", s.withAdmin(s.handleBatchStart))
	s.mux.HandleFunc("/api/metrics", s.withAuth(s.handleMetrics))
	s.mux.HandleFunc("/api/boot-volumes", s.withAuth(s.handleBootVolumes))
	s.mux.HandleFunc("/api/keys", s.withAdmin(s.handleKeys))
	s.mux.HandleFunc("/api/dingtalk/notify", s.withAdmin(s.handleDingTalkNotify))
	s.mux.HandleFunc("/api/dingtalk/test", s.withAdmin(s.handleDingTalkTest))
	s.mux.HandleFunc("/api/update/check", s.withAdmin(s.handleUpdateCheck))
	s.mux.HandleFunc("/api/update/now", s.withAdmin(s.handleUpdateNow))
	s.mux.HandleFunc("/api/admin/blacklist", s.withAdmin(s.handleAdminBlacklistList))
	s.mux.HandleFunc("/api/admin/blacklist/clear", s.withAdmin(s.handleAdminBlacklistClear))
	s.mux.HandleFunc("/api/admin/hostkeys", s.withAdmin(s.handleHostKeys))
	s.mux.HandleFunc("/api/admin/hostkeys/reset", s.withAdmin(s.handleHostKeysReset))
	s.mux.HandleFunc("/api/notify/test", s.withAdmin(s.handleNotifyTest))
	// Stock alerts
	s.mux.HandleFunc("/api/stock-alerts", s.withAuth(s.handleStockAlerts))
	// SSH keys
	s.mux.HandleFunc("/api/ssh/keys", s.withAdmin(s.handleSSHKeys))
	// Users
	s.mux.HandleFunc("/api/users", s.withAuth(s.handleUsers))
	// Instance VNC & config
	s.mux.HandleFunc("/api/instances/vnc", s.withAdmin(s.withLong(s.handleStartVNC)))
	s.mux.HandleFunc("/api/instances/vnc/stop", s.withAdmin(s.handleStopVNC))
	s.mux.HandleFunc("/api/instances/vnc/wait", s.withAdmin(s.withLong(s.handleConsoleWait)))
	s.mux.HandleFunc("/api/instances/vnc/proxy", s.withAdmin(s.withLong(s.handleVNCProxy)))
	s.mux.HandleFunc("/api/instances/config-info", s.withAuth(s.handleInstanceConfigInfo))
	s.mux.HandleFunc("/api/shell/ws", s.withAdmin(s.handleShellWS))
	s.mux.HandleFunc("/api/cost/analysis", s.withAuth(s.withLong(s.handleCostAnalysis)))
	s.mux.HandleFunc("/api/cost", s.withAuth(s.withLong(s.handleCost)))

	// NEW exact-path routes
	// instance mutations
	s.mux.HandleFunc("/api/instances/change-shape", s.withAdmin(s.handleChangeShape))
	s.mux.HandleFunc("/api/instances/change-boot-volume", s.withAdmin(s.withLong(s.handleChangeBootVolume)))
	s.mux.HandleFunc("/api/instances/attach-ipv6", s.withAdmin(s.handleAttachIPv6))
	s.mux.HandleFunc("/api/instances/disable-ipv6", s.withAdmin(s.handleDisableIPv6))
	s.mux.HandleFunc("/api/instances/network-status", s.withAuth(s.handleNetworkStatus))
	s.mux.HandleFunc("/api/instances/update-name", s.withAdmin(s.handleUpdateInstanceName))
	s.mux.HandleFunc("/api/instances/change-ip", s.withAdmin(s.withLong(s.handleChangeIP)))
	s.mux.HandleFunc("/api/instances/check-alive", s.withAdmin(s.handleCheckAlive))
	s.mux.HandleFunc("/api/instances/one-click-500m", s.withAdmin(s.withLong(s.handleOneClick500M)))
	s.mux.HandleFunc("/api/instances/one-click-close-500m", s.withAdmin(s.withLong(s.handleOneClickClose500M)))
	s.mux.HandleFunc("/api/instances/shrink-disk", s.withAdmin(s.withLong(s.handleShrinkDisk)))
	s.mux.HandleFunc("/api/instances/auto-rescue", s.withAdmin(s.withLong(s.handleAutoRescue)))
	s.mux.HandleFunc("/api/instances/update-shape", s.withAdmin(s.handleUpdateShape))
	// G6: config-update
	s.mux.HandleFunc("/api/instances/config-update", s.withAdmin(s.withLong(s.handleInstanceConfigUpdate)))
	// G10: batch check alive
	s.mux.HandleFunc("/api/instances/check-alive-batch", s.withAdmin(s.withLong(s.handleCheckAliveBatch)))
	// G16: netboot rescue
	s.mux.HandleFunc("/api/instances/netboot-rescue/stop", s.withAdmin(s.withLong(s.handleNetbootRescueStop)))
	s.mux.HandleFunc("/api/instances/netboot-rescue", s.withAdmin(s.withLong(s.handleNetbootRescue)))

	// dashboard glance
	s.mux.HandleFunc("/api/glance", s.withAuth(s.handleGlance))

	s.mux.HandleFunc("/api/security-rules", s.withAdmin(s.handleSecurityRules))
	// G7: security rule batch release
	s.mux.HandleFunc("/api/security-rules/release", s.withAdmin(s.handleSecurityRuleRelease))

	// traffic & monitoring
	s.mux.HandleFunc("/api/traffic/getCondition", s.withAuth(s.withLong(s.handleTrafficCondition)))
	s.mux.HandleFunc("/api/traffic/fetchVnics", s.withAuth(s.withLong(s.handleTrafficVnics)))
	s.mux.HandleFunc("/api/traffic/accountStats", s.withAuth(s.withLong(s.handleTrafficAccountStats)))
	s.mux.HandleFunc("/api/traffic", s.withAuth(s.withLong(s.handleTraffic)))
	s.mux.HandleFunc("/api/limits/services", s.withAuth(s.handleLimitsServices))
	s.mux.HandleFunc("/api/limits", s.withAuth(s.handleLimits))
	s.mux.HandleFunc("/api/logs", s.withAdmin(s.handleLogs))
	s.mux.HandleFunc("/api/logs/ws", s.withAdmin(s.handleLogWS))
	s.mux.HandleFunc("/api/system/metrics", s.withAuth(s.handleSystemMetrics))

	// batch create tasks
	s.mux.HandleFunc("/api/instances/batch-create", s.withAdmin(s.handleBatchCreate))
	s.mux.HandleFunc("/api/instance-plans", s.withAuth(s.handleInstancePlans))
	s.mux.HandleFunc("/api/ip-data", s.withAuth(s.handleIpData))
	s.mux.HandleFunc("/api/defense/status", s.withAuth(s.handleDefenseStatus))
	s.mux.HandleFunc("/api/defense/enable", s.withAdmin(s.handleDefenseEnable))
	s.mux.HandleFunc("/api/defense/disable", s.withAdmin(s.handleDefenseDisable))
	s.mux.HandleFunc("/api/ip-blacklist", s.withAuth(s.handleIPBlacklist))
	s.mux.HandleFunc("/api/create-tasks", s.withAdmin(s.withLong(s.handleCreateTasks)))
	s.mux.HandleFunc("/api/create-tasks/", s.withAdmin(s.withLong(s.handleCreateTasks)))

	// Recurring instance-creation schedules (Java oci_create_task parity).
	s.mux.HandleFunc("/api/create-tasks/recurring", s.withAdmin(s.handleRecurringTasks))
	s.mux.HandleFunc("/api/create-tasks/recurring/", s.withAdmin(s.handleRecurringTaskByID))

	// in-memory tasks
	s.mux.HandleFunc("/api/mem-tasks/change-ip", s.withAdmin(s.handleMemTasksChangeIP))
	s.mux.HandleFunc("/api/mem-tasks/update-cfg", s.withAdmin(s.handleMemTasksUpdateCfg))

	// ip-info
	// ip-info is a public page (frontend route meta: guest) — no session required.
	s.mux.HandleFunc("/api/ip-info", s.handleIPInfo)

	// G9: tenant upload (BEFORE wildcard /api/tenants/)
	s.mux.HandleFunc("/api/tenants/upload", s.withAdmin(s.withLong(s.handleTenantUpload)))

	// G15: batch refresh plan type (BEFORE wildcard /api/tenants/)
	s.mux.HandleFunc("/api/tenants/refresh-plan-type/batch", s.withAdmin(s.withLong(s.handleRefreshPlanTypeBatch)))

	// G11: captcha send
	s.mux.HandleFunc("/api/captcha/send", s.withAdmin(s.handleCaptchaSend))

	// API credential aliveness check (Java /api/oci/checkAlive parity).
	s.mux.HandleFunc("/api/tenants/check-alive", s.withAdmin(s.handleTenantAliveCheck))

	// Root password tag update.
	s.mux.HandleFunc("/api/instances/update-password", s.withAdmin(s.handleUpdateRootPassword))

	// G14: AI chat cache clear (BEFORE wildcards)
	s.mux.HandleFunc("/api/ai/chat/cache", s.withAdmin(s.handleAIChatCacheClear))

	// Wildcard routes (must come after exact paths)
	s.mux.HandleFunc("/api/tenants/", s.withAuth(s.handleTenantByID))
	s.mux.HandleFunc("/api/instances/", s.withAuth(s.handleInstanceAction))
	s.mux.HandleFunc("/api/shell/", s.withAdmin(s.handleShell))
	s.mux.HandleFunc("/api/cloudflare/auto-sync/status", s.withAdmin(s.handleCloudflareAutoSyncStatus))
	s.mux.HandleFunc("/api/cloudflare/auto-sync/trigger", s.withAdmin(s.handleCloudflareAutoSyncTrigger))
	s.mux.HandleFunc("/api/cloudflare/bindings", s.withAdmin(s.handleDNSBindings))
	s.mux.HandleFunc("/api/cloudflare/bindings/", s.withAdmin(s.handleDNSBindingByID))
	s.mux.HandleFunc("/api/cloudflare/", s.withAdmin(s.handleCloudflare))
	s.mux.HandleFunc("/api/cloudflare/cfgs", s.withAdmin(s.handleCloudflareCfgs))
	s.mux.HandleFunc("/api/cloudflare/cfgs/", s.withAdmin(s.handleCloudflareCfgByID))
	s.mux.HandleFunc("/api/cloudflare/oci-sync", s.withAdmin(s.withLong(s.handleCloudflareOCISync)))
	s.mux.HandleFunc("/api/public-ips/", s.withAdmin(s.handlePublicIPByID))
	s.mux.HandleFunc("/api/boot-volumes/", s.withAuth(s.handleBootVolumeByID))
	s.mux.HandleFunc("/api/keys/", s.withAdmin(s.handleKeyByID))
	s.mux.HandleFunc("/api/vcns/", s.withAdmin(s.handleVCNByID))
	s.mux.HandleFunc("/api/ssh/keys/", s.withAdmin(s.handleSSHKeyByID))
	s.mux.HandleFunc("/api/instance-plans/", s.withAuth(s.handleInstancePlanByID))
	s.mux.HandleFunc("/api/ip-data/", s.withAuth(s.handleIpDataByID))
	s.mux.HandleFunc("/api/users/", s.withAuth(s.handleUserByID))
	s.mux.HandleFunc("/api/sync/", s.withAdmin(s.withLong(s.handleSync)))
	s.mux.HandleFunc("/api/stock-alerts/", s.withAuth(s.handleStockAlertByID))

	// Static files (frontend) with SPA fallback.
	// Client-side routes (/ssh-keys, /settings, etc.) get index.html
	// so the SPA router can handle them.
	staticFS, err := fs.Sub(staticFiles, "dist")
	if err != nil {
		log.Fatalf("embedded dist directory not found: %v", err)
	}
	fileFS := http.FS(staticFS)
	fileServer := http.FileServer(fileFS)
	s.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		// API paths that fell through — genuine 404.
		if strings.HasPrefix(r.URL.Path, "/api/") {
			http.NotFound(w, r)
			return
		}
		// Set CSP on the HTML document (the SPA shell). CSP is a
		// document-level policy; setting it on API responses has no effect.
		// CSP: style-src 'unsafe-inline' is required by Element Plus UI library
		// which injects inline <style> blocks for dynamic theming. Script is
		// restricted to 'self' (no 'unsafe-inline' for scripts). img-src covers
		// the map tile providers used by Home.vue (OSM, OSM-DE, AMap, Esri) so
		// the dashboard map is not blanked by CSP. Leaflet's OSM layer uses the
		// bare host (no {s} subdomain), so tile.openstreetmap.org is listed
		// explicitly: a leading-wildcard host-source is not guaranteed to
		// cover the apex domain. Re-adding a provider in Home.vue requires
		// adding its host here too.
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: https://tile.openstreetmap.org https://*.tile.openstreetmap.org https://tile.openstreetmap.de https://*.is.autonavi.com https://server.arcgisonline.com; connect-src 'self' ws: wss:; font-src 'self' data:; frame-src 'self'; frame-ancestors 'none'; object-src 'none'; base-uri 'self'")
		// Cache strategy: index.html must be revalidated every time — an old
		// cached shell references hashed assets that a new deployment has
		// removed, which makes the SPA render blank after an upgrade.
		// Hashed assets under /assets/ are immutable and can be cached long.
		path := strings.TrimPrefix(r.URL.Path, "/")
		if path == "" {
			path = "index.html"
		}
		if strings.HasPrefix(path, "assets/") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		// Try to open the file; if it doesn't exist in the embedded FS,
		// serve index.html for SPA client-side routing.
		f, err := staticFS.Open(path)
		if err != nil {
			r.URL.Path = "/"
		} else {
			f.Close()
		}
		fileServer.ServeHTTP(w, r)
	})
}

// Handler returns the root HTTP handler. It wraps the mux with baseline
// security headers, request body size limits, and a panic recovery layer so
// unauthenticated routes and SPA responses are protected too.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("panic in handler", "method", r.Method, "path", r.URL.Path,
					"panic", rec, "stack", string(debug.Stack()))
				http.Error(w, "internal server error", http.StatusInternalServerError)
			}
		}()
		maxBody := int64(10 << 20)
		if r.URL.Path == "/api/restore" {
			maxBody = 25 << 20
		}
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, maxBody)
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		w.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		if s.cfg.SecureCookies {
			w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}
		s.mux.ServeHTTP(w, r)
	})
}

// --- auth ---

type ctxKey string

const reqIDKey ctxKey = "request_id"

var reqIDCounter uint64

type statusWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
	r           *http.Request
}

func (s *statusWriter) WriteHeader(code int) {
	if s.wroteHeader {
		return
	}
	s.status = code
	s.wroteHeader = true
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusWriter) Write(b []byte) (int, error) {
	if !s.wroteHeader {
		s.WriteHeader(http.StatusOK)
	}
	return s.ResponseWriter.Write(b)
}

// Flush delegates to the underlying ResponseWriter if it implements http.Flusher
// (required for SSE streaming routes like /api/ai/chat).
func (s *statusWriter) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController (used to clear per-route write deadlines
// on long-running/streaming handlers) reach the underlying ResponseWriter.
func (s *statusWriter) Unwrap() http.ResponseWriter {
	return s.ResponseWriter
}

// Hijack delegates to the underlying ResponseWriter if it implements http.Hijacker
// (required for WebSocket upgrade routes like /api/instances/vnc/proxy, /api/logs/ws).
func (s *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hj, ok := s.ResponseWriter.(http.Hijacker); ok {
		return hj.Hijack()
	}
	return nil, nil, fmt.Errorf("hijack not supported")
}

func requestID(r *http.Request) string {
	if id, ok := r.Context().Value(reqIDKey).(string); ok {
		return id
	}
	return "-"
}

// logf logs with the request ID prepended so handler errors can be correlated
// with structured request logs emitted by the withAuth middleware.
func (s *Server) logf(r *http.Request, format string, v ...interface{}) {
	log.Printf("[%s] %s", requestID(r), fmt.Sprintf(format, v...))
}

func (s *Server) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		reqID := strconv.FormatUint(atomic.AddUint64(&reqIDCounter, 1), 10)
		ctx := context.WithValue(r.Context(), reqIDKey, reqID)
		r = r.WithContext(ctx)
		sw := &statusWriter{ResponseWriter: w, status: 200, r: r}

		defer func() {
			slog.Info("request",
				"req_id", reqID,
				"method", r.Method,
				"path", r.URL.Path,
				"status", sw.status,
				"duration", time.Since(start).String(),
				"remote", extractIP(r),
			)
		}()

		// API responses must not be cached.
		sw.Header().Set("Cache-Control", "no-store")

		sess := s.auth.GetSession(r)
		if sess == nil {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}

		// CSRF check for state-changing methods. GET/HEAD/OPTIONS are exempt.
		// Every session now carries a CSRF token; a missing/mismatched token is
		// always rejected (no backward-compat bypass).
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
			if r.URL.Path != "/api/csrf-token" {
				csrfHeader := r.Header.Get("X-CSRF-Token")
				if csrfHeader == "" || subtle.ConstantTimeCompare([]byte(csrfHeader), []byte(sess.CSRFToken)) != 1 {
					http.Error(w, "Invalid CSRF token", http.StatusForbidden)
					return
				}
			}
		}

		next(sw, r)
	}
}

// withAdmin is withAuth plus an admin-role requirement. Use it for sensitive
// endpoints (backup/restore, key management, global MFA, blacklist) so a
// non-admin session cannot read secrets or take over the instance.
// clearWriteDeadline removes the server's WriteTimeout for the current
// response. Long-running handlers use it so a slow OCI operation cannot be cut
// off mid-flight; client disconnects still drive cancellation via the request
// context.
func clearWriteDeadline(w http.ResponseWriter) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
}

// withLong clears the write deadline before invoking next. Compose as
// s.withAuth(s.withLong(handler)) for handlers that may exceed the global
// server WriteTimeout (multi-region OCI sync, disk/rescue operations, ...).
func (s *Server) withLong(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		clearWriteDeadline(w)
		next(w, r)
	}
}

func (s *Server) withAdmin(next http.HandlerFunc) http.HandlerFunc {
	return s.withAuth(func(w http.ResponseWriter, r *http.Request) {
		if !s.requireAdmin(w, r) {
			return
		}
		next(w, r)
	})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonErr(w, "method not allowed")
		return
	}
	// Check persistent blacklist and rate limit before any auth processing.
	ip := extractIP(r)
	if blocked, _ := s.store.IsIPBlacklisted(ip); blocked {
		log.Printf("[login] persistently blocked IP: %s", maskIP(ip))
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	if s.ratelimit.isBlocked(ip) {
		log.Printf("[login] blocked IP: %s", maskIP(ip))
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	// Validate password first (prevents MFA status leak via timing).
	// Two credential sources are accepted:
	//   1. the bootstrap OCI_USERNAME/OCI_PASSWORD pair (always admin), and
	//   2. a users-table account with a bcrypt password hash (role from DB).
	basicUser, basicPass, basicOK := r.BasicAuth()
	var dbUser *db.User
	if basicOK {
		if u, err := s.store.GetUserByUsername(basicUser); err != nil {
			log.Printf("[login] GetUserByUsername(%s): %v", basicUser, err)
		} else {
			dbUser = u
		}
	}
	adminUserMatch := basicOK && subtle.ConstantTimeCompare([]byte(basicUser), []byte(s.cfg.Username)) == 1
	// Always execute bcrypt for the configured admin hash so username validity
	// cannot be inferred from response timing.
	adminPassMatch := basicOK && s.auth.ValidatePassword(basicPass)
	configuredAdmin := adminUserMatch && adminPassMatch
	dbAuth := !configuredAdmin && basicOK && dbUser != nil &&
		auth.ValidatePasswordHash(dbUser.PasswordHash, basicPass)
	if !configuredAdmin && !dbAuth {
		w.Header().Set("WWW-Authenticate", `Basic realm="oci-helper"`)
		if !s.ratelimit.allow(ip) {
			if err := s.store.AddLoginBlacklist(ip, "repeated login failures"); err != nil {
				log.Printf("[auth] AddLoginBlacklist %s: %v", ip, err)
			}
		}
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	// After password validation succeeds, check MFA.
	// Per-user MFA takes precedence over global MFA.
	if dbUser != nil && dbUser.MFAEnabled {
		// Per-user MFA is enabled — require TOTP. The identity key is the DB
		// username so a code cannot be replayed for the same account.
		totp := r.Header.Get("X-TOTP")
		if totp == "" || !s.auth.ValidateTOTP("user:"+dbUser.Username, dbUser.MFASecret, totp) {
			if !s.ratelimit.allow(ip) {
				_ = s.store.AddLoginBlacklist(ip, "repeated login failures")
			}
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
	} else {
		// Fall back to global MFA check (cached, refreshed on config write).
		s.mfaCacheMu.RLock()
		mfaEnabled := s.mfaCache.enabled
		mfaSecret := s.mfaCache.secret
		s.mfaCacheMu.RUnlock()
		if mfaEnabled {
			totp := r.Header.Get("X-TOTP")
			if mfaSecret == "" || !s.auth.ValidateTOTP("global", mfaSecret, totp) {
				if !s.ratelimit.allow(ip) {
					_ = s.store.AddLoginBlacklist(ip, "repeated login failures")
				}
				http.Error(w, "Unauthorized", http.StatusUnauthorized)
				return
			}
		}
	}

	// Only set the session cookie after password AND MFA pass.
	// This prevents the browser from receiving a cookie that is immediately
	// invalidated, which can cause order-dependent behavior.
	role := "user"
	source := "db"
	if configuredAdmin {
		role = "admin"
		source = "env"
	} else if dbUser != nil && (dbUser.Role == "admin" || dbUser.Role == "user") {
		role = dbUser.Role
	}
	s.auth.SetLoginCookieWithSource(w, r, basicUser, role, source)
	s.ratelimit.reset(ip)
	jsonOK(w, map[string]string{"status": "ok", "role": role})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	s.auth.Logout(w, r)
	jsonOK(w, map[string]string{"status": "ok"})
}

// --- google oauth ---

func (s *Server) handleGoogleLogin(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.GoogleOAuth.Enabled {
		jsonErr(w, "Google OAuth not configured")
		return
	}
	// auth.GenerateMFA returns a base32-encoded 20-byte random value.
	// Using a 32-char prefix as an OAuth state token is cryptographically
	// acceptable — it provides ~158 bits of entropy.
	state := auth.GenerateMFA()[:32]
	http.SetCookie(w, &http.Cookie{
		Name:     "oauth_state",
		Value:    state,
		Path:     "/",
		HttpOnly: true,
		Secure:   s.cfg.SecureCookies && (r.TLS != nil || (isTrustedProxy(r.RemoteAddr) && r.Header.Get("X-Forwarded-Proto") == "https")),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   600,
	})
	// NOTE: redirect_uri must match the URI registered in Google Cloud Console
	redirectURL := "https://accounts.google.com/o/oauth2/v2/auth" +
		"?client_id=" + url.QueryEscape(s.cfg.GoogleOAuth.ClientID) +
		"&redirect_uri=" + url.QueryEscape(s.cfg.GoogleOAuth.RedirectURL) +
		"&response_type=code" +
		"&scope=openid+email+profile" +
		"&state=" + url.QueryEscape(state)
	http.Redirect(w, r, redirectURL, http.StatusFound)
}

func (s *Server) handleGoogleCallback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.cfg.GoogleOAuth.Enabled {
		jsonErr(w, "Google OAuth not configured")
		return
	}
	ip := extractIP(r)
	if blocked, _ := s.store.IsIPBlacklisted(ip); blocked || s.ratelimit.isBlocked(ip) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	// verify state using timing-safe comparison
	cookie, err := r.Cookie("oauth_state")
	if err != nil || subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(r.URL.Query().Get("state"))) != 1 {
		if !s.ratelimit.allow(ip) {
			_ = s.store.AddLoginBlacklist(ip, "repeated oauth failures")
		}
		jsonErr(w, "invalid state")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     "oauth_state",
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   s.cfg.SecureCookies && (r.TLS != nil || (isTrustedProxy(r.RemoteAddr) && r.Header.Get("X-Forwarded-Proto") == "https")),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})

	code := r.URL.Query().Get("code")
	if code == "" {
		jsonErr(w, "missing code")
		return
	}

	// exchange code for token
	tokenURL := "https://oauth2.googleapis.com/token"
	v := url.Values{}
	v.Set("code", code)
	v.Set("client_id", s.cfg.GoogleOAuth.ClientID)
	v.Set("client_secret", s.cfg.GoogleOAuth.ClientSecret)
	v.Set("redirect_uri", s.cfg.GoogleOAuth.RedirectURL)
	v.Set("grant_type", "authorization_code")

	resp, err := oauthHTTPClient.Post(tokenURL, "application/x-www-form-urlencoded", strings.NewReader(v.Encode()))
	if err != nil {
		s.clientSafeErrReq(w, r, "OAuth token exchange failed", err)
		return
	}
	defer resp.Body.Close()

	var tokenResp struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tokenResp); err != nil {
		s.clientSafeErrReq(w, r, "OAuth token decode failed", err)
		return
	}
	if tokenResp.AccessToken == "" {
		jsonErr(w, "token exchange failed")
		return
	}

	// get user info
	userReq, err := http.NewRequest("GET", "https://www.googleapis.com/oauth2/v2/userinfo", nil)
	if err != nil {
		s.clientSafeErrReq(w, r, "OAuth userinfo request failed", err)
		return
	}
	userReq.Header.Set("Authorization", "Bearer "+tokenResp.AccessToken)
	userResp, err := oauthHTTPClient.Do(userReq)
	if err != nil {
		s.clientSafeErrReq(w, r, "OAuth userinfo failed", err)
		return
	}
	defer userResp.Body.Close()

	var userInfo struct {
		Email         string `json:"email"`
		VerifiedEmail bool   `json:"verified_email"`
	}
	if err := json.NewDecoder(io.LimitReader(userResp.Body, 1<<20)).Decode(&userInfo); err != nil {
		s.clientSafeErrReq(w, r, "OAuth userinfo decode failed", err)
		return
	}
	if !userInfo.VerifiedEmail {
		s.audit(0, "oauth:denied", "unverified email: "+userInfo.Email, r)
		http.Error(w, "Forbidden: email not verified", http.StatusForbidden)
		return
	}

	// Google email allowlist: OAuth is only usable for explicitly allowlisted
	// emails. An empty allowlist denies everyone — otherwise any Google
	// account on the internet could obtain a valid panel session.
	allowlist, _ := s.store.GetConfig("google_allowed_emails")
	if !oauthEmailAllowed(allowlist, userInfo.Email) {
		s.audit(0, "oauth:denied", "email not in allowlist: "+userInfo.Email, r)
		http.Error(w, "Forbidden: email not allowed", http.StatusForbidden)
		return
	}

	// set session using signed cookie
	// Look up user role from DB (default to "user" for new accounts).
	role := "user"
	var oauthUser *db.User
	if u, err := s.store.GetUserByUsername(userInfo.Email); err == nil && u != nil {
		if u.Role == "admin" || u.Role == "user" {
			role = u.Role
		}
		oauthUser = u
	}
	// Enforce MFA for OAuth login using the X-TOTP header only (never query
	// strings, which leak into proxy logs and Referer headers).
	totp := r.Header.Get("X-TOTP")
	// Per-user MFA takes precedence over global MFA.
	if oauthUser != nil && oauthUser.MFAEnabled {
		if totp == "" || !s.auth.ValidateTOTP("user:"+oauthUser.Username, oauthUser.MFASecret, totp) {
			if !s.ratelimit.allow(ip) {
				_ = s.store.AddLoginBlacklist(ip, "repeated oauth mfa failures")
			}
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
	} else {
		// Fall back to global MFA check (cached, refreshed on config write).
		s.mfaCacheMu.RLock()
		mfaEnabled := s.mfaCache.enabled
		mfaSecret := s.mfaCache.secret
		s.mfaCacheMu.RUnlock()
		if mfaEnabled {
			if mfaSecret == "" || !s.auth.ValidateTOTP("global", mfaSecret, totp) {
				if !s.ratelimit.allow(ip) {
					_ = s.store.AddLoginBlacklist(ip, "repeated oauth mfa failures")
				}
				http.Error(w, "Unauthorized", http.StatusUnauthorized)
				return
			}
		}
	}
	source := "oauth"
	if oauthUser != nil {
		source = "db"
	}
	s.auth.SetLoginCookieWithSource(w, r, userInfo.Email, role, source)
	s.ratelimit.reset(ip)
	s.audit(0, "oauth:google", userInfo.Email, r)
	http.Redirect(w, r, "/", http.StatusFound)
}

// --- config ---

// maskSecret obscures a secret for API responses. It never returns the full
// value, including for short secrets (<=8 chars) and empty strings stay empty.
func maskSecret(v string) string {
	if v == "" {
		return ""
	}
	if len(v) <= 8 {
		return "***"
	}
	return v[:2] + "***" + v[len(v)-2:]
}

// configSecretKeys are the /api/config keys whose values are masked on read and
// must never be overwritten by a masked round-trip write.
var configSecretKeys = map[string]bool{
	"telegram_token": true, "cloudflare_token": true,
	"siliconflow_key": true, "google_client_secret": true,
	"telegram_webhook_secret": true, "dingtalk_webhook": true,
}

// oauthEmailAllowed reports whether email may sign in via Google OAuth.
// An empty allowlist denies every email (fail-closed).
func oauthEmailAllowed(allowlist, email string) bool {
	if strings.TrimSpace(email) == "" {
		return false
	}
	for _, e := range strings.Split(allowlist, ",") {
		e = strings.TrimSpace(e)
		if e != "" && strings.EqualFold(e, email) {
			return true
		}
	}
	return false
}

// configWritableKeys strictly allowlists the keys that POST /api/config may
// write. Security-critical keys (mfa_enabled, mfa_secret,
// ssh_key_encryption_key, session cutoff keys, internal tenant_* / defense_*
// keys) must go through dedicated validated endpoints.
var configWritableKeys = map[string]bool{
	"telegram_token":                       true,
	"telegram_chat_id":                     true,
	"telegram_webhook_secret":              true,
	"dingtalk_webhook":                     true,
	"google_client_id":                     true,
	"google_client_secret":                 true,
	"google_allowed_emails":                true,
	"cloudflare_token":                     true,
	"siliconflow_key":                      true,
	"siliconflow_model":                    true,
	"ai_search_enabled":                    true,
	"daily_broadcast_enabled":              true,
	"daily_broadcast_cron":                 true,
	"version_update_notifications_enabled": true,
	"update_repo":                          true,
	"panel_url":                            true,
	"traffic_quota_gb":                     true,
	"dns_auto_sync_enabled":                true,
	"dns_auto_sync_zone_id":                true,
	"dns_auto_sync_domain":                 true,
	"dns_auto_sync_cfg_id":                 true,
}

func validateDingTalkWebhook(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return fmt.Errorf("dingtalk_webhook must be an https://oapi.dingtalk.com URL")
	}
	host := strings.ToLower(u.Hostname())
	if host != "oapi.dingtalk.com" {
		return fmt.Errorf("dingtalk_webhook host must be oapi.dingtalk.com")
	}
	if p := u.Port(); p != "" && p != "443" {
		return fmt.Errorf("dingtalk_webhook port must be 443")
	}
	return nil
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		sess := s.auth.GetSession(r)
		user := s.cfg.Username
		role := "user"
		if sess != nil {
			user = sess.User
			role = sess.Role
		}
		out := map[string]string{"username": user, "role": role, "version": version}
		if role != "admin" {
			for _, k := range []string{"mfa_enabled", "panel_url", "traffic_quota_gb"} {
				v, _ := s.store.GetConfig(k)
				out[k] = v
			}
			jsonOK(w, out)
			return
		}
		// Return all config keys the frontend Settings page expects.
		// Sensitive keys are masked — only first 2 + last 2 chars shown.
		keys := []string{
			"mfa_enabled", "telegram_token", "dingtalk_webhook",
			"google_client_id", "google_client_secret", "google_allowed_emails",
			"cloudflare_token", "siliconflow_key", "siliconflow_model",
			"ai_search_enabled", "telegram_chat_id", "telegram_webhook_secret",
			"daily_broadcast_enabled", "daily_broadcast_cron",
			"version_update_notifications_enabled", "update_repo", "panel_url",
			"traffic_quota_gb", "defense_enabled", "defense_vcn",
		}
		for _, k := range keys {
			v, _ := s.store.GetConfig(k)
			if configSecretKeys[k] {
				out[k] = maskSecret(v)
			} else {
				out[k] = v
			}
		}
		jsonOK(w, out)
	case http.MethodPost:
		if !s.requireAdmin(w, r) {
			return
		}
		var req struct {
			Key   string `json:"key"`
			Value string `json:"value"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			s.apiErr(w, r, "invalid body: ", err)
			return
		}
		if req.Key == "" {
			jsonErr(w, "key required")
			return
		}
		if !configWritableKeys[req.Key] {
			jsonErrStatus(w, "config key is not writable via /api/config", http.StatusBadRequest)
			return
		}
		// A value containing the mask marker is a redacted round-trip from the
		// Settings UI, not a real update — treat it as unchanged so clicking
		// "Save" cannot overwrite the stored secret with "ab***yz".
		if configSecretKeys[req.Key] && strings.Contains(req.Value, "***") {
			jsonOK(w, map[string]string{"status": "ok", "unchanged": "true"})
			return
		}
		if req.Key == "dingtalk_webhook" && strings.TrimSpace(req.Value) != "" {
			req.Value = strings.TrimSpace(req.Value)
			if err := validateDingTalkWebhook(req.Value); err != nil {
				jsonErr(w, err.Error())
				return
			}
		}
		if req.Key == "dns_auto_sync_zone_id" && strings.TrimSpace(req.Value) != "" && !validZoneID(strings.TrimSpace(req.Value)) {
			jsonErr(w, "invalid zone id")
			return
		}
		if req.Key == "dns_auto_sync_domain" && strings.TrimSpace(req.Value) != "" && !validDNSName(strings.TrimSpace(req.Value)) {
			jsonErr(w, "invalid dns domain")
			return
		}
		if err := s.store.SetConfig(req.Key, req.Value); err != nil {
			s.apiErr(w, r, "set config: ", err)
			return
		}
		s.audit(0, "config:set", req.Key, r)
		jsonOK(w, map[string]string{"status": "ok"})
	default:
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
	}
}

// --- csrf token ---

func (s *Server) handleCSRFToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	sess := s.auth.GetSession(r)
	if sess == nil || sess.CSRFToken == "" {
		http.Error(w, "No CSRF token available", http.StatusNotFound)
		return
	}
	jsonOK(w, map[string]string{"csrf_token": sess.CSRFToken})
}

// --- mfa ---

func (s *Server) handleMFASetup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	s.mfaCacheMu.RLock()
	enabled := s.mfaCache.enabled
	curSecret := s.mfaCache.secret
	s.mfaCacheMu.RUnlock()
	if enabled && curSecret != "" {
		if !s.mfaLimiter.allow(extractIP(r) + "|global") {
			jsonErrStatus(w, "too many MFA attempts, try again later", http.StatusTooManyRequests)
			return
		}
		var req struct {
			Code string `json:"code"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if !s.auth.ValidateTOTP("global", curSecret, req.Code) {
			jsonErr(w, "valid current TOTP code required to reset MFA")
			return
		}
	}
	secret := auth.GenerateMFA()
	s.setConfig("mfa_enabled", "false")
	s.setConfig("mfa_secret", secret)
	uri := auth.TOTPURI(secret, s.cfg.Username, "oci-helper")
	s.audit(0, "mfa:setup", "generated new secret", r)
	jsonOK(w, map[string]string{"secret": secret, "uri": uri})
}

func (s *Server) handleMFAVerify(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.mfaLimiter.allow(extractIP(r) + "|global") {
		jsonErrStatus(w, "too many MFA attempts, try again later", http.StatusTooManyRequests)
		return
	}
	var req struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.apiErr(w, r, "invalid body: ", err)
		return
	}
	s.mfaCacheMu.RLock()
	secret := s.mfaCache.secret
	s.mfaCacheMu.RUnlock()
	if secret == "" {
		jsonErr(w, "MFA not set up, call /api/mfa/setup first")
		return
	}
	if !s.auth.ValidateTOTP("global", secret, req.Code) {
		jsonErr(w, "invalid code")
		return
	}
	s.setConfig("mfa_enabled", "true")
	s.audit(0, "mfa:enabled", "", r)
	jsonOK(w, map[string]string{"status": "ok"})
}

func (s *Server) handleMFADisable(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.mfaLimiter.allow(extractIP(r) + "|global") {
		jsonErrStatus(w, "too many MFA attempts, try again later", http.StatusTooManyRequests)
		return
	}
	var req struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.apiErr(w, r, "invalid body: ", err)
		return
	}
	s.mfaCacheMu.RLock()
	secret := s.mfaCache.secret
	s.mfaCacheMu.RUnlock()
	if secret == "" || !s.auth.ValidateTOTP("global", secret, req.Code) {
		jsonErr(w, "valid TOTP code required to disable MFA")
		return
	}
	s.setConfig("mfa_enabled", "false")
	s.audit(0, "mfa:disabled", "", r)
	jsonOK(w, map[string]string{"status": "ok"})
}

// --- tenants ---

// --- metrics ---

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	tenantID, _ := strconv.ParseInt(r.URL.Query().Get("tenant_id"), 10, 64)
	instanceID := r.URL.Query().Get("instance_id")
	if instanceID == "" {
		jsonErr(w, "instance_id required")
		return
	}
	compID := compositeInstanceID(tenantID, instanceID)
	instDB, err := s.store.GetInstanceByID(compID)
	if err == nil && instDB != nil && instDB.TenantID != 0 && instDB.TenantID != tenantID {
		jsonErr(w, "instance does not belong to the selected tenant")
		return
	}
	client, _, ok := s.ociClientFromQuery(w, r)
	if !ok {
		return
	}
	if instDB != nil && instDB.Region != "" {
		client.SetRegion(instDB.Region)
	}
	ocid := bareOCID(instanceID)
	if !ociclient.ValidOCID(ocid) {
		jsonErr(w, "invalid instance_id")
		return
	}
	inst, err := client.GetInstance(r.Context(), ocid)
	if err != nil {
		s.apiErr(w, r, "get instance: ", err)
		return
	}
	metrics, err := client.GetMetrics(r.Context(), *inst.CompartmentId, ocid)
	if err != nil {
		s.apiErr(w, r, "metrics: ", err)
		return
	}
	jsonOK(w, metrics)
}

// --- reference data ---

func (s *Server) ociClientFromQuery(w http.ResponseWriter, r *http.Request) (*ociclient.Client, *db.Tenant, bool) {
	tenantID, _ := strconv.ParseInt(r.URL.Query().Get("tenant_id"), 10, 64)
	t, err := s.store.GetTenant(tenantID)
	if err != nil || t == nil {
		jsonErr(w, "tenant not found")
		return nil, nil, false
	}
	client, err := s.clientFor(t)
	if err != nil {
		s.apiErr(w, r, "oci client: ", err)
		return nil, nil, false
	}
	return client, t, true
}

func (s *Server) handleListImages(w http.ResponseWriter, r *http.Request) {
	client, t, ok := s.ociClientFromQuery(w, r)
	if !ok {
		return
	}
	osFilter := r.URL.Query().Get("os")
	if osFilter == "" {
		osFilter = "Oracle Linux"
	}
	images, err := client.ListImages(r.Context(), t.TenancyOCID, osFilter)
	if err != nil {
		s.apiErr(w, r, "list images: ", err)
		return
	}
	jsonOK(w, images)
}

func (s *Server) handleListShapes(w http.ResponseWriter, r *http.Request) {
	client, t, ok := s.ociClientFromQuery(w, r)
	if !ok {
		return
	}
	imageID := r.URL.Query().Get("image_id")
	if imageID == "" {
		jsonErr(w, "image_id required")
		return
	}
	shapes, err := client.ListShapes(r.Context(), t.TenancyOCID, imageID)
	if err != nil {
		s.apiErr(w, r, "list shapes: ", err)
		return
	}
	jsonOK(w, shapes)
}

func (s *Server) handleListVCNs(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodDelete {
		return // handled by handleVCNByID wildcard route
	}
	client, t, ok := s.ociClientFromQuery(w, r)
	if !ok {
		return
	}
	vcns, err := client.ListVCNs(r.Context(), t.TenancyOCID)
	if err != nil {
		s.apiErr(w, r, "list vcns: ", err)
		return
	}

	// In-memory pagination
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	size, _ := strconv.Atoi(r.URL.Query().Get("size"))
	if size < 1 {
		size = 20
	}
	start := (page - 1) * size
	end := start + size
	if start > len(vcns) {
		start = len(vcns)
	}
	if end > len(vcns) {
		end = len(vcns)
	}

	jsonOK(w, map[string]interface{}{
		"data":  vcns[start:end],
		"total": len(vcns),
		"page":  page,
		"size":  size,
	})
}

func (s *Server) handleListSubnets(w http.ResponseWriter, r *http.Request) {
	client, t, ok := s.ociClientFromQuery(w, r)
	if !ok {
		return
	}
	vcnID := r.URL.Query().Get("vcn_id")
	if vcnID == "" {
		jsonErr(w, "vcn_id required")
		return
	}
	subnets, err := client.ListSubnets(r.Context(), t.TenancyOCID, vcnID)
	if err != nil {
		s.apiErr(w, r, "list subnets: ", err)
		return
	}
	jsonOK(w, subnets)
}

func (s *Server) handleListADs(w http.ResponseWriter, r *http.Request) {
	client, t, ok := s.ociClientFromQuery(w, r)
	if !ok {
		return
	}
	ads, err := client.ListAvailabilityDomains(r.Context(), t.TenancyOCID)
	if err != nil {
		s.apiErr(w, r, "list ads: ", err)
		return
	}
	jsonOK(w, ads)
}

// --- ai ---

func (s *Server) handleAIChat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	stream := r.URL.Query().Get("stream") == "true" || r.Header.Get("Accept") == "text/event-stream"

	apiKey, _ := s.store.GetConfig("siliconflow_key")
	if apiKey == "" {
		jsonErr(w, "siliconflow_key not configured")
		return
	}

	var req struct {
		SessionID      string           `json:"session_id"`
		Model          string           `json:"model"`
		EnableInternet *bool            `json:"enable_internet"`
		Message        string           `json:"message"`
		Messages       []ai.ChatMessage `json:"messages"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.apiErr(w, r, "invalid body: ", err)
		return
	}

	model := req.Model
	if model == "" {
		model, _ = s.store.GetConfig("siliconflow_model")
	}
	client := ai.New(apiKey, model)

	// Optionally search DuckDuckGo for context
	searchEnabled, _ := s.store.GetConfig("ai_search_enabled")
	useInternet := req.EnableInternet != nil && *req.EnableInternet
	if req.EnableInternet == nil {
		useInternet = searchEnabled == "true"
	}
	// Session mode: server-side history, like the Java original. The cache key
	// is scoped to the authenticated user so a client-supplied session_id
	// cannot read or overwrite another user's conversation.
	var convKey string
	var history []ai.ChatMessage
	var userMsg ai.ChatMessage
	if req.SessionID != "" && req.Message != "" {
		sess := s.auth.GetSession(r)
		user := ""
		if sess != nil {
			user = sess.User
		}
		convKey = conversationKey(user, req.SessionID)
		history = s.loadConversation(convKey)
		userMsg = ai.ChatMessage{Role: "user", Content: req.Message}
		req.Messages = append(append([]ai.ChatMessage(nil), history...), userMsg)
	}
	if useInternet && len(req.Messages) > 0 {
		lastMsg := req.Messages[len(req.Messages)-1].Content
		if searchResults, err := ai.Search(lastMsg); err == nil && len(searchResults) > 0 {
			req.Messages = append([]ai.ChatMessage{
				{Role: "system", Content: "=== SEARCH CONTEXT START ===\n" + searchResults + "\n=== SEARCH CONTEXT END ==="},
			}, req.Messages...)
		}
	}

	if stream {
		// The server's 60s WriteTimeout would hard-cut long streamed replies
		// (deep reasoning models can stream for minutes); clear the write
		// deadline for this response — disconnects are driven by the client.
		if rc := http.NewResponseController(w); rc != nil {
			_ = rc.SetWriteDeadline(time.Time{})
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		flusher, ok := w.(http.Flusher)
		if !ok {
			jsonErr(w, "streaming not supported")
			return
		}
		ch, err := client.ChatStream(r.Context(), req.Messages)
		if err != nil {
			s.logf(r, "ai stream: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprintf(w, "event: error\ndata: ai stream failed\n\n")
			flusher.Flush()
			return
		}
		var streamText strings.Builder
		for token := range ch {
			streamText.WriteString(token)
			// Frame multi-line tokens safely per SSE spec to avoid event injection.
			safe := strings.ReplaceAll(token, "\r\n", "\n")
			safe = strings.ReplaceAll(safe, "\r", "\n")
			for _, line := range strings.Split(safe, "\n") {
				fmt.Fprintf(w, "data: %s\n", line)
			}
			fmt.Fprintf(w, "\n")
			flusher.Flush()
		}
		if convKey != "" && streamText.Len() > 0 {
			s.saveConversation(convKey, append(append([]ai.ChatMessage(nil), history...), userMsg,
				ai.ChatMessage{Role: "assistant", Content: streamText.String()}))
		}
		fmt.Fprintf(w, "data: [DONE]\n\n")
		flusher.Flush()
		return
	}

	resp, err := client.Chat(req.Messages)
	if err != nil {
		s.apiErr(w, r, "ai: ", err)
		return
	}
	if convKey != "" {
		s.saveConversation(convKey, append(append([]ai.ChatMessage(nil), history...), userMsg,
			ai.ChatMessage{Role: "assistant", Content: resp}))
	}
	jsonOK(w, map[string]string{"reply": resp})
}

// --- shell ---

func (s *Server) handleShell(w http.ResponseWriter, r *http.Request) {
	instanceID := strings.TrimPrefix(r.URL.Path, "/api/shell/")
	instanceID = strings.TrimSuffix(instanceID, "/")

	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	tenantID, _ := strconv.ParseInt(r.URL.Query().Get("tenant_id"), 10, 64)
	client, _, ok := s.clientForInstance(tenantID, instanceID, w)
	if !ok {
		return
	}

	// get instance to verify it exists
	inst, err := client.GetInstance(r.Context(), bareOCID(instanceID))
	if err != nil {
		s.apiErr(w, r, "get instance: ", err)
		return
	}

	jsonOK(w, map[string]interface{}{
		"instanceId":   instanceID,
		"instanceName": strOr(inst.DisplayName, ""),
		"state":        string(inst.LifecycleState),
		"message":      "Instance console access. Use OCI Console Connections API for interactive SSH/terminal.",
	})
}

// --- telegram ---

func (s *Server) audit(tenantID int64, action, detail string, r *http.Request) {
	ip := ""
	if r != nil {
		ip = extractIP(r)
	}
	log := &db.AuditLog{
		TenantID: tenantID,
		Action:   action,
		Detail:   detail,
		IP:       strings.TrimSpace(ip),
	}
	// Hold the read lock across the send; closeAudit takes the write lock, so
	// a send after close is impossible (it is dropped instead of panicking).
	s.auditMu.RLock()
	defer s.auditMu.RUnlock()
	if s.auditClosed {
		return
	}
	select {
	case s.auditCh <- log:
	default:
		// Channel full — drop audit entry rather than blocking the request.
		slog.Warn("audit channel full, dropping entry", "action", action)
	}
}

// flushAuditLogs drains the audit channel and writes entries to the DB.
func (s *Server) flushAuditLogs() {
	for log := range s.auditCh {
		s.store.AddAudit(log)
	}
}

func isTrustedProxy(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	// Explicit allowlist (OCI_TRUSTED_PROXIES) takes precedence. When set,
	// only those networks may supply X-Forwarded-For / X-Real-IP.
	if len(trustedProxyNets) > 0 {
		for _, n := range trustedProxyNets {
			if n.Contains(ip) {
				return true
			}
		}
		return false
	}
	return ip.IsLoopback()
}

// trustedProxyNets holds the parsed OCI_TRUSTED_PROXIES entries. It is set
// once during Server construction and treated as read-only afterwards.
var trustedProxyNets []*net.IPNet

// buildTrustedProxies parses CIDR or bare IP entries into networks.
func buildTrustedProxies(specs []string) []*net.IPNet {
	var out []*net.IPNet
	for _, s := range specs {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if !strings.Contains(s, "/") {
			if strings.Contains(s, ":") {
				s += "/128"
			} else {
				s += "/32"
			}
		}
		if _, n, err := net.ParseCIDR(s); err == nil {
			out = append(out, n)
		}
	}
	return out
}

func maskIP(s string) string {
	ip := net.ParseIP(s)
	if ip == nil {
		return s
	}
	if ip.To4() != nil {
		v4 := ip.To4()
		return fmt.Sprintf("%d.%d.%d.***", v4[0], v4[1], v4[2])
	}
	// IPv6: mask the last 80 bits (last 5 hex groups)
	s6 := ip.String()
	parts := strings.Split(s6, ":")
	if len(parts) >= 3 {
		parts[len(parts)-1] = "****"
		parts[len(parts)-2] = "****"
	}
	return strings.Join(parts, ":")
}

// --- key file management ---

// --- Phase 1 stubs (implemented in later phases) ---

func strOr(p *string, fallback string) string {
	if p != nil {
		return *p
	}
	return fallback
}

func ptrFloat(p *float32, fallback float32) float32 {
	if p != nil {
		return *p
	}
	return fallback
}

func ptrInt64(p *int64, fallback int64) int64 {
	if p != nil {
		return *p
	}
	return fallback
}

func checkTCPPort(ip string, port int, timeout time.Duration) bool {
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(ip, strconv.Itoa(port)), timeout)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

func jsonOK(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("[json] encode response: %v", err)
	}
}

func jsonErr(w http.ResponseWriter, msg string) {
	jsonErrStatus(w, msg, http.StatusBadRequest)
}

func jsonErrStatus(w http.ResponseWriter, msg string, status int) {
	if sw, ok := w.(*statusWriter); ok && sw.r != nil {
		log.Printf("[%s] ERROR: %s", requestID(sw.r), msg)
	} else {
		log.Printf("ERROR: %s", msg)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(map[string]string{"error": msg}); err != nil {
		log.Printf("[json] encode error response: %v", err)
	}
}

// clientSafeErr logs the full error server-side (with request ID) and
// returns a sanitized message to the client. Use this instead of
// s.apiErr(w, r, "prefix: ", err) when err comes from the OCI SDK,
// OS filesystem, or any external system that may leak paths or tenancy
// details in its error strings.
func (s *Server) clientSafeErr(w http.ResponseWriter, publicMsg string, err error) {
	s.clientSafeErrReq(w, nil, publicMsg, err)
}

// clientSafeErrReq is clientSafeErr with the request attached so the server log
// line carries the same req_id as the surrounding request log.
func (s *Server) clientSafeErrReq(w http.ResponseWriter, r *http.Request, publicMsg string, err error) {
	if r != nil {
		s.logf(r, "%s: %v", publicMsg, err)
	} else {
		log.Printf("[api] %s: %v", publicMsg, err)
	}
	jsonErr(w, publicMsg)
}

// apiErr logs the underlying error (with the request ID) and returns only the
// public message to the client, so internal details — filesystem paths, SQL
// errors, OCI request IDs — are never disclosed. Prefer this over
// s.apiErr(w, r, "context: ", err).
func (s *Server) apiErr(w http.ResponseWriter, r *http.Request, publicMsg string, err error) {
	publicMsg = strings.TrimRight(publicMsg, ": ")
	if publicMsg == "" {
		publicMsg = "internal error"
	}
	if r != nil {
		s.logf(r, "%s: %v", publicMsg, err)
	} else {
		log.Printf("[api] %s: %v", publicMsg, err)
	}
	jsonErr(w, publicMsg)
}

// setConfig calls s.store.SetConfig and logs a warning on failure.
// Use this instead of silently discarding SetConfig errors.
func (s *Server) setConfig(key, value string) {
	if err := s.store.SetConfig(key, value); err != nil {
		log.Printf("[config] SetConfig(%s): %v", key, err)
	}
	if key == "mfa_enabled" || key == "mfa_secret" {
		s.refreshMFACache()
	}
}

// ── G14: AI Chat Cache Clear ────────────────────────────────────────────

func (s *Server) handleAIChatCacheClear(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	sessionID := r.URL.Query().Get("session_id")
	sess := s.auth.GetSession(r)
	user := ""
	if sess != nil {
		user = sess.User
	}
	s.conversationCacheMu.Lock()
	var cleared int
	switch {
	case sessionID != "":
		key := conversationKey(user, sessionID)
		if _, ok := s.conversationCache[key]; ok {
			delete(s.conversationCache, key)
			cleared = 1
		}
	case sess != nil && sess.Role == "admin":
		cleared = len(s.conversationCache)
		s.conversationCache = make(map[string]conversationEntry)
	case user != "":
		prefix := user + "\x00"
		for key := range s.conversationCache {
			if strings.HasPrefix(key, prefix) {
				delete(s.conversationCache, key)
				cleared++
			}
		}
	default:
		s.conversationCacheMu.Unlock()
		jsonErrStatus(w, "admin access required to clear all conversations", http.StatusForbidden)
		return
	}
	s.conversationCacheMu.Unlock()
	s.audit(0, "ai:cache-clear", fmt.Sprintf("cleared %d conversations (session=%s)", cleared, sessionID), r)
	jsonOK(w, map[string]interface{}{"status": "ok", "cleared": cleared})
}

// conversationCacheCleanup periodically evicts expired conversation entries
// and enforces the maximum entry cap to prevent unbounded memory growth.
func (s *Server) conversationCacheCleanup() {
	ticker := time.NewTicker(30 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopping:
			return
		case <-ticker.C:
			s.conversationCacheMu.Lock()
			cutoff := time.Now().Add(-conversationTTL)
			for k, v := range s.conversationCache {
				if v.lastAccess.Before(cutoff) {
					delete(s.conversationCache, k)
				}
			}
			// Enforce max entries: evict oldest-accessed if over cap.
			if len(s.conversationCache) > maxConversationEntries {
				type kv struct {
					k string
					t time.Time
				}
				var entries []kv
				for k, v := range s.conversationCache {
					entries = append(entries, kv{k, v.lastAccess})
				}
				for i := 0; i < len(entries)-1; i++ {
					for j := i + 1; j < len(entries); j++ {
						if entries[j].t.Before(entries[i].t) {
							entries[i], entries[j] = entries[j], entries[i]
						}
					}
				}
				for i := 0; i < len(entries)-maxConversationEntries; i++ {
					delete(s.conversationCache, entries[i].k)
				}
			}
			s.conversationCacheMu.Unlock()
		}
	}
}

// ── Admin: IP Blacklist ──────────────────────────────────────────────────

func (s *Server) handleAdminBlacklistList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	entries, err := s.store.ListLoginBlacklist()
	if err != nil {
		s.apiErr(w, r, "list login blacklist: ", err)
		return
	}
	if entries == nil {
		entries = []db.LoginBlacklist{}
	}
	jsonOK(w, map[string]interface{}{"data": entries})
}

func (s *Server) handleAdminBlacklistClear(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		IP string `json:"ip"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.apiErr(w, r, "invalid body: ", err)
		return
	}
	var removed bool
	if req.IP == "" {
		s.ratelimit.clearBlockedIP("")
		entries, _ := s.store.ListLoginBlacklist()
		for _, e := range entries {
			_, _ = s.store.RemoveLoginBlacklist(e.IP)
		}
		s.audit(0, "blacklist:clear-all", "all blocked IPs cleared", r)
		jsonOK(w, map[string]interface{}{"status": "ok", "cleared": "all"})
		return
	}
	removed = s.ratelimit.clearBlockedIP(req.IP)
	dbRemoved, _ := s.store.RemoveLoginBlacklist(req.IP)
	if dbRemoved {
		removed = true
	}
	if removed {
		s.audit(0, "blacklist:clear", req.IP, r)
		jsonOK(w, map[string]interface{}{"status": "ok", "ip": req.IP})
	} else {
		jsonOK(w, map[string]interface{}{"status": "not_found", "ip": req.IP})
	}
}
