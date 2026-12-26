package handler

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	gossh "golang.org/x/crypto/ssh"

	"github.com/viogus/oci-helper-go/internal/db"
)

// wsMessage is the JSON protocol between frontend xterm.js and backend SSH.
type wsMessage struct {
	Type    string `json:"type"`              // "resize", "input", "output", "error", "ready"
	Rows    int    `json:"rows,omitempty"`    // terminal rows (resize)
	Cols    int    `json:"cols,omitempty"`    // terminal cols (resize)
	Data    string `json:"data,omitempty"`    // base64-encoded bytes
	Message string `json:"message,omitempty"` // error/status text
}

// knownHostKeys stores SSH host keys for TOFU (Trust On First Use) verification.
// Keys are scoped to the server process lifetime.
var (
	knownHostKeys   = make(map[string]gossh.PublicKey)
	knownHostKeysMu sync.Mutex
)

// tofuHostKeyCallback returns a HostKeyCallback that implements TOFU:
// accepts the key on first connection, rejects on mismatch thereafter. id must
// identify the endpoint (instance OCID + address), not just the bare IP, so a
// recreated instance does not inherit the old key forever.
func tofuHostKeyCallback(id string) gossh.HostKeyCallback {
	return func(hostname string, remote net.Addr, key gossh.PublicKey) error {
		knownHostKeysMu.Lock()
		defer knownHostKeysMu.Unlock()
		stored, ok := knownHostKeys[id]
		if !ok {
			knownHostKeys[id] = key
			log.Printf("[shell] TOFU: accepted new host key for %s (%s)", id, gossh.FingerprintSHA256(key))
			return nil
		}
		if gossh.FingerprintSHA256(stored) != gossh.FingerprintSHA256(key) {
			return fmt.Errorf("host key mismatch for %s: expected %s, got %s",
				id, gossh.FingerprintSHA256(stored), gossh.FingerprintSHA256(key))
		}
		return nil
	}
}

func sshHostKeyID(inst *db.Instance, host string) string {
	if inst == nil {
		return host
	}
	if inst.OCID != "" {
		return inst.OCID + "|" + host
	}
	return inst.ID + "|" + host
}

// normalizeWSHost normalizes a host[:port] string by lowercasing and stripping
// default ports (80 for http/ws, 443 for https/wss) so reverse-proxy Origin
// checks match across implicit vs explicit default ports.
func normalizeWSHost(scheme, host string) string {
	h, p, err := net.SplitHostPort(host)
	if err != nil {
		return strings.ToLower(strings.TrimSpace(host))
	}
	h = strings.ToLower(strings.TrimSpace(h))
	if (p == "80" && (scheme == "http" || scheme == "ws")) ||
		(p == "443" && (scheme == "https" || scheme == "wss")) {
		return h
	}
	return net.JoinHostPort(h, p)
}

// sameOriginWS requires browser WebSocket upgrades to match the request host
// (normalizing default ports and honoring X-Forwarded-Host from trusted proxies).
// Non-browser clients omitting Origin remain allowed.
func sameOriginWS(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	reqHost := r.Host
	reqScheme := "http"
	hasExplicitScheme := r.TLS != nil
	if r.TLS != nil {
		reqScheme = "https"
	}
	if isTrustedProxy(r.RemoteAddr) {
		if xfh := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Host"), ",")[0]); xfh != "" {
			reqHost = xfh
		}
		if xfp := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto"))); xfp == "http" || xfp == "https" {
			reqScheme = xfp
			hasExplicitScheme = true
		}
	}
	if hasExplicitScheme && scheme != reqScheme {
		return false
	}
	return normalizeWSHost(scheme, u.Host) == normalizeWSHost(reqScheme, reqHost)
}

var shellUpgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 4096,
	CheckOrigin:     sameOriginWS,
}

// sshLoginUsers are the conventional SSH usernames tried in order when no
// explicit username is given. Covers OCI platform images (opc/root/ubuntu)
// plus imported Debian-style images (default user "debian") and AWS-style
// images (default user "admin").
var sshLoginUsers = []string{"opc", "root", "ubuntu", "debian", "admin"}

// userCandidates returns the SSH users to attempt: an explicitly requested
// username is used alone; otherwise the conventional list is tried in order.
func userCandidates(loginUser string) []string {
	if loginUser != "" {
		return []string{loginUser}
	}
	return sshLoginUsers
}

