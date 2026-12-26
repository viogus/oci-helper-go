package handler

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/viogus/oci-helper-go/internal/db"
	"github.com/viogus/oci-helper-go/internal/dingtalk"
	"github.com/viogus/oci-helper-go/internal/geoip"
	"github.com/viogus/oci-helper-go/internal/telegram"
)

// handleHealth is the Docker healthcheck endpoint. Validates database connectivity.
// Used by: docker-compose healthcheck, ./oci-helper health
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	// Verify database is accessible with a short deadline so a busy DB
	// doesn't cause false-negative health checks.
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.store.DB().PingContext(ctx); err != nil {
		log.Printf("[health] db ping failed: %v", err)
		http.Error(w, "db unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, err := w.Write([]byte(`{"status":"ok"}`))
	if err != nil {
		log.Printf("[health] write response: %v", err)
	}
}

func (s *Server) handleGlance(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	var (
		usersCount, tasksCount, regionsCount int64
		tenantsCount, instancesCount         int64
		runningCount                         int64
	)
	// One round trip instead of six on the (serialized) SQLite writer.
	if err := s.store.DB().QueryRow(`SELECT
		(SELECT COUNT(*) FROM users),
		(SELECT COUNT(*) FROM tasks),
		(SELECT COUNT(DISTINCT region) FROM tenants),
		(SELECT COUNT(*) FROM tenants),
		(SELECT COUNT(*) FROM instances),
		(SELECT COUNT(*) FROM instances WHERE state = 'RUNNING')
	`).Scan(&usersCount, &tasksCount, &regionsCount, &tenantsCount, &instancesCount, &runningCount); err != nil {
		log.Printf("[glance] counts: %v", err)
	}

	// Add in-memory task count
	memTasksMu.Lock()
	memTasksCount := len(memTasks)
	memTasksMu.Unlock()

	totalTasks := tasksCount + int64(memTasksCount)
	days := int(time.Since(s.startTime).Hours() / 24)

	// Aggregate cities/map data from ip_data geolocation fields.
	cities := s.glanceCities()

	jsonOK(w, map[string]interface{}{
		"users":            usersCount,
		"tasks":            totalTasks,
		"regions":          regionsCount,
		"days":             days,
		"currentVersion":   version,
		"tenants":          tenantsCount,
		"instances":        instancesCount,
		"runningInstances": runningCount,
		"cities":           cities,
	})
}

func (s *Server) handleTasks(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	keyword := r.URL.Query().Get("keyword")
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	size, _ := strconv.Atoi(r.URL.Query().Get("size"))
	if size < 1 {
		size = 20
	}
	list, total, err := s.store.ListTasksPaginated(keyword, page, size)
	if err != nil {
		s.apiErr(w, r, "list tasks: ", err)
		return
	}
	if list == nil {
		list = []db.Task{}
	}
	jsonOK(w, map[string]interface{}{"data": list, "total": total, "page": page, "size": size})
}

func (s *Server) handleAudit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	keyword := r.URL.Query().Get("keyword")
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	size, _ := strconv.Atoi(r.URL.Query().Get("size"))
	if size < 1 {
		size = 20
	}
	list, total, err := s.store.ListAuditPaginated(keyword, page, size)
	if err != nil {
		s.apiErr(w, r, "list audit: ", err)
		return
	}
	if list == nil {
		list = []db.AuditLog{}
	}
	jsonOK(w, map[string]interface{}{"data": list, "total": total, "page": page, "size": size})
}

