// Package api serves the authenticated HTTP API and the embedded
// minimal MD3 web UI.
//
// Security model (v3 §16.5): localhost is not trusted. Every /api route
// requires a session except POST /api/login and, before a password is
// set, POST /api/setup gated by a one-time code file in the data dir.
// Host and Origin are strictly allowlisted. Password verification is
// argon2id (m=16MiB, t=3, p=2) serialized through a mutex so parallel
// login attempts cannot multiply memory use.
package api

import (
	"archive/zip"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"lever/frontend"
	appauth "lever/internal/app/auth"
	"lever/internal/app/convert"
	appsystem "lever/internal/app/system"
	"lever/internal/infrastructure/errcode"
	"lever/internal/observability/obs"
)

// distFS is the embedded Vue 3 + Vue Flow UI build (frontend/dist).
var distFS, _ = fs.Sub(frontend.Dist, "dist")

const (
	sessionCookie = "agent_session"
	sessionTTL    = 12 * time.Hour
	maxSessions   = 32
	maxBodyBytes  = 1 << 20
)

type session struct {
	expires time.Time
	remote  bool
}

type loginAttempt struct {
	fails       int
	nextAllowed time.Time
	last        time.Time
}

// Options is the server's own configuration: HTTP-adapter
// facts only. Business subsystems arrive as application
// services via WithServices (migration M8) — the api layer
// holds no domain/infrastructure concrete types.
type Options struct {
	// CFOrigin is the configured Cloudflare origin (full origin
	// or host), if any, for the Host/Origin allowlist.
	CFOrigin string
	// WorkspaceDir is the configured workspace (verbatim) for
	// the approval whitelist rule; HasWorkspace reports whether
	// a config was present at all.
	WorkspaceDir string
	HasWorkspace bool
	// DiagnosticsConfig returns the redacted config summary for
	// the diagnostics zip (without the model section, which the
	// settings service owns); nil = no config-summary.json.
	DiagnosticsConfig func() map[string]any
	Log               obs.Logger
	Metrics           *obs.Metrics
	Bus               *obs.Bus
	DataDir           string
}

// Server is the HTTP API server. Construct with New, serve Handler().
type Server struct {
	opts     Options
	log      obs.Logger
	metrics  *obs.Metrics
	bus      *obs.Bus
	dataDir  string
	services *Services

	// authMu serializes argon2id hashing/verification (16MiB each).
	authMu sync.Mutex

	sessMu   sync.Mutex
	sessions map[string]*session

	limitMu  sync.Mutex
	attempts map[string]*loginAttempt

	agentTokenMu sync.Mutex
	agentToken   string
}

// New creates a Server. If no password is set yet it ensures the
// one-time setup code file exists in the data dir.
func New(opts Options) *Server {
	s := &Server{
		opts: opts, log: opts.Log, metrics: opts.Metrics, bus: opts.Bus,
		dataDir:  opts.DataDir,
		sessions: make(map[string]*session),
		attempts: make(map[string]*loginAttempt),
	}
	if err := appauth.EnsureSetupCode(opts.DataDir); err != nil && opts.Log != nil {
		opts.Log.Error("setup_code_failed", "err", err.Error())
	}
	if _, err := s.ensureAgentToken(); err != nil && opts.Log != nil {
		opts.Log.Error("agent_token_failed", "err", err.Error())
	}
	return s
}