// handleShellWS handles WebSocket upgrade and bridges SSH → browser terminal.
//
// GET /api/shell/ws?tenant_id=X&instance_id=X:ocid&ssh_key_id=X&rows=24&cols=80
// An optional ssh_user param pins the SSH login user (e.g. "debian"); when
// omitted, conventional users (opc/root/ubuntu/debian/admin) are tried.
func (s *Server) handleShellWS(w http.ResponseWriter, r *http.Request) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		http.Error(w, "Upgrade Required", http.StatusUpgradeRequired)
		return
	}
	if !sameOriginWS(r) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	// ── Parse params ──────────────────────────────────────────────────
	tenantID, _ := strconv.ParseInt(r.URL.Query().Get("tenant_id"), 10, 64)
	instanceID := r.URL.Query().Get("instance_id")
	sshKeyID, _ := strconv.ParseInt(r.URL.Query().Get("ssh_key_id"), 10, 64)
	loginUser := strings.TrimSpace(r.URL.Query().Get("ssh_user"))
	rows, _ := strconv.Atoi(r.URL.Query().Get("rows"))
	cols, _ := strconv.Atoi(r.URL.Query().Get("cols"))
	if rows < 1 {
		rows = 24
	}
	if cols < 1 {
		cols = 80
	}

	if tenantID == 0 || instanceID == "" || sshKeyID == 0 {
		jsonErr(w, "tenant_id, instance_id, and ssh_key_id are required")
		return
	}

	// ── Fetch tenant ──────────────────────────────────────────────────
	tenant, err := s.store.GetTenant(tenantID)
	if err != nil || tenant == nil {
		jsonErr(w, "tenant not found")
		return
	}

	// ── Look up instance in local DB for IPs and verify tenant ownership ──
	compID := compositeInstanceID(tenantID, instanceID)
	inst, err := s.store.GetInstanceByID(compID)
	if err != nil || inst == nil {
		jsonErr(w, "instance not found in local DB — sync first")
		return
	}
	if inst.TenantID != 0 && inst.TenantID != tenantID {
		jsonErrStatus(w, "instance does not belong to the selected tenant", http.StatusForbidden)
		return
	}

	// ── Fetch SSH key with private key and verify tenant ownership ────
	sshKey, err := s.store.GetSSHKeyByID(sshKeyID)
	if err != nil || sshKey == nil {
		jsonErr(w, "SSH key not found")
		return
	}
	if sshKey.TenantID != 0 && sshKey.TenantID != tenantID {
		jsonErrStatus(w, "SSH key does not belong to the selected tenant", http.StatusForbidden)
		return
	}
	if sshKey.PrivateKey == "" {
		jsonErr(w, "SSH key has no private key — upload or generate a keypair")
		return
	}

	// ── Decrypt private key ───────────────────────────────────────────
	encKey, err := s.getSSHEncryptionKey()
	if err != nil {
		s.apiErr(w, r, "get encryption key: ", err)
		return
	}
	privPEM, err := decryptSSHPrivateKey(encKey, sshKey.PrivateKey)
	if err != nil {
		s.apiErr(w, r, "decrypt ssh key: ", err)
		return
	}

	// ── Upgrade to WebSocket ──────────────────────────────────────────
	wsConn, err := shellUpgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("[shell] ws upgrade error: %v", err)
		return
	}
	defer wsConn.Close()

	// Clear deadlines on underlying connection for long-lived session
	if nc, ok := wsConn.UnderlyingConn().(interface{ SetDeadline(time.Time) error }); ok {
		nc.SetDeadline(time.Time{})
	}
	wsConn.SetReadLimit(65536)

	// ── Parse key and extract signer (used to log into the instance) ────
	signer, err := gossh.ParsePrivateKey(privPEM)
	if err != nil {
		sendWSError(wsConn, "parse private key: "+err.Error())
		return
	}

	// ── Establish SSH session ─────────────────────────────────────────
	sshClient, cleanup, err := s.connectSSH(r.Context(), tenant, inst, signer, loginUser)
	if err != nil {
		sendWSError(wsConn, "SSH connection failed: "+err.Error())
		return
	}
	defer sshClient.Close()
	if cleanup != nil {
		defer cleanup()
	}

	session, err := sshClient.NewSession()
	if err != nil {
		sendWSError(wsConn, "session open failed: "+err.Error())
		return
	}
	defer session.Close()

	// ── Request PTY ───────────────────────────────────────────────────
	modes := gossh.TerminalModes{
		gossh.ECHO:          1,
		gossh.TTY_OP_ISPEED: 14400,
		gossh.TTY_OP_OSPEED: 14400,
	}
	if err := session.RequestPty("xterm-256color", rows, cols, modes); err != nil {
		sendWSError(wsConn, "PTY request failed: "+err.Error())
		return
	}

	stdinPipe, err := session.StdinPipe()
	if err != nil {
		sendWSError(wsConn, "stdin pipe: "+err.Error())
		return
	}

	stdoutPipe, err := session.StdoutPipe()
	if err != nil {
		sendWSError(wsConn, "stdout pipe: "+err.Error())
		return
	}

	stderrPipe, err := session.StderrPipe()
	if err != nil {
		sendWSError(wsConn, "stderr pipe: "+err.Error())
		return
	}

	// ── Start shell ───────────────────────────────────────────────────
	if err := session.Shell(); err != nil {
		sendWSError(wsConn, "shell start failed: "+err.Error())
		return
	}

	route := "direct"
	if cleanup != nil {
		route = "console-proxy"
	}
	log.Printf("[shell] connected to %s (via=%s user=%s)", inst.Name, route, sshClient.User())
	s.audit(tenantID, "shell:connect", inst.Name+" via="+route, r)

	// Signal ready
	sendWSMessage(wsConn, wsMessage{Type: "ready"})

	// ── Bidirectional I/O bridge ──────────────────────────────────────
	var wg sync.WaitGroup
	var wsWriteMu sync.Mutex
	done := make(chan struct{})
	var closeDone sync.Once

	writeJSON := func(msg wsMessage) error {
		wsWriteMu.Lock()
		defer wsWriteMu.Unlock()
		_ = wsConn.SetWriteDeadline(time.Now().Add(10 * time.Second))
		return wsConn.WriteJSON(msg)
	}

	_ = wsConn.SetReadDeadline(time.Now().Add(60 * time.Second))
	wsConn.SetPongHandler(func(string) error {
		_ = wsConn.SetReadDeadline(time.Now().Add(60 * time.Second))
		return nil
	})

	// Keepalive Ping loop so idle terminal sessions are not dropped.
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer recoverBackground("shell-ws-ping")
		ticker := time.NewTicker(25 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				wsWriteMu.Lock()
				_ = wsConn.SetWriteDeadline(time.Now().Add(10 * time.Second))
				err := wsConn.WriteMessage(websocket.PingMessage, nil)
				wsWriteMu.Unlock()
				if err != nil {
					closeDone.Do(func() { close(done) })
					return
				}
			}
		}
	}()

	// stdout + stderr → WebSocket
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer closeDone.Do(func() { close(done) })
		defer recoverBackground("shell-stdout-to-ws")
		merged := io.MultiReader(stdoutPipe, stderrPipe)
		buf := make([]byte, 4096)
		for {
			n, readErr := merged.Read(buf)
			if n > 0 {
				encoded := base64.StdEncoding.EncodeToString(buf[:n])
				msg := wsMessage{Type: "output", Data: encoded}
				if writeErr := writeJSON(msg); writeErr != nil {
					return
				}
			}
			if readErr != nil {
				closeDone.Do(func() { close(done) })
				return
			}
		}
	}()

	// WebSocket → stdin + resize
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer stdinPipe.Close()
		defer closeDone.Do(func() { close(done) })
		defer recoverBackground("shell-ws-to-stdin")
		for {
			_ = wsConn.SetReadDeadline(time.Now().Add(60 * time.Second))
			_, raw, readErr := wsConn.ReadMessage()
			if readErr != nil {
				closeDone.Do(func() { close(done) })
				return
			}
			var msg wsMessage
			if err := json.Unmarshal(raw, &msg); err != nil {
				continue
			}
			switch msg.Type {
			case "input":
				decoded, err := base64.StdEncoding.DecodeString(msg.Data)
				if err != nil {
					continue
				}
				if _, err := stdinPipe.Write(decoded); err != nil {
					return
				}
			case "resize":
				if msg.Rows > 0 && msg.Cols > 0 {
					session.WindowChange(msg.Rows, msg.Cols)
				}
			}
		}
	}()

	// Wait for either side to close
	select {
	case <-done:
	case <-r.Context().Done():
	}

	// Graceful shutdown
	session.Close()
	wsConn.Close() // unblocks ReadMessage in goroutine 2
	wg.Wait()

	s.audit(tenantID, "shell:disconnect", inst.Name, r)
}