func (s *Server) handleTelegramWebhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	token, _ := s.store.GetConfig("telegram_token")
	if token == "" {
		jsonErr(w, "telegram_token not configured")
		return
	}
	// Verify secret token header to prevent unauthorized webhook calls.
	// Set via: https://api.telegram.org/bot<TOKEN>/setWebhook?url=...&secret_token=<value>
	webhookSecret, _ := s.store.GetConfig("telegram_webhook_secret")
	if webhookSecret == "" {
		log.Printf("[telegram] webhook: no secret configured, rejecting request from %s", maskIP(extractIP(r)))
		http.Error(w, "Service Unavailable", http.StatusServiceUnavailable)
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Telegram-Bot-Api-Secret-Token")), []byte(webhookSecret)) != 1 {
		log.Printf("[telegram] webhook: invalid secret token from %s", maskIP(extractIP(r)))
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var update telegram.Update
	if err := json.NewDecoder(r.Body).Decode(&update); err != nil {
		jsonErr(w, "invalid body")
		return
	}

	// Chat-ID allowlist (fail-closed): the bot only acts for the single
	// configured chat. When telegram_chat_id is unset, only /start is answered
	// so an operator can discover the ID; every other message and all callback
	// queries are rejected. This prevents any Telegram user from driving the bot
	// (SSH, terminate, restore) on a deployment that forgot to set the allowlist.
	rawChatID := strings.TrimSpace(mustConfig(s.store, "telegram_chat_id"))
	configured := rawChatID != ""
	allowedChat, _ := strconv.ParseInt(rawChatID, 10, 64)

	var senderChat int64
	var senderChatType string
	if update.CallbackQuery != nil && update.CallbackQuery.Message != nil {
		senderChat = update.CallbackQuery.Message.Chat.ID
		senderChatType = update.CallbackQuery.Message.Chat.Type
	} else if update.Message != nil {
		senderChat = update.Message.Chat.ID
		senderChatType = update.Message.Chat.Type
	}
	if senderChatType != "" && senderChatType != "private" {
		log.Printf("[telegram] webhook: rejecting non-private chat %d (type=%s)", senderChat, senderChatType)
		jsonOK(w, map[string]string{"status": "ignored"})
		return
	}

	bot := telegram.New(token)

	if !configured || allowedChat == 0 || senderChat != allowedChat {
		if !configured && update.Message != nil && strings.TrimSpace(update.Message.Text) == "/start" {
			bot.SendMessage(senderChat, fmt.Sprintf("Your chat ID is %d.\nAdd it to Settings → Telegram chat ID to enable bot commands.", senderChat))
			jsonOK(w, map[string]string{"status": "ok"})
			return
		}
		log.Printf("[telegram] webhook: rejecting update from unauthorized chat %d (allowlist=%q)", senderChat, rawChatID)
		jsonOK(w, map[string]string{"status": "ignored"})
		return
	}

	// Handle callback queries (button clicks)
	if update.CallbackQuery != nil {
		msg := update.CallbackQuery.Message
		if msg == nil {
			log.Printf("[telegram] callback query %s has no message, ignoring", update.CallbackQuery.ID)
			jsonErr(w, "callback message is nil")
			return
		}
		s.handleTGCallback(bot, msg.Chat.ID,
			msg.MessageID,
			update.CallbackQuery.ID, update.CallbackQuery.Data)
		jsonOK(w, map[string]string{"status": "ok"})
		return
	}

	// Handle regular messages
	if update.Message != nil && update.Message.MessageID > 0 {
		chatID := update.Message.Chat.ID
		text := update.Message.Text

		tgVolUpdateMu.Lock()
		_, volWaiting := tgVolUpdateStates[chatID]
		tgVolUpdateMu.Unlock()
		if volWaiting {
			s.tgVolumeUpdate(bot, chatID, text)
			jsonOK(w, map[string]string{"status": "ok"})
			return
		}

		tgCreateMu.Lock()
		_, creating := tgCreateStates[chatID]
		tgCreateMu.Unlock()
		if creating {
			s.tgCreateRespond(bot, chatID, text)
			jsonOK(w, map[string]string{"status": "ok"})
			return
		}

		tgRestoreMu.Lock()
		_, restoring := tgRestoreStates[chatID]
		tgRestoreMu.Unlock()
		if restoring {
			s.tgRestoreRespond(bot, chatID, text)
			jsonOK(w, map[string]string{"status": "ok"})
			return
		}

		tgDefenseMu.Lock()
		defenseSt := tgDefenseStates[chatID]
		inDefense := defenseSt != nil && defenseSt.Step == "cidr"
		tgDefenseMu.Unlock()
		if inDefense {
			cidrs := parseCIDRList(text)
			if len(cidrs) == 0 {
				bot.SendMessage(chatID, "未识别到有效的 CIDR，请每行输入一个（例如 1.2.3.4/32）。")
				jsonOK(w, map[string]string{"status": "ok"})
				return
			}
			tgDefenseMu.Lock()
			cur := tgDefenseStates[chatID]
			if cur == nil || cur != defenseSt || cur.Step != "cidr" {
				tgDefenseMu.Unlock()
				bot.SendMessage(chatID, "会话已过期，请重新选择防御模式。")
				jsonOK(w, map[string]string{"status": "ok"})
				return
			}
			cur.CIDRs = cidrs
			cur.Step = "confirm"
			stCopy := *cur
			stCopy.CIDRs = append([]string(nil), cur.CIDRs...)
			tgDefenseMu.Unlock()
			s.tgDefenseConfirm(bot, chatID, 0, stCopy, false)
			jsonOK(w, map[string]string{"status": "ok"})
			return
		}

		tgSSHMu.Lock()
		sshWaiting := tgSSHStates[chatID]
		tgSSHMu.Unlock()
		if sshWaiting {
			s.tgSSHGenerate(bot, chatID, text)
			jsonOK(w, map[string]string{"status": "ok"})
			return
		}

		tgMFAMu.Lock()
		mfaWaiting := tgMFAStates[chatID]
		tgMFAMu.Unlock()
		if mfaWaiting {
			s.tgMFADisable(bot, chatID, text)
			jsonOK(w, map[string]string{"status": "ok"})
			return
		}

		tgAIWaitingMu.Lock()
		waitingAI := tgAIWaiting[chatID]
		tgAIWaitingMu.Unlock()
		if waitingAI {
			s.tgAIRespond(bot, chatID, text)
			jsonOK(w, map[string]string{"status": "ok"})
			return
		}

		switch {
		case text == "/start":
			kb := tgMainKeyboard()
			bot.SendKeyboard(chatID, "oci-helper Bot — Main Menu\nSelect an option:", kb)
		case strings.HasPrefix(text, "/ssh_config "):
			s.tgSSHConfig(bot, chatID, text)
		case strings.HasPrefix(text, "/ssh "):
			s.tgSSHExec(bot, chatID, text)
		case text == "/instances":
			s.tgSendInstanceList(bot, chatID, 0, 0)
		case text == "/tasks":
			s.tgSendTaskList(bot, chatID, 0, 0)
		case text == "/status":
			tenants, _ := s.store.ListTenants()
			instances, _ := s.store.ListInstances(0)
			text := fmt.Sprintf("📊 Statistics\n\nTenants: %d\nInstances: %d", len(tenants), len(instances))
			bot.SendMessage(chatID, text)
		default:
			bot.SendMessage(chatID, "Unknown command. Use /start for main menu.")
		}
	}

	jsonOK(w, map[string]string{"status": "ok"})
}