// Handler returns the full HTTP handler (routing + middleware).
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.handleIndex)
	mux.Handle("GET /assets/", http.FileServerFS(distFS))
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("POST /api/setup", s.handleSetup)
	mux.HandleFunc("POST /api/login", s.handleLogin)
	mux.HandleFunc("POST /api/logout", s.requireAuth(s.handleLogout))
	mux.HandleFunc("GET /api/me", s.requireAuth(s.handleMe))
	mux.HandleFunc("GET /api/workflows", s.requireAuth(s.handleListWorkflows))
	mux.HandleFunc("POST /api/workflows", s.requireAuth(s.handleCreateWorkflow))
	mux.HandleFunc("GET /api/workflows/{id}", s.requireAuth(s.handleGetWorkflow))
	mux.HandleFunc("POST /api/approve", s.requireAuth(s.handleApprove))
	mux.HandleFunc("GET /api/settings/model", s.requireAuth(s.handleGetModelSettings))
	mux.HandleFunc("PUT /api/settings/model", s.requireAuth(s.handlePutModelSettings))
	mux.HandleFunc("POST /api/settings/model", s.requireAuth(s.handlePutModelSettings))
	mux.HandleFunc("POST /api/settings/model/test", s.requireAuth(s.handleTestModelSettings))
	mux.HandleFunc("GET /api/settings/config", s.requireAuth(s.handleGetConfigSettings))
	mux.HandleFunc("PUT /api/settings/config", s.requireAuth(s.handlePutConfigSettings))
	mux.HandleFunc("POST /api/settings/config", s.requireAuth(s.handlePutConfigSettings))
	mux.HandleFunc("GET /api/settings/browser", s.requireAuth(s.handleGetBrowserSettings))
	mux.HandleFunc("PUT /api/settings/browser", s.requireAuth(s.handlePutBrowserSettings))
	mux.HandleFunc("POST /api/settings/browser", s.requireAuth(s.handlePutBrowserSettings))
	mux.HandleFunc("GET /api/settings/agent-token", s.requireAuth(s.handleGetAgentToken))
	mux.HandleFunc("POST /api/settings/agent-token/rotate", s.requireAuth(s.handleRotateAgentToken))
	mux.HandleFunc("GET /api/capabilities", s.requireAuth(s.handleCapabilities))
	mux.HandleFunc("GET /api/browser/status", s.requireAuth(s.handleBrowserStatus))
	mux.HandleFunc("GET /api/metrics", s.requireAuth(s.handleMetrics))
	mux.HandleFunc("GET /api/observability", s.requireAuth(s.handleObservability))
	mux.HandleFunc("GET /api/diagnostics", s.requireAuth(s.handleDiagnostics))
	s.registerIntegratedRoutes(mux)
	return s.middleware(mux)
}

// ---------- middleware: Host/Origin allowlist + security headers ----------

func (s *Server) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Content-Security-Policy",
			"default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		if strings.HasPrefix(r.URL.Path, "/api/") {
			h.Set("Cache-Control", "no-store")
		}
		if !s.hostAllowed(r.Host) {
			s.logWarn("host_rejected", "host", r.Host, "path", r.URL.Path)
			writeErr(w, http.StatusForbidden, errcode.HostNotAllowed, "Host 不在白名单内")
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" && !s.originAllowed(origin) {
			s.logWarn("origin_rejected", "origin", origin, "path", r.URL.Path)
			writeErr(w, http.StatusForbidden, errcode.OriginNotAllowed, "Origin 不在白名单内")
			return
		}
		defer func() {
			if rec := recover(); rec != nil {
				s.logWarn("panic_recovered", "path", r.URL.Path, "panic", fmt.Sprint(rec))
				writeErr(w, http.StatusInternalServerError, errcode.InternalError, "内部错误已恢复，请重试")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// cfOrigin returns the configured Cloudflare origin (full origin or host), if any.
func (s *Server) cfOrigin() string {
	return strings.TrimSpace(s.opts.CFOrigin)
}

func hostOnly(hostport string) string {
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		return h
	}
	return strings.Trim(hostport, "[]")
}

func (s *Server) hostAllowed(hostport string) bool {
	h := strings.ToLower(hostOnly(hostport))
	if h == "localhost" || h == "127.0.0.1" {
		return true
	}
	if cf := s.cfOrigin(); cf != "" {
		if u, err := url.Parse(cf); err == nil && u.Host != "" {
			return h == strings.ToLower(hostOnly(u.Host))
		}
		return h == strings.ToLower(hostOnly(cf))
	}
	return false
}

func (s *Server) originAllowed(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	if cf := s.cfOrigin(); cf != "" && strings.Contains(cf, "://") &&
		strings.EqualFold(strings.TrimSuffix(origin, "/"), strings.TrimSuffix(cf, "/")) {
		return true
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	return s.hostAllowed(u.Host)
}

// requireAuth enforces: password must be set (else 403 setup_required)
// and the request must carry a valid session (else 401).
func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !appauth.HasPassword(s.dataDir) {
			writeErr(w, http.StatusForbidden, errcode.SetupRequired, "尚未设置密码，请先完成初始化设置")
			return
		}
		// Scoped agent token (P0-1): allowlisted operation
		// endpoints only, fail-closed for everything else —
		// including when an owner cookie rides along.
		if presentedAgentToken(r) != "" {
			if !s.isAgentRequest(r) {
				writeErr(w, http.StatusUnauthorized, errcode.BadAgentToken, "agent token 不正确")
				return
			}
			if !agentAllowed(r.Method, r.URL.Path) {
				writeErr(w, http.StatusForbidden, errcode.AgentTokenScope,
					"agent token 无权调用此接口（审批决定/权限设置/能力批准/设置类只能由主人会话操作）")
				return
			}
			next(w, r)
			return
		}
		if !s.sessionValid(r) {
			writeErr(w, http.StatusUnauthorized, errcode.Unauthorized, "未登录或会话已过期")
			return
		}
		next(w, r)
	}
}