// connectSSH establishes an SSH connection to the instance.
// Tries direct SSH to PublicIP first, then private IP, then OCI Console Connection proxy.
// loginUser pins the SSH username (e.g. "debian"); empty means conventional
// users are tried in order.
// Returns a cleanup function (non-nil only for console proxy path) that the caller
// MUST defer/run when done with the client.
func (s *Server) connectSSH(ctx context.Context, tenant *db.Tenant, inst *db.Instance, signer gossh.Signer, loginUser string) (*gossh.Client, func(), error) {
	config := &gossh.ClientConfig{
		Auth:            []gossh.AuthMethod{gossh.PublicKeys(signer)},
		HostKeyCallback: tofuHostKeyCallback(sshHostKeyID(inst, inst.PublicIP)),
		Timeout:         10 * time.Second,
	}
	users := userCandidates(loginUser)

	// ── Strategy 1: Direct SSH to public IP ───────────────────────────
	if inst.PublicIP != "" {
		for _, user := range users {
			cfg := *config
			cfg.User = user
			client, dialErr := gossh.Dial("tcp", net.JoinHostPort(inst.PublicIP, "22"), &cfg)
			if dialErr == nil {
				return client, nil, nil
			}
		}
		log.Printf("[shell] direct ssh to %s:22 failed (tried %v), trying console proxy", inst.PublicIP, users)
	}

	// ── Strategy 2: Try private IP ────────────────────────────────────
	if inst.PrivateIP != "" && inst.PrivateIP != inst.PublicIP {
		privConfig := *config
		privConfig.HostKeyCallback = tofuHostKeyCallback(sshHostKeyID(inst, inst.PrivateIP))
		for _, user := range users {
			cfg := privConfig
			cfg.User = user
			client, dialErr := gossh.Dial("tcp", net.JoinHostPort(inst.PrivateIP, "22"), &cfg)
			if dialErr == nil {
				return client, nil, nil
			}
		}
	}

	// ── Strategy 3: OCI Console Connection proxy ──────────────────────
	return s.connectViaConsoleProxy(ctx, tenant, inst, config, loginUser)
}