func (s *Server) handleLimits(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		TenantID    int64  `json:"tenant_id"`
		Region      string `json:"region"`
		ServiceName string `json:"service_name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.apiErr(w, r, "invalid body: ", err)
		return
	}
	if req.TenantID == 0 {
		jsonErr(w, "tenant_id required")
		return
	}
	tenant, err := s.store.GetTenant(req.TenantID)
	if err != nil || tenant == nil {
		jsonErr(w, "tenant not found")
		return
	}
	// Use specified region or tenant default.
	if req.Region != "" {
		tenant.Region = req.Region
	}
	client, err := s.clientFor(tenant)
	if err != nil {
		s.apiErr(w, r, "oci client: ", err)
		return
	}
	limits, err := client.GetLimits(r.Context(), tenant.Region, req.ServiceName)
	if err != nil {
		s.apiErr(w, r, "get limits: ", err)
		return
	}
	jsonOK(w, map[string]interface{}{
		"total": len(limits),
		"items": limits,
	})
}

// GET /api/limits/services?tenant_id=X&region=Y
func (s *Server) handleLimitsServices(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	tenantID, _ := strconv.ParseInt(r.URL.Query().Get("tenant_id"), 10, 64)
	region := r.URL.Query().Get("region")
	if tenantID == 0 || region == "" {
		jsonErr(w, "tenant_id and region required")
		return
	}
	tenant, err := s.store.GetTenant(tenantID)
	if err != nil || tenant == nil {
		jsonErr(w, "tenant not found")
		return
	}
	tenant.Region = region
	client, err := s.clientFor(tenant)
	if err != nil {
		s.apiErr(w, r, "oci client: ", err)
		return
	}
	services, err := client.ListServices(r.Context())
	if err != nil {
		s.apiErr(w, r, "list services: ", err)
		return
	}
	jsonOK(w, services)
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	tailStr := r.URL.Query().Get("tail")
	tail := 100
	if n, err := strconv.Atoi(tailStr); err == nil && n > 0 && n <= 1000 {
		tail = n
	}

	// Try to read from configured log file.
	// Resolve symlinks and validate the path is within an allowed directory.
	logFile := s.cfg.LogFile
	if logFile == "" {
		logFile = os.Getenv("OCI_LOG_FILE")
	}
	if logFile != "" {
		resolvedLog, ok := s.resolveAllowedLogFile(logFile)
		if !ok {
			jsonErr(w, "log file outside allowed directories")
			return
		}
		if lines, truncated, ok := readBoundedLogTail(resolvedLog, tail, 1<<20); ok {
			resp := map[string]interface{}{
				"lines": lines,
				"tail":  tail,
				"file":  logFile,
			}
			if truncated {
				resp["truncated"] = true
			}
			jsonOK(w, resp)
			return
		}
	}

	// Fallback: try standard log locations with the same containment & size caps.
	altPaths := []string{"/var/log/oci-helper.log", "/app/oci-helper/oci-helper.log"}
	for _, p := range altPaths {
		resolvedAlt, ok := s.resolveAllowedLogFile(p)
		if !ok {
			continue
		}
		if lines, truncated, ok := readBoundedLogTail(resolvedAlt, tail, 1<<20); ok && len(lines) > 0 {
			resp := map[string]interface{}{
				"lines": lines,
				"tail":  tail,
				"file":  p,
			}
			if truncated {
				resp["truncated"] = true
			}
			jsonOK(w, resp)
			return
		}
	}

	// No log file found — return docker hint
	jsonOK(w, map[string]interface{}{
		"lines": []string{"No log file found. Set OCI_LOG_FILE env var, or use: docker logs oci-helper"},
		"tail":  tail,
	})
}

func (s *Server) handleIPInfo(w http.ResponseWriter, r *http.Request) {
	// Support querying an arbitrary IP, or default to the caller's IP.
	targetIP := r.URL.Query().Get("ip")
	if targetIP == "" {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			host = r.RemoteAddr
		}
		targetIP = host
	}
	// Endpoint is public — validate the IP before any upstream call so
	// unauthenticated callers cannot use this as an ip-api.com proxy or
	// inject into the upstream URL.
	if net.ParseIP(targetIP) == nil {
		jsonErr(w, "invalid ip parameter")
		return
	}
	// Rate-limit per caller and cache results so this public endpoint cannot be
	// used to amplify traffic to the free geolocation providers.
	if !s.ipInfoLimiter.allow(extractIP(r)) {
		jsonErrStatus(w, "too many requests", http.StatusTooManyRequests)
		return
	}
	// Match the frontend contract (IpInfo.vue): always include the resolved
	// IP and the X-Forwarded-For chain alongside the geolocation fields.
	info := map[string]interface{}{
		"ip":        targetIP,
		"forwarded": r.Header.Get("X-Forwarded-For"),
	}
	result, ok := s.cachedIPInfo(targetIP)
	if !ok {
		if s.geoLimiter != nil && !s.geoLimiter.allow() {
			jsonErrStatus(w, "rate limit exceeded", http.StatusTooManyRequests)
			return
		}
		var err error
		result, err = geoip.Lookup(targetIP)
		if err != nil {
			info["error"] = "geolocation lookup failed"
			jsonOK(w, info)
			return
		}
		s.storeIPInfo(targetIP, result)
	}
	info["lat"] = result.Lat
	info["lng"] = result.Lng
	info["country"] = result.Country
	info["area"] = result.Area
	info["city"] = result.City
	info["org"] = result.Org
	info["asn"] = result.Asn
	jsonOK(w, info)
}

// --- DingTalk Notifications ---

func (s *Server) handleDingTalkNotify(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	webhookURL, _ := s.store.GetConfig("dingtalk_webhook")
	if webhookURL == "" {
		jsonErr(w, "dingtalk_webhook not configured")
		return
	}
	if err := validateDingTalkWebhook(webhookURL); err != nil {
		jsonErr(w, "invalid dingtalk_webhook configuration")
		return
	}
	var req struct {
		Content string `json:"content"`
		Title   string `json:"title"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.apiErr(w, r, "invalid body: ", err)
		return
	}
	bot := dingtalk.New(webhookURL)
	if req.Title != "" {
		if err := bot.SendMarkdown(req.Title, req.Content); err != nil {
			s.apiErr(w, r, "dingtalk: ", err)
			return
		}
	} else {
		if err := bot.SendText(req.Content); err != nil {
			s.apiErr(w, r, "dingtalk: ", err)
			return
		}
	}
	detail := req.Content
	if len(detail) > 200 {
		detail = detail[:200]
	}
	s.audit(0, "dingtalk:notify", detail, r)
	jsonOK(w, map[string]string{"status": "ok"})
}

