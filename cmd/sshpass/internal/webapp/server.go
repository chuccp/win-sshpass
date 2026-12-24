package webapp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"time"

	sshpass "github.com/chuccp/win-sshpass"
)

const (
	webCookieName       = "win_sshpass_web"
	webSessionHeader    = "X-Win-Sshpass-Session"
	webSessionTTL       = 30 * time.Minute
	webSessionCookieAge = 12 * time.Hour
	webMaxRequestBytes  = 1 << 20
	mcpMaxRequestBytes  = 32 << 20
	webMaxUploadBytes   = 1 << 30
	webSyncCaptureLimit = 1 << 20
)

type webExecutor interface {
	ExecCapture(command string) (stdout, stderr string, exitCode int, err error)
	Close() error
}

type webDialFunc func(*sshpass.Config) (webExecutor, error)

func dialWebClient(config *sshpass.Config) (webExecutor, error) {
	// Web sessions are long-lived and shared by terminals, file operations and
	// asynchronous jobs. Config.Timeout is an SDK-wide connection lifetime
	// timer (it closes the underlying SSH client), not a per-request timeout,
	// so never install it on a Web client.
	webConfig := *config
	webConfig.Timeout = 0
	client, err := sshpass.NewClient(&webConfig)
	if err != nil {
		return nil, err
	}
	return &sshpassWebClient{client: client}, nil
}

type webSession struct {
	client    webExecutor
	host      string
	user      string
	parentID  string // cookie value replaced when this session was created
	lastUsed  time.Time
	activeOps int // synchronous requests currently running on this session
	mu        sync.Mutex

	jobsMu        sync.Mutex
	transferJobs  map[string]*mcpTransferJob
	transferOrder []*mcpTransferJob
	commandJobs   map[string]*mcpCommandJob
	commandOrder  []*mcpCommandJob
}

type webApp struct {
	templates *webTemplates
	dial      webDialFunc
	now       func() time.Time
	auto      *sshpass.Config
	// restrictHosts is enabled when listening only on a loopback address.
	// It rejects Host headers outside localhost/loopback, preventing DNS
	// rebinding pages from satisfying sameOrigin with their own domain.
	restrictHosts bool
	allowedHosts  map[string]struct{}

	sessionsMu    sync.Mutex
	sessions      map[string]*webSession
	createMu      sync.Mutex
	autoMu        sync.Mutex
	autoSessionID string
}

func newWebApp(dial webDialFunc) *webApp {
	if dial == nil {
		dial = dialWebClient
	}
	return &webApp{
		templates: mustLoadWebTemplates(),
		dial:      dial,
		now:       time.Now,
		sessions:  make(map[string]*webSession),
	}
}

func (a *webApp) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", a.handleIndex)
	mux.HandleFunc("GET /api/status", a.handleStatus)
	mux.HandleFunc("POST /api/status", a.handleStatusConnect)
	mux.HandleFunc("POST /api/connect", a.handleConnect)
	mux.HandleFunc("POST /api/exec", a.handleExec)
	mux.HandleFunc("POST /api/disconnect", a.handleDisconnect)
	mux.HandleFunc("GET /api/files", a.handleFiles)
	mux.HandleFunc("GET /api/download", a.handleDownload)
	mux.HandleFunc("POST /api/upload", a.handleUpload)
	mux.HandleFunc("POST /api/mkdir", a.handleMkdir)
	mux.HandleFunc("POST /api/delete", a.handleDelete)
	mux.HandleFunc("GET /api/terminal", a.handleTerminal)
	mux.HandleFunc("POST /mcp", a.handleMCP)
	mux.HandleFunc("DELETE /mcp", a.handleMCPDelete)
	mux.Handle("GET /assets/", http.StripPrefix("/assets/", http.FileServerFS(webAssetFS)))
	return a.securityHeaders(mux)
}

func (a *webApp) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.restrictHosts && !isLoopbackHostHeader(r.Host) && !a.hostAllowedByConfig(r.Host) {
			webError(w, "invalid Host header", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'; connect-src 'self' ws: wss:; img-src 'self' data:; base-uri 'none'; frame-ancestors 'none'")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		next.ServeHTTP(w, r)
	})
}