// connectViaConsoleProxy creates an OCI Console Connection and uses it as an SSH tunnel.
// On success, returns the instance SSH client and a cleanup function the caller MUST
// defer/run when done with the client. The cleanup closes the proxy SSH tunnel and
// deletes the OCI console connection.
//
// OCI only accepts ssh-rsa public keys when creating an instance console
// connection (an ed25519/ecdsa key fails with "Invalid ssh public key type"),
// so this path authenticates to the console proxy with a throwaway RSA-2048
// key generated per session. The caller's own signer (config.Auth) is used
// only for the final hop into the instance, against the instance's own
// authorized_keys.
func (s *Server) connectViaConsoleProxy(ctx context.Context, tenant *db.Tenant, inst *db.Instance, config *gossh.ClientConfig, loginUser string) (*gossh.Client, func(), error) {
	client, err := s.clientFor(tenant)
	if err != nil {
		return nil, nil, fmt.Errorf("oci client: %w", err)
	}
	if inst.Region != "" {
		client.SetRegion(inst.Region)
	}

	// Extract instance OCID from composite ID
	instanceOCID := inst.OCID

	// The interactive shell may live for hours, but establishing the console
	// connection should not: bound it and let client disconnects cancel it.
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

	consoleSigner, consolePub, err := newConsoleRSAKey()
	if err != nil {
		return nil, nil, err
	}

	log.Printf("[shell] creating console connection for %s...", inst.Name)
	conn, err := client.CreateConsoleConnection(ctx, instanceOCID, consolePub)
	if err != nil {
		return nil, nil, fmt.Errorf("create console connection: %w", err)
	}

	connID := *conn.Id

	// Build a cleanup function that accumulates resources as we acquire them.
	cleanup := func() {
		delCtx, delCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer delCancel()
		if delErr := client.DeleteConsoleConnection(delCtx, connID); delErr != nil {
			log.Printf("[shell] cleanup console connection %s: %v", connID, delErr)
		}
	}

	log.Printf("[shell] waiting for console connection %s to become active...", connID)
	activeConn, err := client.WaitForConsoleConnectionActive(ctx, connID)
	if err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("console connection not ready: %w", err)
	}

	connStr := ""
	if activeConn.ConnectionString != nil {
		connStr = *activeConn.ConnectionString
	}
	if connStr == "" {
		cleanup()
		return nil, nil, fmt.Errorf("no SSH connection string in console connection")
	}

	proxyInfo, err := parseConsoleConnectionString(connStr)
	if err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("parse connection string: %w", err)
	}

	log.Printf("[shell] console proxy: %s:%d user=%s", proxyInfo.ProxyHost, proxyInfo.ProxyPort, proxyInfo.ProxyUser)

	// SSH to the OCI console proxy, authenticating with the throwaway RSA
	// key registered on the console connection (OCI requires ssh-rsa here).
	proxyConfig := &gossh.ClientConfig{
		User:            proxyInfo.ProxyUser,
		Auth:            []gossh.AuthMethod{gossh.PublicKeys(consoleSigner)},
		HostKeyCallback: tofuHostKeyCallback(sshHostKeyID(inst, "console|"+proxyInfo.ProxyHost)),
		Timeout:         15 * time.Second,
	}

	proxyClient, err := gossh.Dial("tcp", net.JoinHostPort(proxyInfo.ProxyHost, strconv.Itoa(proxyInfo.ProxyPort)), proxyConfig)
	if err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("connect to console proxy: %w", err)
	}

	// Extend cleanup to also close the proxy tunnel.
	prevCleanup := cleanup
	cleanup = func() {
		proxyClient.Close()
		prevCleanup()
	}

	// Use direct-tcpip through the proxy to reach the instance's SSH port.
	// A fresh proxied connection is opened per auth attempt: an SSH handshake
	// failure consumes the underlying TCP stream, so reusing it for the next
	// username would always fail.
	targetAddr := net.JoinHostPort(proxyInfo.TargetHost, strconv.Itoa(proxyInfo.TargetPort))
	consoleConfig := *config
	consoleConfig.HostKeyCallback = tofuHostKeyCallback(sshHostKeyID(inst, "target|"+targetAddr))
	dialTarget := func() (net.Conn, error) {
		conn, derr := proxyClient.Dial("tcp", targetAddr)
		if derr == nil {
			return conn, nil
		}
		// Fall back to the conventional in-instance address if the OCID target
		// is not resolvable through this proxy.
		for _, alt := range []string{"localhost:22", "127.0.0.1:22"} {
			if conn, derr = proxyClient.Dial("tcp", alt); derr == nil {
				return conn, nil
			}
		}
		return nil, derr
	}

	users := userCandidates(loginUser)
	var lastErr error
	for _, user := range users {
		proxyConn, derr := dialTarget()
		if derr != nil {
			lastErr = derr
			continue
		}
		cfg := consoleConfig
		cfg.User = user
		sshConn, chans, reqs, sshErr := gossh.NewClientConn(proxyConn, targetAddr, &cfg)
		if sshErr == nil {
			return gossh.NewClient(sshConn, chans, reqs), cleanup, nil
		}
		lastErr = sshErr
		proxyConn.Close()
	}

	cleanup()
	return nil, nil, fmt.Errorf("all auth attempts through console proxy failed (tried users %v): %w", users, lastErr)
}