func (s *Server) handleDingTalkTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	webhookURL, _ := s.store.GetConfig("dingtalk_webhook")
	if webhookURL == "" {
		jsonErr(w, "dingtalk_webhook not configured")
		return
	}
	if err := validateDingTalkWebhook(webhookURL); err != nil {
		jsonErr(w, "invalid dingtalk_webhook configuration")
		return
	}
	bot := dingtalk.New(webhookURL)
	if err := bot.SendText("oci-helper DingTalk notification test"); err != nil {
		s.apiErr(w, r, "dingtalk test failed: ", err)
		return
	}
	jsonOK(w, map[string]string{"status": "ok"})
}

// --- One-click self-update ---

func (s *Server) handleUpdateCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	// Query GitHub releases for the configured update repo
	type releaseInfo struct {
		TagName     string `json:"tag_name"`
		PublishedAt string `json:"published_at"`
		HTMLURL     string `json:"html_url"`
		Body        string `json:"body"`
	}
	// Require explicit update_repo config. No hardcoded fallback.
	updateRepo, _ := s.store.GetConfig("update_repo")
	if updateRepo == "" {
		jsonOK(w, map[string]string{"error": "update repository not configured"})
		return
	}
	if !validRepoSpec(updateRepo) {
		jsonOK(w, map[string]string{"error": "update repository must be in owner/repo form"})
		return
	}
	url := fmt.Sprintf("https://api.github.com/repos/%s/releases/latest", updateRepo)
	httpClient := &http.Client{Timeout: 15 * time.Second}
	resp, err := httpClient.Get(url)
	if err != nil {
		s.logf(r, "update check failed: %v", err)
		jsonOK(w, map[string]string{"error": "failed to check updates"})
		return
	}
	defer resp.Body.Close()
	var info releaseInfo
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&info); err != nil {
		jsonOK(w, map[string]string{"error": "failed to parse release info"})
		return
	}
	if info.TagName == "" {
		jsonOK(w, map[string]string{"error": "no releases found"})
		return
	}
	jsonOK(w, map[string]interface{}{
		"current_repo": updateRepo,
		"latest":       info.TagName,
		"published_at": info.PublishedAt,
		"html_url":     info.HTMLURL,
		"body":         info.Body,
	})
}