type webIndexData struct {
	Address string
}

func (a *webApp) handleIndex(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := a.templates.execute(w, webIndexData{Address: r.Host}); err != nil {
		http.Error(w, "failed to render page", http.StatusInternalServerError)
	}
}

type webConnectRequest struct {
	Host           string `json:"host"`
	User           string `json:"user"`
	Port           string `json:"port"`
	Password       string `json:"password"`
	KeyPath        string `json:"keyPath"`
	ProxyURL       string `json:"proxyURL"`
	StrictHostKey  bool   `json:"strictHostKey"`
	UseAgent       bool   `json:"useAgent"`
	Timeout        int    `json:"timeout"`
	ConnectTimeout int    `json:"connectTimeout"`
	Retries        int    `json:"retries"`
}

func (r webConnectRequest) config() (*sshpass.Config, error) {
	config := sshpass.NewConfig()
	config.Host = strings.TrimSpace(r.Host)
	if strings.TrimSpace(r.User) != "" {
		config.User = strings.TrimSpace(r.User)
	}
	if strings.TrimSpace(r.Port) != "" {
		config.Port = strings.TrimSpace(r.Port)
	}
	config.Password = r.Password
	config.PasswordSet = true
	config.KeyPath = expandWebPath(strings.TrimSpace(r.KeyPath))
	config.ProxyURL = strings.TrimSpace(r.ProxyURL)
	config.StrictHostKey = r.StrictHostKey
	config.UseAgent = r.UseAgent
	// Timeout is accepted for compatibility with older clients, but Web
	// sessions are long-lived and must not use the SDK's connection-wide
	// timeout. See dialWebClient.
	config.Timeout = 0
	config.ConnectTimeout = max(r.ConnectTimeout, 0)
	config.Retries = max(r.Retries, 0)
	config.Normalize()
	if err := config.Validate(); err != nil {
		return nil, err
	}
	// The Web server keeps the SSH connection open across many unrelated
	// requests, so a connection-lifetime timeout is not safe here.
	config.Timeout = 0
	return config, nil
}

