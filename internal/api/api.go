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
	"lever/internal/config"
	"lever/internal/obs"
	"lever/internal/provider"
	"lever/internal/scheduler"
	"lever/internal/state"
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
}

type loginAttempt struct {
	fails       int
	nextAllowed time.Time
	last        time.Time
}

// Server is the HTTP API server. Construct with New, serve Handler().
type Server struct {
	cfg     *config.Config
	store   *state.Store
	sched   *scheduler.Scheduler
	llm     *provider.Client
	log     obs.Logger
	metrics *obs.Metrics
	bus     *obs.Bus
	dataDir string
	deps    *Deps

	// authMu serializes argon2id hashing/verification (16MiB each).
	authMu sync.Mutex

	sessMu   sync.Mutex
	sessions map[string]*session

	limitMu  sync.Mutex
	attempts map[string]*loginAttempt

	agentTokenMu sync.Mutex
	agentToken   string

	// approvalDecideMu serializes approval decisions end-to-end
	// (engine + scheduler + task) so concurrent approve/reject
	// cannot both succeed (P2-10).
	approvalDecideMu sync.Mutex
}

// New creates a Server. If no password is set yet it ensures the
// one-time setup code file exists in dataDir.
func New(cfg *config.Config, store *state.Store, sched *scheduler.Scheduler, llm *provider.Client, log obs.Logger, m *obs.Metrics, bus *obs.Bus, dataDir string) *Server {
	s := &Server{
		cfg: cfg, store: store, sched: sched, llm: llm, log: log, metrics: m, bus: bus,
		dataDir:  dataDir,
		sessions: make(map[string]*session),
		attempts: make(map[string]*loginAttempt),
	}
	if err := ensureSetupCode(dataDir); err != nil && log != nil {
		log.Error("setup_code_failed", "err", err.Error())
	}
	if _, err := s.ensureAgentToken(); err != nil && log != nil {
		log.Error("agent_token_failed", "err", err.Error())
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
	mux.HandleFunc("GET /api/settings/browser", s.requireAuth(s.handleGetBrowserSettings))
	mux.HandleFunc("PUT /api/settings/browser", s.requireAuth(s.handlePutBrowserSettings))
	mux.HandleFunc("POST /api/settings/browser", s.requireAuth(s.handlePutBrowserSettings))
	mux.HandleFunc("GET /api/settings/agent-token", s.requireAuth(s.handleGetAgentToken))
	mux.HandleFunc("POST /api/settings/agent-token/rotate", s.requireAuth(s.handleRotateAgentToken))
	mux.HandleFunc("GET /api/capabilities", s.requireAuth(s.handleCapabilities))
	mux.HandleFunc("GET /api/browser/status", s.requireAuth(s.handleBrowserStatus))
	mux.HandleFunc("GET /api/metrics", s.requireAuth(s.handleMetrics))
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
			writeErr(w, http.StatusForbidden, "host_not_allowed", "Host 不在白名单内")
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" && !s.originAllowed(origin) {
			s.logWarn("origin_rejected", "origin", origin, "path", r.URL.Path)
			writeErr(w, http.StatusForbidden, "origin_not_allowed", "Origin 不在白名单内")
			return
		}
		defer func() {
			if rec := recover(); rec != nil {
				s.logWarn("panic_recovered", "path", r.URL.Path, "panic", fmt.Sprint(rec))
				writeErr(w, http.StatusInternalServerError, "internal_error", "内部错误已恢复，请重试")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// cfOrigin returns the configured Cloudflare origin (full origin or host), if any.
func (s *Server) cfOrigin() string {
	if s.cfg == nil {
		return ""
	}
	return strings.TrimSpace(s.cfg.UI.CFOrigin)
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
		if !HasPassword(s.dataDir) {
			writeErr(w, http.StatusForbidden, "setup_required", "尚未设置密码，请先完成初始化设置")
			return
		}
		// Scoped agent token (P0-1): allowlisted operation
		// endpoints only, fail-closed for everything else —
		// including when an owner cookie rides along.
		if presentedAgentToken(r) != "" {
			if !s.isAgentRequest(r) {
				writeErr(w, http.StatusUnauthorized, "bad_agent_token", "agent token 不正确")
				return
			}
			if !agentAllowed(r.Method, r.URL.Path) {
				writeErr(w, http.StatusForbidden, "agent_token_scope",
					"agent token 无权调用此接口（审批决定/权限设置/能力批准/设置类只能由主人会话操作）")
				return
			}
			next(w, r)
			return
		}
		if !s.sessionValid(r) {
			writeErr(w, http.StatusUnauthorized, "unauthorized", "未登录或会话已过期")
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
	if d := s.dep(); d.Sessions != nil {
		if _, err := d.Sessions.Validate(c.Value); err == nil {
			return true
		}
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
	return true
}

func (s *Server) createSession(w http.ResponseWriter, r *http.Request) error {
	if d := s.dep(); d.Sessions != nil {
		token, _, err := d.Sessions.Create(s.isRemoteRequest(r), clientIP(r), r.UserAgent())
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
	token, err := newSessionToken()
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
	s.sessions[token] = &session{expires: now.Add(sessionTTL)}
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
	writeJSON(w, status, map[string]any{"error": map[string]any{"code": code, "message": msg}})
}

func decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_json", "请求体不是合法 JSON")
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
		writeErr(w, http.StatusInternalServerError, "ui_missing", "前端构建产物缺失")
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
	if HasPassword(s.dataDir) {
		writeErr(w, http.StatusConflict, "already_setup", "密码已设置，不能重复初始化")
		return
	}
	if !isLoopback(r) {
		writeErr(w, http.StatusForbidden, "loopback_only", "初始化只能在本机进行")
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
	want, err := readSetupCode(s.dataDir)
	if err != nil || want == "" {
		writeErr(w, http.StatusForbidden, "setup_required", "一次性码不存在，请重启服务后查看数据目录")
		return
	}
	if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(body.Code)), []byte(want)) != 1 {
		s.recordLoginFail(r)
		s.inc("auth_failures_total", map[string]string{"kind": "setup"})
		writeErr(w, http.StatusForbidden, "bad_setup_code", "一次性码不正确")
		return
	}
	s.authMu.Lock()
	err = SetPassword(s.dataDir, body.Password)
	s.authMu.Unlock()
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad_password", err.Error())
		return
	}
	s.recordLoginSuccess(r)
	s.logInfo("password_setup_done")
	s.inc("auth_success_total", map[string]string{"kind": "setup"})
	if err := s.createSession(w, r); err != nil {
		writeErr(w, http.StatusInternalServerError, "session_failed", "创建会话失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !HasPassword(s.dataDir) {
		writeErr(w, http.StatusForbidden, "setup_required", "尚未设置密码，请先完成初始化设置")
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
	af, err := readAuthFile(s.dataDir)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "auth_unavailable", "无法读取密码文件")
		return
	}
	s.authMu.Lock()
	ok := len(body.Password) <= maxPasswordLen && verifyPassword(body.Password, af.PasswordHash)
	s.authMu.Unlock()
	if !ok {
		s.recordLoginFail(r)
		s.inc("auth_failures_total", map[string]string{"kind": "login"})
		s.logWarn("login_failed", "ip", clientIP(r))
		writeErr(w, http.StatusUnauthorized, "bad_credentials", "凭据不正确")
		return
	}
	// Remote access requires an enrolled second factor (fail-closed).
	if s.isRemoteRequest(r) {
		d := s.dep()
		if d.TwoFA == nil || !d.TwoFA.Enrolled() {
			writeErr(w, http.StatusForbidden, "twofa_required",
				"远程访问必须先在本机注册 TOTP 第二因素")
			return
		}
		if body.TOTP == "" {
			writeErr(w, http.StatusUnauthorized, "twofa_code_required", "请输入 TOTP 验证码")
			return
		}
		if err := d.TwoFA.Verify(body.TOTP); err != nil {
			s.recordLoginFail(r)
			writeErr(w, http.StatusUnauthorized, "bad_credentials", "凭据不正确")
			return
		}
	} else if body.Recovery != "" {
		// Recovery codes are local-only.
		if d := s.dep(); d.TwoFA != nil {
			if err := d.TwoFA.UseRecovery(body.Recovery, true); err != nil {
				s.recordLoginFail(r)
				writeErr(w, http.StatusUnauthorized, "bad_credentials", "凭据不正确")
				return
			}
		}
	}
	s.recordLoginSuccess(r)
	s.inc("auth_success_total", map[string]string{"kind": "login"})
	if err := s.createSession(w, r); err != nil {
		writeErr(w, http.StatusInternalServerError, "session_failed", "创建会话失败")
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
			"error": map[string]any{"code": "rate_limited", "message": "尝试过于频繁，请稍后再试", "retry_after_s": retry},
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
		if d := s.dep(); d.Sessions != nil {
			if sess, err := d.Sessions.Validate(c.Value); err == nil {
				_ = d.Sessions.Revoke(sess.ID)
			}
		}
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: "", Path: "/", HttpOnly: true,
		SameSite: http.SameSiteStrictMode, MaxAge: -1,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	out := map[string]any{"ok": true, "authenticated": true,
		"remote": s.isRemoteRequest(r), "version": d.Version}
	if d.TwoFA != nil {
		out["twofa_enrolled"] = d.TwoFA.Enrolled()
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) queueDepth() int {
	if s.sched == nil {
		return 0
	}
	return s.sched.QueueDepth()
}

func (s *Server) pendingApprovals() []map[string]any {
	if s.sched == nil {
		return []map[string]any{}
	}
	if p := s.sched.PendingApprovals(); p != nil {
		return p
	}
	return []map[string]any{}
}

func (s *Server) handleListWorkflows(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeErr(w, http.StatusServiceUnavailable, "store_unavailable", "存储未就绪")
		return
	}
	wfs, err := s.store.ListWorkflows(50)
	if err != nil {
		s.logWarn("list_workflows_failed", "err", err.Error())
		writeErr(w, http.StatusInternalServerError, "store_error", "读取任务列表失败")
		return
	}
	out := make([]any, 0, len(wfs))
	for i, wf := range wfs {
		if i < 10 { // node statuses for the recent ones (canvas)
			runs, _ := s.store.NodeRuns(wf.ID)
			out = append(out, workflowDTOWithRuns(wf, runs))
		} else {
			out = append(out, workflowDTO(wf))
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"workflows": out, "approvals": s.pendingApprovals(), "queue_depth": s.queueDepth(),
	})
}

func (s *Server) handleGetWorkflow(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeErr(w, http.StatusServiceUnavailable, "store_unavailable", "存储未就绪")
		return
	}
	id := r.PathValue("id")
	wf, err := s.store.GetWorkflow(id)
	if err != nil || wf == nil {
		writeErr(w, http.StatusNotFound, "not_found", "任务不存在")
		return
	}
	runs, _ := s.store.NodeRuns(id)
	events, _ := s.store.Events(id, 200)
	runDTOs := make([]any, 0, len(runs))
	for _, run := range runs {
		runDTOs = append(runDTOs, nodeRunDTO(run))
	}
	if events == nil {
		events = []map[string]any{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"workflow": workflowDTOWithRuns(wf, runs), "runs": runDTOs, "events": events,
		"approvals": s.pendingApprovals(),
	})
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

func normalizeKeys(raw map[string]json.RawMessage) map[string]json.RawMessage {
	out := make(map[string]json.RawMessage, len(raw))
	for k, v := range raw {
		nk := strings.ToLower(strings.ReplaceAll(k, "_", ""))
		out[nk] = v
	}
	return out
}

func getField[T any](m map[string]json.RawMessage, key string, dst *T) {
	if raw, ok := m[key]; ok {
		_ = json.Unmarshal(raw, dst)
	}
}

func parseNodeRequest(raw json.RawMessage) (nodeRequest, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nodeRequest{}, err
	}
	nm := normalizeKeys(m)
	var n nodeRequest
	getField(nm, "id", &n.ID)
	getField(nm, "type", &n.Type)
	getField(nm, "preset", &n.Preset)
	getField(nm, "inputs", &n.Inputs)
	getField(nm, "config", &n.Config)
	getField(nm, "permissions", &n.Permissions)
	getField(nm, "successcriteria", &n.SuccessCriteria)
	getField(nm, "timeoutms", &n.TimeoutMs)
	getField(nm, "sideeffect", &n.SideEffect)
	getField(nm, "dependson", &n.DependsOn)
	return n, nil
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	snap := map[string]any{}
	if s.metrics != nil {
		snap = s.metrics.Snapshot()
	}
	snap["queue_depth"] = s.queueDepth()
	snap["pending_approvals"] = len(s.mergedApprovals())
	snap["rss_mb"] = rssMB(snap)
	if up, ok := snap["uptime_s"].(float64); ok {
		snap["uptime"] = (time.Duration(up) * time.Second).Round(time.Second).String()
	}
	if d := s.dep(); d.Tasks != nil {
		snap["lease"] = d.Tasks.Lease()
		snap["task_queue"] = d.Tasks.QueueSnapshot()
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

	addJSON("runtime.json", map[string]any{
		"go_version": runtime.Version(), "os": runtime.GOOS, "arch": runtime.GOARCH,
		"num_cpu": runtime.NumCPU(), "goroutines": runtime.NumGoroutine(),
		"generated_at": time.Now().UTC().Format(time.RFC3339),
	})

	if s.cfg != nil {
		addJSON("config-summary.json", map[string]any{
			"model":  s.diagnosticsModel(),
			"ui":     map[string]any{"mode": s.cfg.UI.Mode, "listen": s.cfg.UI.Listen},
			"search": map[string]any{"mode": s.cfg.Search.Mode},
			"limits": map[string]any{
				"daemon_rss_hard_mb": s.cfg.Limits.DaemonRSSHardMB,
				"max_llm_jobs":       s.cfg.Limits.MaxLLMJobs,
			},
			"security": map[string]any{
				"default_deny": s.cfg.Security.DefaultDeny,
				"allow_lan":    s.cfg.Security.AllowLAN,
				"allow_remote": s.cfg.Security.AllowRemote,
			},
		})
	}

	if s.store != nil {
		if wfs, err := s.store.ListWorkflows(50); err == nil {
			summaries := make([]any, 0, len(wfs))
			for _, wf := range wfs {
				summaries = append(summaries, map[string]any{
					"id": wf.ID, "title": wf.Title, "status": string(wf.Status),
					"nodes":      len(wf.Nodes),
					"created_at": wf.CreatedAt.Format(time.RFC3339),
					"updated_at": wf.UpdatedAt.Format(time.RFC3339),
				})
			}
			addJSON("workflows-summary.json", summaries)
		}
	}
	if d := s.dep(); d.Backup != nil || d.Watchdog != nil || d.Resource != nil || d.Cron != nil {
		extra := map[string]any{"pending_approvals": len(s.mergedApprovals())}
		if d.Watchdog != nil {
			extra["watchdog"] = d.Watchdog.Last()
		}
		if d.Resource != nil {
			dec := d.Resource.Last()
			extra["resource"] = map[string]any{"level": dec.Level.String(),
				"allow_dispatch": dec.AllowDispatch, "reasons": dec.Reasons}
		}
		if d.Backup != nil {
			if list, err := d.Backup.List(); err == nil {
				extra["backups"] = list
			}
		}
		if d.Cron != nil {
			extra["cron"] = d.Cron.List()
		}
		if d.Skills != nil {
			if list, err := d.Skills.List(); err == nil {
				names := make([]any, 0, len(list))
				for _, sk := range list {
					names = append(names, map[string]any{"id": sk.Manifest.ID,
						"status": string(sk.Status), "hash": sk.Hash})
				}
				extra["skills"] = names
			}
		}
		if d.MCP != nil {
			if list, err := d.MCP.List(); err == nil {
				names := make([]any, 0, len(list))
				for _, srv := range list {
					names = append(names, map[string]any{"name": srv.Config.Name,
						"status": string(srv.Status), "hash": srv.Hash})
				}
				extra["mcp"] = names
			}
		}
		addJSON("system-summary.json", extra)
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

// diagnosticsModel reports current (hot-swapped) model settings with
// the API key reduced to a boolean — never the key itself.
func (s *Server) diagnosticsModel() map[string]any {
	if s.llm != nil {
		cur := s.llm.Settings()
		return map[string]any{
			"base_url": cur.BaseURL, "name": cur.Model,
			"api_key_set": cur.APIKey != "",
		}
	}
	return map[string]any{"provider": s.cfg.Model.Provider, "base_url": s.cfg.Model.BaseURL, "name": s.cfg.Model.Name}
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

// ---------- DTOs (stable snake_case wire format for the UI) ----------

func workflowDTO(wf *state.Workflow) map[string]any {
	return workflowDTOWithRuns(wf, nil)
}

func workflowDTOWithRuns(wf *state.Workflow, runs []*state.NodeRun) map[string]any {
	if wf == nil {
		return nil
	}
	runStatus := map[string]string{}
	latestRun := map[string]*state.NodeRun{}
	for _, run := range runs { // NodeRuns is chronological: last wins
		runStatus[run.NodeID] = string(run.Status)
		latestRun[run.NodeID] = run
	}
	nodes := make([]any, 0, len(wf.Nodes))
	edges := make([]any, 0)
	for _, n := range wf.Nodes {
		name, _ := n.Config["name"].(string)
		if name == "" {
			name = n.Goal
		}
		if name == "" {
			name = n.ID
		}
		objective := n.Goal
		if objective == "" {
			objective, _ = n.Inputs["objective"].(string)
		}
		if objective == "" {
			objective, _ = n.Inputs["prompt"].(string)
		}
		x, _ := n.Config["x"].(float64)
		y, _ := n.Config["y"].(float64)
		nodeDTO := map[string]any{
			"id": n.ID, "type": string(n.Type), "preset": n.Preset,
			"role": n.Role, "goal": n.Goal, "name": name, "objective": objective,
			"x": x, "y": y, "status": firstNonEmptyStr(runStatus[n.ID], "queued"),
			"inputs": n.Inputs, "outputs": n.Outputs, "config": n.Config,
			"permissions": n.Permissions, "success_criteria": n.SuccessCriteria,
			"timeout_ms": n.TimeoutMs, "side_effect": string(n.SideEffect),
			"depends_on": n.DependsOn, "idempotency_key": n.IdempotencyKey,
		}
		// exposed: missing in config means true; explicit false hides.
		exposed := true
		if v, ok := n.Config["exposed"].(bool); ok {
			exposed = v
		}
		nodeDTO["exposed"] = exposed
		// Failure identity on every node DTO (empty when healthy)
		// so the canvas/detail never has to dig into runs.
		nodeDTO["error_code"] = ""
		nodeDTO["error_message"] = ""
		nodeDTO["next_hint"] = ""
		if run := latestRun[n.ID]; run != nil && run.Output != nil {
			nodeDTO["next_hint"] = run.Output.NextHint
			if run.Output.Error != nil {
				nodeDTO["error_code"] = run.Output.Error.Code
				nodeDTO["error_message"] = run.Output.Error.Message
			}
			if nodeDTO["error_code"] == "" {
				nodeDTO["error_code"] = dataString(run.Output.Data, "error_code")
			}
			if nodeDTO["error_message"] == "" {
				nodeDTO["error_message"] = dataString(run.Output.Data, "error")
			}
			if nodeDTO["error_message"] == "" &&
				(run.Status == state.NodeStatusFailed || run.Status == state.NodeStatusUnknown) {
				nodeDTO["error_message"] = run.Output.Summary
			}
			nodeDTO["reasoning"] = dataString(run.Output.Data, "reasoning", "thinking")
			nodeDTO["content"] = dataString(run.Output.Data, "content", "output", "raw")
			nodeDTO["output"] = dataString(run.Output.Data, "output", "content", "raw")
		}
		if run := latestRun[n.ID]; run != nil && nodeDTO["error_code"] == "" && run.ErrorCode != "" {
			nodeDTO["error_code"] = run.ErrorCode
		}
		// Run timing for the canvas params panel (elapsed is shown
		// there only, never inside the node card).
		if run := latestRun[n.ID]; run != nil {
			if run.StartedAt != nil {
				nodeDTO["started_at"] = run.StartedAt.Format(time.RFC3339)
			}
			if run.FinishedAt != nil {
				nodeDTO["finished_at"] = run.FinishedAt.Format(time.RFC3339)
			}
			if run.StartedAt != nil && run.FinishedAt != nil {
				nodeDTO["duration_ms"] = run.FinishedAt.Sub(*run.StartedAt).Milliseconds()
			}
		}
		nodes = append(nodes, nodeDTO)
		for _, dep := range n.DependsOn {
			edges = append(edges, map[string]any{"from": dep, "to": n.ID, "kind": "envelope"})
		}
	}
	// Task-center fields ride along so canvas and task list agree.
	agg := workflowTaskDTO(wf, runs)
	return map[string]any{
		"id": wf.ID, "title": wf.Title, "name": wf.Title, "template": wf.Template,
		"status": string(wf.Status), "kind": "workflow", "workflow_id": wf.ID,
		"progress": agg["progress"], "progress_label": agg["progress_label"],
		"error": agg["error"], "error_code": agg["error_code"],
		"error_message": agg["error_message"], "next_hint": agg["next_hint"],
		"output": agg["output"], "content": agg["content"],
		"reasoning": agg["reasoning"], "summary": agg["summary"],
		"started_at": agg["started_at"], "finished_at": agg["finished_at"],
		"duration_ms": agg["duration_ms"], "tokens_used": agg["tokens_used"],
		"node_count": agg["node_count"], "nodes_done": agg["nodes_done"],
		"nodes_failed": agg["nodes_failed"], "current_node": agg["current_node"],
		"nodes": nodes, "edges": edges,
		"created_at": wf.CreatedAt.Format(time.RFC3339),
		"updated_at": wf.UpdatedAt.Format(time.RFC3339),
	}
}

func nodeRunDTO(run *state.NodeRun) map[string]any {
	if run == nil {
		return nil
	}
	dto := map[string]any{
		"run_id": run.RunID, "workflow_id": run.WorkflowID, "node_id": run.NodeID,
		"attempt": run.Attempt, "status": string(run.Status),
		"error_code": run.ErrorCode, "error_message": "", "next_hint": "",
		"reasoning": "", "content": "", "output_text": "",
		"side_effect_state": run.SideEffectState,
	}
	if run.StartedAt != nil && run.FinishedAt != nil {
		dto["duration_ms"] = run.FinishedAt.Sub(*run.StartedAt).Milliseconds()
	} else {
		dto["duration_ms"] = durationMs(run.StartedAt, run.FinishedAt)
	}
	if run.StartedAt != nil {
		dto["started_at"] = run.StartedAt.Format(time.RFC3339)
	}
	if run.FinishedAt != nil {
		dto["finished_at"] = run.FinishedAt.Format(time.RFC3339)
	}
	if run.Output != nil {
		out := map[string]any{
			"status": state.NormalizeEnvelopeStatus(run.Output.Status), "summary": run.Output.Summary,
			"artifacts": run.Output.Artifacts, "data": run.Output.Data,
			"next_hint": run.Output.NextHint,
		}
		if run.Output.Error != nil {
			out["error"] = map[string]any{"code": run.Output.Error.Code, "message": run.Output.Error.Message}
			if dto["error_code"] == "" {
				dto["error_code"] = run.Output.Error.Code
			}
			dto["error_message"] = run.Output.Error.Message
		}
		if dto["error_code"] == "" {
			dto["error_code"] = dataString(run.Output.Data, "error_code")
		}
		if dto["error_message"] == "" {
			dto["error_message"] = dataString(run.Output.Data, "error")
		}
		dto["next_hint"] = run.Output.NextHint
		dto["reasoning"] = dataString(run.Output.Data, "reasoning", "thinking")
		dto["content"] = dataString(run.Output.Data, "content", "output", "raw")
		dto["output_text"] = dataString(run.Output.Data, "output", "content", "raw")
		dto["tokens_used"] = tokensFromData(run.Output.Data)
		dto["output"] = out
	}
	return dto
}