// mustConfig reads a config value, returning "" on error. Convenience for
// call sites that only need the string.
func mustConfig(store *db.Store, key string) string {
	v, _ := store.GetConfig(key)
	return v
}

// validRepoSpec accepts only "owner/repo" with GitHub-safe characters so a
// configured value cannot inject a different host or path into the API URL.
func validRepoSpec(repo string) bool {
	parts := strings.Split(repo, "/")
	if len(parts) != 2 {
		return false
	}
	for _, p := range parts {
		if p == "" || p == "." || p == ".." {
			return false
		}
		for _, c := range p {
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
				(c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.') {
				return false
			}
		}
	}
	return true
}

func (s *Server) handleUpdateNow(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	// Write the same trigger flag the Java original uses; the deployment
	// watcher (or Docker health/entrypoint wrapper) can react to it.
	flagPath := filepath.Join(filepath.Dir(s.cfg.DBPath), "update_version_trigger.flag")
	if err := os.WriteFile(flagPath, []byte(time.Now().Format(time.RFC3339)), 0600); err != nil {
		log.Printf("[update] write trigger flag: %v", err)
	}
	s.audit(0, "update:trigger", "", r)
	jsonOK(w, map[string]interface{}{
		"status":    "triggered",
		"flag_file": flagPath,
		"message":   "Update trigger written. Docker deployments should watch this flag or restart from a new image.",
	})
}