// consoleProxyInfo holds parsed OCI console connection proxy details.
type consoleProxyInfo struct {
	ProxyHost  string
	ProxyPort  int
	ProxyUser  string
	TargetHost string
	TargetPort int
}

// newConsoleRSAKey generates a throwaway RSA-2048 keypair used to
// authenticate to the OCI instance-console proxy. OCI rejects every key type
// except ssh-rsa when creating a console connection, so the user's own key
// (often ed25519) must never be submitted there.
func newConsoleRSAKey() (gossh.Signer, string, error) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, "", fmt.Errorf("generate console rsa key: %w", err)
	}
	signer, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		return nil, "", fmt.Errorf("parse console rsa key: %w", err)
	}
	pub := strings.TrimSpace(string(gossh.MarshalAuthorizedKey(signer.PublicKey())))
	return signer, pub, nil
}

// parseConsoleConnectionString extracts proxy info from an OCI ConnectionString.
//
// Format: ssh [options] -o ProxyCommand='ssh -W %h:%p -p 443 ocid1.console...@instance-console.region.oci.oraclecloud.com' [user@]ocid1.instance...
//
// The token after ProxyCommand's quoted value is the real SSH destination.
// OCI uses the instance OCID there — the console proxy resolves it to the
// instance's SSH port. Defaulting to "localhost" (as older code did) makes
// every proxy dial fail with "ssh: rejected: connect failed".
func parseConsoleConnectionString(s string) (*consoleProxyInfo, error) {
	info := &consoleProxyInfo{
		ProxyPort:  443,
		TargetHost: "localhost",
		TargetPort: 22,
	}

	// Extract proxy user@host:port from ProxyCommand='ssh -W %h:%p -p PORT USER@HOST'
	// Pattern: -p <port> <user>@<host>
	proxyCmdStart := strings.Index(s, "ProxyCommand=")
	if proxyCmdStart == -1 {
		return nil, fmt.Errorf("no ProxyCommand in connection string")
	}

	proxyCmd := s[proxyCmdStart:]

	// Find -p <port>
	portIdx := strings.Index(proxyCmd, "-p ")
	if portIdx != -1 {
		rest := proxyCmd[portIdx+3:]
		end := strings.IndexAny(rest, " '\"")
		if end > 0 {
			if p, err := strconv.Atoi(rest[:end]); err == nil {
				info.ProxyPort = p
			}
		}
	}

	// Find user@host
	atIdx := strings.Index(proxyCmd, "@")
	if atIdx == -1 {
		return nil, fmt.Errorf("no @ in proxy command")
	}

	// Walk back from @ to find start of username
	userStart := atIdx - 1
	for userStart >= 0 && proxyCmd[userStart] != ' ' && proxyCmd[userStart] != '\'' && proxyCmd[userStart] != '"' {
		userStart--
	}
	info.ProxyUser = strings.TrimSpace(proxyCmd[userStart+1 : atIdx])

	// Walk forward from @ to find end of host
	hostEnd := atIdx + 1
	for hostEnd < len(proxyCmd) && proxyCmd[hostEnd] != ' ' && proxyCmd[hostEnd] != '\'' && proxyCmd[hostEnd] != '"' {
		hostEnd++
	}
	info.ProxyHost = strings.TrimSpace(proxyCmd[atIdx+1 : hostEnd])

	if info.ProxyHost == "" || info.ProxyUser == "" {
		return nil, fmt.Errorf("could not parse proxy host/user from: %s", proxyCmd)
	}

	// Extract the outer ssh destination ([user@]<target>) that follows the
	// quoted ProxyCommand value — OCI sets it to the instance OCID.
	if target, tport := parseOuterTarget(s, proxyCmdStart); target != "" {
		info.TargetHost = target
		info.TargetPort = tport
	}

	return info, nil
}