func (s *Server) sessionValid(r *http.Request) bool {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return false
	}
	// Persistent revocable sessions (integration): hashed at rest.
	if remote, ok := s.authSvc().ValidatePersistentSession(c.Value); ok {
		// A local session must not be replayed remotely:
		// remote access requires the 2FA login path.
		return remote || !s.isRemoteRequest(r)
	}
	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	sess, ok := s.sessions[c.Value]
	if !ok {
		return false
	}
	if time.Now().After(sess.expires) {
		delete(s.sessions, c.Value)
		return false
	}
	return sess.remote || !s.isRemoteRequest(r)
}

// revokeAllSessions invalidates every session (persistent + in-memory)
// after password change / backup restore.
func (s *Server) revokeAllSessions() {
	s.authSvc().RevokeAllPersistentSessions()
	s.sessMu.Lock()
	s.sessions = map[string]*session{}
	s.sessMu.Unlock()
}

func (s *Server) createSession(w http.ResponseWriter, r *http.Request) error {
	if token, wired, err := s.authSvc().CreatePersistentSession(
		s.isRemoteRequest(r), clientIP(r), r.UserAgent()); wired {
		if err != nil {
			return err
		}
		http.SetCookie(w, &http.Cookie{
			Name: sessionCookie, Value: token, Path: "/",
			HttpOnly: true, SameSite: http.SameSiteStrictMode,
			Secure: r.TLS != nil || s.isRemoteRequest(r), MaxAge: int(sessionTTL.Seconds()),
		})
		return nil
	}
	token, err := appauth.NewSessionToken()
	if err != nil {
		return err
	}
	s.sessMu.Lock()
	now := time.Now()
	for k, v := range s.sessions { // prune expired
		if now.After(v.expires) {
			delete(s.sessions, k)
		}
	}
	if len(s.sessions) >= maxSessions { // evict soonest-to-expire
		var oldest string
		var oldestExp time.Time
		for k, v := range s.sessions {
			if oldest == "" || v.expires.Before(oldestExp) {
				oldest, oldestExp = k, v.expires
			}
		}
		delete(s.sessions, oldest)
	}
	s.sessions[token] = &session{expires: now.Add(sessionTTL), remote: s.isRemoteRequest(r)}
	s.sessMu.Unlock()
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: token, Path: "/",
		HttpOnly: true, SameSite: http.SameSiteStrictMode,
		Secure: r.TLS != nil, MaxAge: int(sessionTTL.Seconds()),
	})
	return nil
}

// ---------- helpers ----------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	// Known Chinese messages get the dual-field split
	// (message=English, user_message=Chinese) so English mode
	// toasts are English and Chinese mode is unchanged.
	if en := translateErrMsg(msg); en != "" {
		writeErrUser(w, status, code, en, msg)
		return
	}
	writeJSON(w, status, map[string]any{"error": map[string]any{"code": code, "message": msg}})
}

// writeErrUser is writeErr with an audience split: message is the
// English agent-facing text, user_message the Chinese UI wording
// (the frontend renders user_message when present).
func writeErrUser(w http.ResponseWriter, status int, code, msg, userMsg string) {
	errObj := map[string]any{"code": code, "message": msg}
	if userMsg != "" {
		errObj["user_message"] = userMsg
	}
	writeJSON(w, status, map[string]any{"error": errObj})
}

func decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, errcode.BadJSON, "请求体不是合法 JSON")
		return false
	}
	return true
}

func (s *Server) logInfo(event string, kv ...any) {
	if s.log != nil {
		s.log.Info(event, kv...)
	}
}
func (s *Server) logWarn(event string, kv ...any) {
	if s.log != nil {
		s.log.Warn(event, kv...)
	}
}
func (s *Server) inc(name string, labels map[string]string) {
	if s.metrics != nil {
		s.metrics.Inc(name, labels)
	}
}