func expandWebPath(path string) string {
	if path != "~" && !strings.HasPrefix(path, "~/") && !strings.HasPrefix(path, `~\`) {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return path
	}
	if path == "~" {
		return home
	}
	return filepath.Join(home, path[2:])
}

func (a *webApp) handleConnect(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		webError(w, "cross-origin request rejected", http.StatusForbidden)
		return
	}
	var request webConnectRequest
	if err := decodeWebJSON(w, r, &request); err != nil {
		webError(w, err.Error(), http.StatusBadRequest)
		return
	}
	config, err := request.config()
	if err != nil {
		webError(w, err.Error(), http.StatusBadRequest)
		return
	}

	if _, err := a.createSession(w, r, config); err != nil {
		webError(w, "SSH connection failed: "+err.Error(), http.StatusBadGateway)
		return
	}
	writeWebJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"host": config.Host,
		"user": config.User,
	})
}

func (a *webApp) handleStatus(w http.ResponseWriter, r *http.Request) {
	a.writeStatus(w, r, false)
}

func (a *webApp) handleStatusConnect(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		webError(w, "cross-origin request rejected", http.StatusForbidden)
		return
	}
	a.writeStatus(w, r, true)
}

func (a *webApp) writeStatus(w http.ResponseWriter, r *http.Request, allowAutoConnect bool) {
	session := a.sessionFromRequest(r)
	if session == nil && allowAutoConnect && a.auto != nil {
		var err error
		session, err = a.ensureAutoSession(w, r)
		if err != nil {
			writeWebJSON(w, http.StatusOK, map[string]any{
				"connected": false,
				"error":     "automatic SSH connection failed: " + err.Error(),
			})
			return
		}
	}
	if session == nil {
		writeWebJSON(w, http.StatusOK, map[string]any{"connected": false})
		return
	}
	writeWebJSON(w, http.StatusOK, map[string]any{
		"connected": true,
		"host":      session.host,
		"user":      session.user,
	})
}

// ensureAutoSession serializes no-token auto-connect requests and reuses the
// current auto-created session. This avoids leaving an orphan session for
// every concurrent first-page load whose requests have no token yet.
func (a *webApp) ensureAutoSession(w http.ResponseWriter, r *http.Request) (*webSession, error) {
	a.autoMu.Lock()
	defer a.autoMu.Unlock()

	a.sessionsMu.Lock()
	id := a.autoSessionID
	a.sessionsMu.Unlock()
	if id != "" {
		if session := a.sessionByID(id); session != nil {
			w.Header().Set(webSessionHeader, id)
			return session, nil
		}
	}
	session, err := a.createSession(w, r, a.auto)
	if err != nil {
		return nil, err
	}
	if newID := w.Header().Get(webSessionHeader); newID != "" {
		a.sessionsMu.Lock()
		a.autoSessionID = newID
		a.sessionsMu.Unlock()
	}
	return session, nil
}

func (a *webApp) createSession(w http.ResponseWriter, r *http.Request, config *sshpass.Config) (*webSession, error) {
	// Serialize session replacement. Concurrent connects can all carry the
	// same old cookie; without this lock each could insert a new session and
	// leave the others orphaned until the TTL sweeper runs.
	a.createMu.Lock()
	defer a.createMu.Unlock()
	sessionID, session, err := a.newSession(config)
	if err != nil {
		return nil, err
	}
	oldID := webSessionToken(r)
	session.parentID = oldID
	var stale []*webSession
	a.sessionsMu.Lock()
	if oldID != "" {
		if old := a.sessions[oldID]; old != nil {
			delete(a.sessions, oldID)
			stale = append(stale, old)
		}
		for id, candidate := range a.sessions {
			if candidate.parentID == oldID {
				delete(a.sessions, id)
				stale = append(stale, candidate)
			}
		}
	}
	a.sessions[sessionID] = session
	a.sessionsMu.Unlock()
	for _, old := range stale {
		old.client.Close()
	}
	// Session tokens are returned in a response header and kept in
	// sessionStorage by the UI. Cookies are shared by all ports on a host, so
	// using one here would expose the session to unrelated localhost services.
	w.Header().Set(webSessionHeader, sessionID)
	// Remove a legacy cookie left by an older build.
	http.SetCookie(w, &http.Cookie{
		Name:     webCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   r.TLS != nil,
		SameSite: http.SameSiteStrictMode,
	})
	return session, nil
}

func (a *webApp) newSession(config *sshpass.Config) (string, *webSession, error) {
	client, err := a.dial(config)
	if err != nil {
		return "", nil, err
	}
	sessionID, err := newWebSessionID()
	if err != nil {
		client.Close()
		return "", nil, errors.New("failed to create web session")
	}
	session := &webSession{
		client:   client,
		host:     config.Host,
		user:     config.User,
		lastUsed: a.now(),
	}
	return sessionID, session, nil
}

func (a *webApp) sessionByID(id string) *webSession {
	if id == "" {
		return nil
	}
	now := a.now()
	a.sessionsMu.Lock()
	session := a.sessions[id]
	var expired *webSession
	if session != nil && now.Sub(session.lastUsed) > webSessionTTL && session.activeOps == 0 && !session.hasActiveJobs() {
		delete(a.sessions, id)
		expired = session
		session = nil
	}
	if session != nil {
		session.lastUsed = now
	}
	a.sessionsMu.Unlock()
	if expired != nil {
		expired.client.Close()
	}
	return session
}

func (j *mcpTransferJob) isRunning() bool {
	j.mu.RLock()
	defer j.mu.RUnlock()
	return j.status == transferRunning
}

func (j *mcpCommandJob) isRunning() bool {
	j.mu.RLock()
	defer j.mu.RUnlock()
	return j.status == commandRunning
}

func (s *webSession) hasActiveJobs() bool {
	s.jobsMu.Lock()
	defer s.jobsMu.Unlock()
	for _, job := range s.transferJobs {
		if job.isRunning() {
			return true
		}
	}
	for _, job := range s.commandJobs {
		if job.isRunning() {
			return true
		}
	}
	return false
}

func (a *webApp) touchSession(id string) bool {
	if id == "" {
		return false
	}
	a.sessionsMu.Lock()
	defer a.sessionsMu.Unlock()
	session := a.sessions[id]
	if session == nil {
		return false
	}
	session.lastUsed = a.now()
	return true
}

// beginSessionOperation protects a synchronous request from the TTL sweeper
// while it is blocked on a long-running SSH/SFTP operation.
func (a *webApp) beginSessionOperation(session *webSession) func() {
	if session == nil {
		return func() {}
	}
	a.sessionsMu.Lock()
	session.activeOps++
	a.sessionsMu.Unlock()
	return func() {
		a.sessionsMu.Lock()
		if session.activeOps > 0 {
			session.activeOps--
		}
		a.sessionsMu.Unlock()
	}
}

func (a *webApp) expireSessions() {
	now := a.now()
	a.sessionsMu.Lock()
	var expired []*webSession
	for id, session := range a.sessions {
		if now.Sub(session.lastUsed) <= webSessionTTL {
			continue
		}
		if session.activeOps > 0 || session.hasActiveJobs() {
			session.lastUsed = now
			continue
		}
		delete(a.sessions, id)
		expired = append(expired, session)
	}
	a.sessionsMu.Unlock()
	for _, session := range expired {
		session.client.Close()
	}
}

func (a *webApp) keepSessionAlive(id string, done <-chan struct{}) {
	interval := webSessionTTL / 3
	if interval <= 0 {
		interval = time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if !a.touchSession(id) {
				return
			}
		case <-done:
			return
		}
	}
}

func (a *webApp) handleExec(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		webError(w, "cross-origin request rejected", http.StatusForbidden)
		return
	}
	session := a.sessionFromRequest(r)
	if session == nil {
		webError(w, "not connected", http.StatusUnauthorized)
		return
	}
	var request struct {
		Command string `json:"command"`
	}
	if err := decodeWebJSON(w, r, &request); err != nil {
		webError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(request.Command) == "" {
		webError(w, "command is required", http.StatusBadRequest)
		return
	}
	release := a.beginSessionOperation(session)
	defer release()

	session.mu.Lock()
	stdout, stderr, exitCode, execErr, stdoutTruncated, stderrTruncated := execCaptureBounded(session.client, request.Command)
	session.mu.Unlock()
	if execErr != nil {
		if id := webSessionToken(r); id != "" {
			if removed := a.removeSession(id); removed != nil {
				removed.client.Close()
			}
		}
		webError(w, "command failed: "+execErr.Error(), http.StatusBadGateway)
		return
	}
	writeWebJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"stdout":           stdout,
		"stderr":           stderr,
		"exit_code":        exitCode,
		"stdout_truncated": stdoutTruncated,
		"stderr_truncated": stderrTruncated,
	})
}

func (a *webApp) handleDisconnect(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		webError(w, "cross-origin request rejected", http.StatusForbidden)
		return
	}
	if id := webSessionToken(r); id != "" {
		if session := a.removeSession(id); session != nil {
			session.client.Close()
		}
	}
	http.SetCookie(w, &http.Cookie{
		Name:     webCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   r.TLS != nil,
		SameSite: http.SameSiteStrictMode,
	})
	writeWebJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *webApp) sessionFromRequest(r *http.Request) *webSession {
	return a.sessionByID(webSessionToken(r))
}

func (a *webApp) removeSession(id string) *webSession {
	a.sessionsMu.Lock()
	session := a.sessions[id]
	delete(a.sessions, id)
	a.sessionsMu.Unlock()
	return session
}

func (a *webApp) closeSessions() {
	a.sessionsMu.Lock()
	sessions := a.sessions
	a.sessions = make(map[string]*webSession)
	a.sessionsMu.Unlock()
	for _, session := range sessions {
		session.client.Close()
	}
}

func webSessionToken(r *http.Request) string {
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); len(auth) >= 7 && strings.EqualFold(auth[:7], "Bearer ") {
		if token := strings.TrimSpace(auth[7:]); token != "" {
			return token
		}
	}
	if token := strings.TrimSpace(r.Header.Get(webSessionHeader)); token != "" {
		return token
	}
	if token := strings.TrimSpace(r.URL.Query().Get("token")); token != "" {
		return token
	}
	// Legacy cookie auth remains accepted so an already-open page keeps
	// working during an upgrade, but new sessions never set a cookie.
	cookie, err := r.Cookie(webCookieName)
	if err != nil {
		return ""
	}
	return cookie.Value
}

func newWebSessionID() (string, error) {
	var data [32]byte
	if _, err := rand.Read(data[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(data[:]), nil
}

func sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	parsed, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return parsed.Host == r.Host
}

// isLoopbackHostHeader reports whether a Host header names localhost or a
// loopback IP literal. Ports are ignored; callers only invoke it when the
// server itself is bound to a loopback address.
func isLoopbackHostHeader(hostPort string) bool {
	host := hostHeaderName(hostPort)
	if host == "" {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func hostHeaderName(hostPort string) string {
	host := strings.TrimSpace(hostPort)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	} else if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	} else if strings.Contains(host, ":") {
		return ""
	}
	return strings.TrimSuffix(strings.ToLower(host), ".")
}

func (a *webApp) hostAllowedByConfig(hostPort string) bool {
	if len(a.allowedHosts) == 0 {
		return false
	}
	_, ok := a.allowedHosts[hostHeaderName(hostPort)]
	return ok
}

func normalizeAllowedHosts(hosts []string) map[string]struct{} {
	allowed := make(map[string]struct{})
	for _, raw := range hosts {
		for _, entry := range strings.Split(raw, ",") {
			if name := hostHeaderName(entry); name != "" {
				allowed[name] = struct{}{}
			}
		}
	}
	return allowed
}

func decodeWebJSON(w http.ResponseWriter, r *http.Request, target any) error {
	return decodeJSON(w, r, target, webMaxRequestBytes)
}

func decodeMCPJSON(w http.ResponseWriter, r *http.Request, target any) error {
	return decodeJSON(w, r, target, mcpMaxRequestBytes)
}

func decodeJSON(w http.ResponseWriter, r *http.Request, target any, limit int64) error {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		return fmt.Errorf("Content-Type must be application/json")
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return fmt.Errorf("invalid JSON request: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return fmt.Errorf("request body must contain one JSON object")
	}
	return nil
}

func webError(w http.ResponseWriter, message string, status int) {
	writeWebJSON(w, status, map[string]any{
		"ok":    false,
		"error": message,
	})
}

func writeWebJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func PrepareConfig(base, override *sshpass.Config, agentForward bool) (*sshpass.Config, error) {
	config := sshpass.NewConfig()
	config.MergeConfig(base, override)
	if strings.TrimSpace(config.Host) == "" {
		return nil, errors.New("SSH host is required; use -h <host> or -f <config-file> with -web")
	}
	config.ApplyUserDefault()
	config.Normalize()
	if !config.HasPassword() && config.KeyPath == "" {
		config.UseAgent = true
	}
	if agentForward {
		config.AgentForward = true
	}
	if err := config.Validate(); err != nil {
		return nil, err
	}
	return config, nil
}

func Run(address string, autoConfig *sshpass.Config, extraAllowedHosts ...string) error {
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return fmt.Errorf("cannot listen on %s: %w", address, err)
	}
	app := newWebApp(dialWebClient)
	app.auto = autoConfig
	app.allowedHosts = normalizeAllowedHosts(extraAllowedHosts)
	if tcpAddr, ok := listener.Addr().(*net.TCPAddr); ok {
		app.restrictHosts = tcpAddr.IP.IsLoopback()
	}
	defer app.closeSessions()

	server := &http.Server{
		Handler:           app.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				app.expireSessions()
			case <-ctx.Done():
				return
			}
		}
	}()

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- server.Serve(listener)
	}()
	fmt.Fprintf(os.Stderr, "win-sshpass Web UI: http://%s\n", listener.Addr())

	select {
	case err := <-serveErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("web server shutdown failed: %w", err)
		}
		return nil
	}
}