// parseOuterTarget scans the ssh command that follows ProxyCommand='...' for
// the destination host, stripping any user@ prefix. A -p <port> in the outer
// command sets the returned port (default 22). Returns "" when nothing
// parseable is found (caller keeps the localhost fallback).
func parseOuterTarget(s string, proxyCmdStart int) (string, int) {
	rest := s[proxyCmdStart+len("ProxyCommand="):]
	// Skip the quoted ProxyCommand value (single or double quotes).
	if len(rest) > 0 && (rest[0] == '\'' || rest[0] == '"') {
		q := rest[0]
		if end := strings.IndexByte(rest[1:], q); end >= 0 {
			rest = rest[end+2:]
		}
	}

	port := 22
	fields := strings.Fields(rest)
	for i := 0; i < len(fields); i++ {
		f := fields[i]
		switch f {
		case "-p":
			if i+1 < len(fields) {
				if p, err := strconv.Atoi(fields[i+1]); err == nil && p > 0 {
					port = p
				}
				i++
			}
			continue
		case "-i", "-o", "-l", "-F", "-J", "-W":
			if i+1 < len(fields) {
				i++
			}
			continue
		}
		if strings.HasPrefix(f, "-") {
			continue
		}
		target := f
		if j := strings.LastIndexByte(target, '@'); j >= 0 {
			target = target[j+1:]
		}
		if target == "" {
			continue
		}
		return target, port
	}
	return "", port
}

// ── WebSocket helpers ────────────────────────────────────────────────────

func sendWSMessage(conn *websocket.Conn, msg wsMessage) {
	if err := conn.WriteJSON(msg); err != nil {
		log.Printf("[shell] ws write error: %v", err)
	}
}

func sendWSError(conn *websocket.Conn, text string) {
	sendWSMessage(conn, wsMessage{Type: "error", Message: text})
}