func clientIP(r *http.Request) string {
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return h
	}
	return r.RemoteAddr
}

func isLoopback(r *http.Request) bool {
	ip := net.ParseIP(clientIP(r))
	return ip != nil && ip.IsLoopback()
}

// ---------- public handlers ----------

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	b, err := fs.ReadFile(distFS, "index.html")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, errcode.UIMissing, "前端构建产物缺失")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(b)
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	// Unauthenticated by design; reveals nothing but liveness.
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

// handleSetup performs first-time password setup. Only from loopback,
// only before a password exists, and only with the one-time code from
// dataDir/setup-code.txt.
func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request) {
	if appauth.HasPassword(s.dataDir) {
		writeErr(w, http.StatusConflict, errcode.AlreadySetup, "密码已设置，不能重复初始化")
		return
	}
	if !isLoopback(r) {
		writeErr(w, http.StatusForbidden, errcode.LoopbackOnly, "初始化只能在本机进行")
		return
	}
	var body struct {
		Code     string `json:"code"`
		Password string `json:"password"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	if !s.checkLoginRate(w, r) {
		return
	}
	want, err := appauth.ReadSetupCode(s.dataDir)
	if err != nil || want == "" {
		writeErr(w, http.StatusForbidden, errcode.SetupRequired, "一次性码不存在，请重启服务后查看数据目录")
		return
	}
	if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(body.Code)), []byte(want)) != 1 {
		s.recordLoginFail(r)
		s.inc("auth_failures_total", map[string]string{"kind": "setup"})
		writeErr(w, http.StatusForbidden, errcode.BadSetupCode, "一次性码不正确")
		return
	}
	s.authMu.Lock()
	if appauth.HasPassword(s.dataDir) { // recheck inside lock: concurrent setup must not overwrite
		s.authMu.Unlock()
		writeErr(w, http.StatusConflict, errcode.AlreadySetup, "密码已设置，不能重复初始化")
		return
	}
	err = appauth.SetPassword(s.dataDir, body.Password)
	s.authMu.Unlock()
	if err != nil {
		writeErr(w, http.StatusBadRequest, errcode.BadPassword, err.Error())
		return
	}
	s.recordLoginSuccess(r)
	s.logInfo("password_setup_done")
	s.inc("auth_success_total", map[string]string{"kind": "setup"})
	if err := s.createSession(w, r); err != nil {
		writeErr(w, http.StatusInternalServerError, errcode.SessionFailed, "创建会话失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !appauth.HasPassword(s.dataDir) {
		writeErr(w, http.StatusForbidden, errcode.SetupRequired, "尚未设置密码，请先完成初始化设置")
		return
	}
	var body struct {
		Password string `json:"password"`
		TOTP     string `json:"totp"`
		Recovery string `json:"recovery_code"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	if !s.checkLoginRate(w, r) {
		return
	}
	// Password first, second factor second (P2-1): verifying TOTP
	// or a recovery code before the password gave attackers an
	// independent oracle and let them burn the owner's code with a
	// wrong password. The second factor is only consumed after
	// the password has passed.
	af, err := appauth.ReadAuthFile(s.dataDir)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, errcode.AuthUnavailable, "无法读取密码文件")
		return
	}
	s.authMu.Lock()
	ok := len(body.Password) <= appauth.MaxPasswordLen && appauth.VerifyPassword(body.Password, af.PasswordHash)
	s.authMu.Unlock()
	if !ok {
		s.recordLoginFail(r)
		s.inc("auth_failures_total", map[string]string{"kind": "login"})
		s.logWarn("login_failed", "ip", clientIP(r))
		writeErr(w, http.StatusUnauthorized, errcode.BadCredentials, "凭据不正确")
		return
	}
	// Remote access requires an enrolled second factor (fail-closed).
	if s.isRemoteRequest(r) {
		if enrolled, _ := s.authSvc().TwoFAEnrolled(); !enrolled {
			writeErr(w, http.StatusForbidden, errcode.TwoFARequired,
				"远程访问必须先在本机注册 TOTP 第二因素")
			return
		}
		if body.TOTP == "" {
			writeErr(w, http.StatusUnauthorized, errcode.TwoFACodeRequired, "请输入 TOTP 验证码")
			return
		}
		if err := s.authSvc().VerifyTwoFA(body.TOTP); err != nil {
			s.recordLoginFail(r)
			writeErr(w, http.StatusUnauthorized, errcode.BadCredentials, "凭据不正确")
			return
		}
	} else if body.Recovery != "" {
		// Recovery codes are local-only.
		if err := s.authSvc().UseRecoveryCode(body.Recovery); err != nil {
			s.recordLoginFail(r)
			writeErr(w, http.StatusUnauthorized, errcode.BadCredentials, "凭据不正确")
			return
		}
	}
	s.recordLoginSuccess(r)
	s.inc("auth_success_total", map[string]string{"kind": "login"})
	if err := s.createSession(w, r); err != nil {
		writeErr(w, http.StatusInternalServerError, errcode.SessionFailed, "创建会话失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// Progressive-backoff login rate limiting, per client IP.
func (s *Server) checkLoginRate(w http.ResponseWriter, r *http.Request) bool {
	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	a := s.attempts[clientIP(r)]
	if a != nil && time.Now().Before(a.nextAllowed) {
		retry := int(time.Until(a.nextAllowed).Seconds()) + 1
		w.Header().Set("Retry-After", fmt.Sprint(retry))
		writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"error": map[string]any{"code": errcode.RateLimited, "message": "尝试过于频繁，请稍后再试", "retry_after_s": retry},
		})
		return false
	}
	return true
}