// --- Settings helpers ---

func (s *Server) handleNotifyTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	// Test all configured notification channels
	results := map[string]string{}

	if webhookURL, _ := s.store.GetConfig("dingtalk_webhook"); webhookURL != "" {
		if err := validateDingTalkWebhook(webhookURL); err != nil {
			s.logf(r, "dingtalk notify test rejected invalid webhook")
			results["dingtalk"] = "invalid webhook"
		} else {
			bot := dingtalk.New(webhookURL)
			if err := bot.SendText("oci-helper notification test"); err != nil {
				s.logf(r, "dingtalk notify test failed: %v", err)
				results["dingtalk"] = "failed"
			} else {
				results["dingtalk"] = "ok"
			}
		}
	}
	if token, _ := s.store.GetConfig("telegram_token"); token != "" {
		results["telegram"] = "configured (test via /start in bot)"
	}

	if len(results) == 0 {
		jsonErr(w, "no notification channels configured")
		return
	}
	jsonOK(w, map[string]interface{}{"results": results})
}

// ── G11: Send Captcha ───────────────────────────────────────────────────

var (
	captchaStore   = make(map[string]captchaEntry)
	captchaStoreMu sync.Mutex
)

type captchaEntry struct {
	Code      string
	ExpiresAt time.Time
}

func (s *Server) handleCaptchaSend(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Recipient string `json:"recipient"` // "telegram" or "dingtalk"
		Target    string `json:"target"`    // chat_id or webhook override
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.apiErr(w, r, "invalid body: ", err)
		return
	}
	if req.Recipient == "" {
		jsonErr(w, "recipient required")
		return
	}

	// Resolve and enforce the server-configured destination before generating
	// or storing a code so a caller cannot redirect a termination captcha to
	// their own Telegram chat.
	var (
		storeKey string
		send     func(string) error
	)
	reqTarget := strings.TrimSpace(req.Target)
	switch req.Recipient {
	case "telegram":
		token := strings.TrimSpace(mustConfig(s.store, "telegram_token"))
		configuredChatID := strings.TrimSpace(mustConfig(s.store, "telegram_chat_id"))
		if token == "" || configuredChatID == "" {
			jsonErr(w, "no notification channel configured")
			return
		}
		if reqTarget != "" && reqTarget != configuredChatID {
			jsonErrStatus(w, "captcha target does not match configured telegram_chat_id", http.StatusForbidden)
			return
		}
		chatID, err := strconv.ParseInt(configuredChatID, 10, 64)
		if err != nil {
			s.apiErr(w, r, "invalid telegram chat_id: ", err)
			return
		}
		bot := telegram.New(token)
		storeKey = configuredChatID
		send = func(msg string) error { return bot.SendMessage(chatID, msg) }
	case "dingtalk":
		webhookURL := strings.TrimSpace(mustConfig(s.store, "dingtalk_webhook"))
		if webhookURL == "" {
			jsonErr(w, "no notification channel configured")
			return
		}
		if err := validateDingTalkWebhook(webhookURL); err != nil {
			jsonErr(w, "invalid dingtalk_webhook configuration")
			return
		}
		if reqTarget != "" && reqTarget != "dingtalk" {
			jsonErrStatus(w, "captcha target does not match dingtalk", http.StatusForbidden)
			return
		}
		bot := dingtalk.New(webhookURL)
		storeKey = "dingtalk"
		send = func(msg string) error { return bot.SendText(msg) }
	default:
		jsonErr(w, "unknown recipient type: "+req.Recipient+". Use telegram or dingtalk")
		return
	}

	// Generate 6-digit code
	n, err := rand.Int(rand.Reader, big.NewInt(1000000))
	if err != nil {
		s.apiErr(w, r, "generate captcha failed", err)
		return
	}
	code := fmt.Sprintf("%06d", n.Int64())
	message := fmt.Sprintf("Your verification code is: %s (valid for 5 minutes)", code)

	if err := send(message); err != nil {
		s.apiErr(w, r, req.Recipient+" send: ", err)
		return
	}

	// Store only after delivery succeeds (5-minute TTL).
	captchaStoreMu.Lock()
	captchaStore[storeKey] = captchaEntry{
		Code:      code,
		ExpiresAt: time.Now().Add(5 * time.Minute),
	}
	captchaStoreMu.Unlock()

	s.audit(0, "captcha:send", req.Recipient, r)
	jsonOK(w, map[string]string{"status": "ok", "message": "captcha sent"})
}

// verifyCaptcha checks the in-memory captcha store for a matching code.
// Returns true and deletes the entry on success; returns false if missing,
// expired, or mismatched.
// captchaCleanup periodically removes expired captcha entries.
func captchaCleanup(stop <-chan struct{}) {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			captchaStoreMu.Lock()
			now := time.Now()
			for k, v := range captchaStore {
				if now.After(v.ExpiresAt) {
					delete(captchaStore, k)
				}
			}
			captchaStoreMu.Unlock()
		}
	}
}

func verifyCaptcha(target, code string) bool {
	captchaStoreMu.Lock()
	defer captchaStoreMu.Unlock()

	entry, ok := captchaStore[target]
	if !ok {
		return false
	}
	// Always delete the entry after one attempt (single-use).
	delete(captchaStore, target)

	if time.Now().After(entry.ExpiresAt) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(entry.Code), []byte(code)) == 1
}

// ── Glance Cities (IP geolocation map data) ───────────────────────────────

// glanceCity is a single map marker for the dashboard world map.
type glanceCity struct {
	Lat     float64 `json:"lat"`
	Lng     float64 `json:"lng"`
	Country string  `json:"country"`
	Area    string  `json:"area"`
	City    string  `json:"city"`
	Org     string  `json:"org"`
	Asn     string  `json:"asn"`
	Count   int     `json:"count"`
}

func (s *Server) glanceCities() []glanceCity {
	rows, err := s.store.DB().Query(`SELECT lat, lng, country, area, city, org, asn, COUNT(*) as cnt
		FROM ip_data
		WHERE lat != 0 AND lng != 0
		GROUP BY lat, lng
		ORDER BY cnt DESC`)
	if err != nil {
		return nil
	}
	defer rows.Close()

	var cities []glanceCity
	for rows.Next() {
		var c glanceCity
		if err := rows.Scan(&c.Lat, &c.Lng, &c.Country, &c.Area, &c.City, &c.Org, &c.Asn, &c.Count); err != nil {
			continue
		}
		cities = append(cities, c)
	}
	if cities == nil {
		cities = []glanceCity{}
	}
	return cities
}