func (s *Server) recordLoginFail(r *http.Request) {
	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	ip := clientIP(r)
	a := s.attempts[ip]
	if a == nil {
		a = &loginAttempt{}
		s.attempts[ip] = a
	}
	// Reset the streak after 15 quiet minutes.
	if time.Since(a.last) > 15*time.Minute {
		a.fails = 0
	}
	a.fails++
	a.last = time.Now()
	// First two failures are free (typos); then 1s,2s,4s,... capped 60s.
	if a.fails > 2 {
		delay := time.Second << min(a.fails-3, 6)
		if delay > 60*time.Second {
			delay = 60 * time.Second
		}
		a.nextAllowed = time.Now().Add(delay)
	}
	// Bound map growth from many source IPs.
	if len(s.attempts) > 1024 {
		for k, v := range s.attempts {
			if time.Since(v.last) > 15*time.Minute {
				delete(s.attempts, k)
			}
		}
	}
}

func (s *Server) recordLoginSuccess(r *http.Request) {
	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	delete(s.attempts, clientIP(r))
}

// ---------- authenticated handlers ----------

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		s.sessMu.Lock()
		delete(s.sessions, c.Value)
		s.sessMu.Unlock()
		s.authSvc().RevokePersistentSessionByToken(c.Value)
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: "", Path: "/", HttpOnly: true,
		SameSite: http.SameSiteStrictMode, MaxAge: -1,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{"ok": true, "authenticated": true,
		"remote": s.isRemoteRequest(r), "version": s.systemSvc().Version}
	if enrolled, wired := s.authSvc().TwoFAEnrolled(); wired {
		out["twofa_enrolled"] = enrolled
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) queueDepth() int {
	return s.workflowsSvc().QueueDepth()
}

func (s *Server) pendingApprovals() []map[string]any {
	return s.approvalsSvc().PendingApprovals()
}

func (s *Server) handleListWorkflows(w http.ResponseWriter, r *http.Request) {
	out, aerr := s.workflowsSvc().List()
	if aerr != nil {
		writeAppErr(w, aerr.Status, aerr.Code, aerr.Msg)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetWorkflow(w http.ResponseWriter, r *http.Request) {
	out, aerr := s.workflowsSvc().Get(r.PathValue("id"))
	if aerr != nil {
		writeAppErr(w, aerr.Status, aerr.Code, aerr.Msg)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// createWorkflowRequest is decoded key-normalized so both snake_case
// (UI) and PascalCase (Go field names) payloads are accepted.
type nodeRequest struct {
	ID              string
	Type            string
	Preset          string
	Inputs          map[string]any
	Config          map[string]any
	Permissions     []string
	SuccessCriteria []string
	TimeoutMs       int
	SideEffect      string
	DependsOn       []string
}

func parseNodeRequest(raw json.RawMessage) (nodeRequest, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nodeRequest{}, err
	}
	nm := convert.NormalizeKeys(m)
	var n nodeRequest
	convert.GetField(nm, "id", &n.ID)
	convert.GetField(nm, "type", &n.Type)
	convert.GetField(nm, "preset", &n.Preset)
	convert.GetField(nm, "inputs", &n.Inputs)
	convert.GetField(nm, "config", &n.Config)
	convert.GetField(nm, "permissions", &n.Permissions)
	convert.GetField(nm, "successcriteria", &n.SuccessCriteria)
	convert.GetField(nm, "timeoutms", &n.TimeoutMs)
	convert.GetField(nm, "sideeffect", &n.SideEffect)
	convert.GetField(nm, "dependson", &n.DependsOn)
	return n, nil
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	snap := map[string]any{}
	if s.metrics != nil {
		snap = s.metrics.Snapshot()
	}
	snap["queue_depth"] = s.queueDepth()
	snap["pending_approvals"] = len(s.approvalsSvc().Merged())
	snap["rss_mb"] = appsystem.RSSMB(snap)
	if up, ok := snap["uptime_s"].(float64); ok {
		snap["uptime"] = (time.Duration(up) * time.Second).Round(time.Second).String()
	}
	if lease, ok := s.tasksSvc().LeaseSnapshot(); ok {
		snap["lease"] = lease
		queue, _ := s.tasksSvc().QueueSnapshot()
		snap["task_queue"] = queue
	}
	writeJSON(w, http.StatusOK, snap)
}

// handleDiagnostics returns a zip with metrics, a redacted config
// summary and workflow status summaries. It deliberately excludes the
// password hash, setup code, node inputs/outputs and memory contents.
func (s *Server) handleDiagnostics(w http.ResponseWriter, r *http.Request) {
	fname := "diagnostics-" + time.Now().UTC().Format("20060102-150405") + ".zip"
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", "attachment; filename=\""+fname+"\"")
	zw := zip.NewWriter(w)
	defer zw.Close()

	addJSON := func(name string, v any) {
		fw, err := zw.Create(name)
		if err != nil {
			return
		}
		raw, _ := json.MarshalIndent(v, "", "  ")
		_, _ = fw.Write(raw)
	}

	snap := map[string]any{}
	if s.metrics != nil {
		snap = s.metrics.Snapshot()
	}
	snap["queue_depth"] = s.queueDepth()
	snap["pending_approvals"] = s.pendingApprovals()
	addJSON("metrics.json", snap)
	// Aggregate observability (ADR-0010): model token/duration/
	// error totals, approval audit counts+recent, retained
	// correlated records. Records carry no prompts/payloads.
	addJSON("observability.json", s.observabilitySvc().Report(obs.Query{Limit: 500}))

	addJSON("runtime.json", map[string]any{
		"go_version": runtime.Version(), "os": runtime.GOOS, "arch": runtime.GOARCH,
		"num_cpu": runtime.NumCPU(), "goroutines": runtime.NumGoroutine(),
		"generated_at": time.Now().UTC().Format(time.RFC3339),
	})

	if s.opts.DiagnosticsConfig != nil {
		summary := s.opts.DiagnosticsConfig()
		summary["model"] = s.settingsSvc().DiagnosticsModel()
		addJSON("config-summary.json", summary)
	}

	if summaries := s.workflowsSvc().Summaries(); summaries != nil {
		addJSON("workflows-summary.json", summaries)
	}
	{
		extra := map[string]any{"pending_approvals": len(s.approvalsSvc().Merged())}
		if s.systemSvc().DiagnosticsExtra(extra) {
			s.capabilitiesSvc().DiagnosticsExtra(extra)
			addJSON("system-summary.json", extra)
		}
	}

	// Tail of the daemon log, if present (bounded to 64KiB).
	if raw, err := readTail(filepath.Join(s.dataDir, "agent.log"), 64<<10); err == nil && len(raw) > 0 {
		if fw, err := zw.Create("agent.log.tail"); err == nil {
			_, _ = fw.Write(raw)
		}
	}

	if fw, err := zw.Create("README.txt"); err == nil {
		_, _ = io.WriteString(fw, "Lever 诊断包\n不含密码哈希、一次性码、节点输入/输出与记忆内容。\nagent.log.tail 可能含任务标题等运行信息，分享前请检查。\n")
	}
	s.logInfo("diagnostics_downloaded")
}

func readTail(path string, max int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if fi.Size() > max {
		if _, err := f.Seek(fi.Size()-max, io.SeekStart); err != nil {
			return nil, err
		}
	}
	return io.ReadAll(io.LimitReader(f, max))
}
