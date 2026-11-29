// Package mtproto: HTTP surface of the MTProto sidecar — the port of
// mtgateway/app.py. Same routes, same JSON shapes, same metric names;
// the only contract change is the adapter allowlist: unknown methods
// answer 501 with the supported list instead of Pyrogram's getattr.
package mtproto

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/pprof"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/coder/websocket"

	"github.com/DovBerKaplan/tg-session-gateway/internal/config"
	"github.com/DovBerKaplan/tg-session-gateway/internal/health"
	"github.com/DovBerKaplan/tg-session-gateway/internal/lock"
	"github.com/DovBerKaplan/tg-session-gateway/internal/rateguard"
	"github.com/DovBerKaplan/tg-session-gateway/internal/store"
	"github.com/DovBerKaplan/tg-session-gateway/internal/tracing"
	"github.com/DovBerKaplan/tg-session-gateway/internal/version"
)

// App is the whole MTProto sidecar: store, session manager, admin,
// health and metrics wired together with graceful shutdown.
type App struct {
	Cfg    config.MTProto
	Store  *store.MT
	Mgr    *Manager
	Health *health.Storage
	Beat   *health.Beat
	Boot   *health.BootTracker

	// Clients resolves per-consumer bearer tokens (allowlist + scope).
	Clients *ClientIndex

	SafeMode atomic.Bool

	maintStop chan struct{}
	houseStop chan struct{}
	closeOnce sync.Once
	srv       *http.Server
	// adminSrv is non-nil when GW_ADMIN_PORT splits the operator surface
	// onto its own (unexposed) listener.
	adminSrv *http.Server
}

// NewApp wires everything (production client factory: gotd).
func NewApp(cfg config.MTProto) (*App, error) {
	return newApp(cfg, false)
}

// newApp builds the app; skipRestore defers RestoreAll to the caller —
// in-package tests use it to inject a fake ClientFactory BEFORE any
// supervisor starts (boot restore would otherwise dial real Telegram).
func newApp(cfg config.MTProto, skipRestore bool) (*App, error) {
	h := health.NewStorage()
	st, err := store.OpenMT(cfg.DataDir, cfg.FernetKey, cfg.Storage.Durability, cfg.DataDir+"/backups", h)
	if err != nil {
		return nil, err
	}
	app := &App{
		Cfg:       cfg,
		Store:     st,
		Mgr:       NewManager(cfg, st, h),
		Health:    h,
		Boot:      &health.BootTracker{Path: cfg.DataDir + "/boot_history.json"},
		Clients:   NewClientIndex(st),
		maintStop: make(chan struct{}),
		houseStop: make(chan struct{}),
	}
	if err := app.Clients.Reload(); err != nil {
		slog.Error("client index load failed — client tokens will not authenticate until reloaded", "err", err)
	}
	app.Beat = health.NewBeat()
	app.buildLifecycle(skipRestore)

	mux := http.NewServeMux()
	if cfg.AdminPort > 0 {
		app.publicRoutes(mux)
		adminMux := http.NewServeMux()
		app.adminRoutes(adminMux)
		app.adminSrv = &http.Server{
			Addr:              fmt.Sprintf("%s:%d", cfg.Host, cfg.AdminPort),
			Handler:           adminMux,
			ReadHeaderTimeout: 10 * time.Second, // slowloris guard
			IdleTimeout:       120 * time.Second,
			// no WriteTimeout on purpose: getUpdates long-polls up to 50s
			// and the WS connections stream indefinitely
		}
	} else {
		app.routes(mux)
	}
	app.srv = &http.Server{
		Addr:              fmt.Sprintf("%s:%d", cfg.Host, cfg.Port),
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second, // slowloris guard
		IdleTimeout:       120 * time.Second,
		// no WriteTimeout on purpose: getUpdates long-polls up to 50s
		// and the WS connections stream indefinitely
	}
	return app, nil
}

// buildLifecycle runs the boot sequence (safe-mode check, restore,
// housekeeping and maintenance loops).
func (a *App) buildLifecycle(skipRestore bool) {
	go a.housekeepingLoop()
	go a.maintenanceLoop()

	// crash-loop guard: too many boots in the window → SAFE MODE
	safe, boots := a.Boot.RecordBoot()
	a.SafeMode.Store(safe)
	restored := 0
	if safe {
		slog.Error("SAFE MODE: boots in the last window — sessions stay on disk, nothing auto-connects. Ack via POST /v1/admin/safe-mode/ack",
			"boots", boots, "window_s", 600)
	} else if skipRestore {
		// caller restores after wiring the client factory
	} else {
		restored = a.Mgr.RestoreAll(context.Background())
	}
	if bad := a.Store.VerifyTokens(); len(bad) > 0 {
		slog.Error("GW_FERNET_KEY cannot decrypt tokens (wrong key? those sessions will not start)",
			"aliases", strings.Join(bad, ", "))
	}
	slog.Info("MTProto gateway up", "restored", restored, "version", version.Version)
}

// housekeepingLoop runs the 60s pass: state snapshots, idempotency
// cleanup, queue TTL enforcement (GW_UPDATE_TTL_S).
func (a *App) housekeepingLoop() {
	t := time.NewTicker(60 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-a.houseStop:
			return
		case <-t.C:
			a.Store.IdempotencyCleanup()
			ttl := a.Cfg.Policy.UpdateTTLS
			cutoff := wallNow() - ttl
			for _, s := range a.Mgr.Sessions() {
				droppedMem := s.PruneExpiredUpdates(ttl)
				droppedDB := a.Store.QueueTTLCleanup(s.Alias, cutoff)
				if droppedMem > 0 || droppedDB > 0 {
					slog.Info("TTL pruned updates", "alias", s.Alias,
						"in_memory", droppedMem, "persisted", droppedDB)
				}
			}
		}
	}
}

// maintenanceLoop runs the periodic integrity/backup/retention sweep.
func (a *App) maintenanceLoop() {
	interval := a.Cfg.Storage.MaintenanceInterval
	if interval <= 0 {
		return
	}
	t := time.NewTicker(time.Duration(interval * float64(time.Second)))
	defer t.Stop()
	for {
		select {
		case <-a.maintStop:
			return
		case <-t.C:
			store.MaintenancePass(
				[]string{a.Store.Path},
				a.Cfg.DataDir+"/backups", a.Health,
				a.Cfg.Storage.BackupKeep, a.Cfg.Storage.BackupInterval,
				"DELETE FROM admin_audit WHERE CAST(strftime('%s', ts) AS REAL) < ?",
				a.Cfg.Storage.AuditRetentionDays)
		}
	}
}

// Close drains everything (graceful shutdown path); idempotent.
func (a *App) Close() {
	a.closeOnce.Do(func() {
		close(a.maintStop)
		close(a.houseStop)
		a.Beat.Stop()
		a.Mgr.Shutdown()
		a.Store.Close()
	})
}

// ListenAndServe blocks serving HTTP (both listeners when split).
func (a *App) ListenAndServe() error {
	if a.adminSrv != nil {
		go func() { _ = a.adminSrv.ListenAndServe() }()
	}
	return a.srv.ListenAndServe()
}

// Shutdown gracefully drains in-flight requests.
func (a *App) Shutdown(ctx context.Context) error {
	if a.adminSrv != nil {
		_ = a.adminSrv.Shutdown(ctx)
	}
	return a.srv.Shutdown(ctx)
}

// RunServe blocks until SIGTERM/SIGINT.
func (a *App) RunServe() error {
	shutdownTracing, err := tracing.Setup(context.Background(), a.Cfg.OTELEndpoint, "mtproto")
	if err != nil {
		return err
	}
	defer func() { _ = shutdownTracing(context.Background()) }()
	errCh := make(chan error, 1)
	go func() { errCh <- a.ListenAndServe() }()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	select {
	case <-sig:
	case err := <-errCh:
		if err != nil && err != http.ErrServerClosed {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	_ = a.Shutdown(ctx)
	a.Close()
	return nil
}

// ── routing ────────────────────────────────────────────────────────

func (a *App) routes(mux *http.ServeMux) {
	a.publicRoutes(mux)
	a.adminRoutes(mux)
}

// publicRoutes is the consumer surface: method proxy, getUpdates, WS
// push, files and the kubelet probes.
func (a *App) publicRoutes(mux *http.ServeMux) {
	// the dedicated getUpdates route is strictly more specific than
	// {method}, so ServeMux picks it — no delegation needed.
	mux.HandleFunc("POST /v1/sessions/{alias}/getUpdates", a.handleGetUpdates)
	mux.HandleFunc("POST /v1/sessions/{alias}/{method}", a.handleProxyMethod)
	// bot-UI REST aliases (user sessions) — the same adapters, so the
	// client allowlist, E4 pause, lanes and rate guard apply unchanged
	mux.HandleFunc("POST /v1/sessions/{alias}/callback", a.handleNamedMethod("request_callback_answer"))
	mux.HandleFunc("POST /v1/sessions/{alias}/inline/query", a.handleNamedMethod("get_inline_bot_results"))
	mux.HandleFunc("POST /v1/sessions/{alias}/inline/send", a.handleNamedMethod("send_inline_bot_result"))
	// storage-message media descriptors with a Bot API file id (bot sessions)
	mux.HandleFunc("POST /v1/sessions/{alias}/messages/get", a.handleNamedMethod("get_media"))
	// token is embedded mid-segment: manual parsing, like /tgapi/
	mux.HandleFunc("POST /v1/token/", a.handleProxyByToken)

	mux.HandleFunc("GET /v1/sessions/{alias}/updates", a.handleWSUpdates)
	mux.HandleFunc("GET /v1/sessions/{alias}/health", a.handleSessionHealth)
	mux.HandleFunc("GET /v1/sessions/{alias}/files/{file_id}", a.handleDownloadFile)

	mux.HandleFunc("GET /healthz", a.handleHealthz)
	mux.HandleFunc("GET /readyz", a.handleReadyz)
}

// mountPprof attaches net/http/pprof behind the admin secret, only
// when GW_PPROF=1 — operator tooling on the admin listener, never on
// the session API surface.
func (a *App) mountPprof(mux *http.ServeMux) {
	if !a.Cfg.Pprof {
		return
	}
	auth := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !a.adminAuthed(r) {
				writeJSON(w, 401, map[string]any{"ok": false, "error_code": 401})
				return
			}
			h(w, r)
		}
	}
	mux.HandleFunc("GET /debug/pprof/", auth(pprof.Index))
	mux.HandleFunc("GET /debug/pprof/cmdline", auth(pprof.Cmdline))
	mux.HandleFunc("GET /debug/pprof/profile", auth(pprof.Profile))
	mux.HandleFunc("GET /debug/pprof/symbol", auth(pprof.Symbol))
	mux.HandleFunc("GET /debug/pprof/trace", auth(pprof.Trace))
}

// adminRoutes is the operator surface: /v1/admin/* and /metrics.
func (a *App) adminRoutes(mux *http.ServeMux) {
	a.mountPprof(mux)
	mux.HandleFunc("POST /v1/admin/sessions", a.adminRegister)
	mux.HandleFunc("GET /v1/admin/status", a.adminStatus)
	mux.HandleFunc("POST /v1/admin/sessions/{alias}/pause", a.adminPause)
	mux.HandleFunc("POST /v1/admin/sessions/{alias}/resume", a.adminResume)
	mux.HandleFunc("POST /v1/admin/sessions/{alias}/drain", a.adminDrain)
	mux.HandleFunc("POST /v1/admin/sessions/{alias}/restart", a.adminRestart)
	mux.HandleFunc("POST /v1/admin/safe-mode/ack", a.adminSafeModeAck)
	mux.HandleFunc("GET /v1/admin/sessions/{alias}/deadletters", a.adminListDeadLetters)
	mux.HandleFunc("DELETE /v1/admin/sessions/{alias}/deadletters", a.adminClearDeadLetters)
	mux.HandleFunc("DELETE /v1/admin/sessions/{alias}", a.adminDelete)
	mux.HandleFunc("POST /v1/admin/sessions/{alias}/pause_sending", a.adminPauseSending)
	mux.HandleFunc("POST /v1/admin/sessions/{alias}/resume_sending", a.adminResumeSending)
	mux.HandleFunc("POST /v1/admin/sessions/{alias}/paid", a.adminSetPaid)
	mux.HandleFunc("POST /v1/admin/sessions/{alias}/login/start", a.adminLoginStart)
	mux.HandleFunc("POST /v1/admin/sessions/{alias}/login/code", a.adminLoginCode)
	mux.HandleFunc("POST /v1/admin/sessions/{alias}/login/password", a.adminLoginPassword)
	mux.HandleFunc("POST /v1/admin/sessions/{alias}/import", a.adminImportSession)
	mux.HandleFunc("POST /v1/admin/clients", a.adminRegisterClient)
	mux.HandleFunc("GET /v1/admin/clients", a.adminListClients)
	mux.HandleFunc("POST /v1/admin/clients/{id}", a.adminUpdateClient)
	mux.HandleFunc("DELETE /v1/admin/clients/{id}", a.adminRevokeClient)
	mux.HandleFunc("GET /v1/admin/audit", a.adminAudit)

	mux.HandleFunc("GET /metrics", a.handleMetrics)
}

func (a *App) adminAuthed(r *http.Request) bool {
	return bearerOK(r.Header.Get("Authorization"), a.Cfg.AdminSecret)
}

// resolveCaller maps the request bearer to a Caller: a per-client token
// (allowlist + session scope), or the legacy GW_APP_SECRET while
// GW_LEGACY_APP_SECRET is on. Nil means 401.
func (a *App) resolveCaller(r *http.Request) *Caller {
	header := r.Header.Get("Authorization")
	if !strings.HasPrefix(header, "Bearer ") {
		return nil
	}
	got := strings.TrimPrefix(header, "Bearer ")
	if got == "" {
		return nil
	}
	if a.Cfg.LegacyAppSecret && bearerOK(header, a.Cfg.AppSecret) {
		return legacyCaller("")
	}
	return a.Clients.Resolve(got)
}

// ── method proxy ───────────────────────────────────────────────────

// handleProxyMethod is POST /v1/sessions/{alias}/{method}.
func (a *App) handleProxyMethod(w http.ResponseWriter, r *http.Request) {
	a.proxySessionMethod(w, r, r.PathValue("method"))
}

// handleNamedMethod serves a fixed-method REST alias of the proxy.
func (a *App) handleNamedMethod(method string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { a.proxySessionMethod(w, r, method) }
}

func (a *App) proxySessionMethod(w http.ResponseWriter, r *http.Request, method string) {
	alias := r.PathValue("alias")
	caller := a.resolveCaller(r)
	if caller == nil {
		writeJSON(w, 401, map[string]any{"ok": false, "error_code": 401})
		return
	}
	if !caller.SessionAllowed(alias) {
		writeJSON(w, 403, map[string]any{"ok": false, "error_code": 403,
			"description": "session not in this client's scope: " + alias})
		return
	}
	s := a.Mgr.Get(alias)
	if s == nil {
		writeJSON(w, 404, map[string]any{"ok": false, "error_code": 404, "description": "unknown session: " + alias})
		return
	}
	a.dispatchProxy(w, r, s, method, caller)
}

// handleProxyByToken is POST /v1/token/bot<token>/<method> — the same
// contract for consumers that only hold the bot token.
func (a *App) handleProxyByToken(w http.ResponseWriter, r *http.Request) {
	caller := a.resolveCaller(r)
	if caller == nil {
		writeJSON(w, 401, map[string]any{"ok": false, "error_code": 401})
		return
	}
	token, method, ok := splitBotTokenPath(r.URL.Path, "/v1/token")
	if !ok {
		writeJSON(w, 404, map[string]any{"ok": false, "error_code": 404})
		return
	}
	s := a.Mgr.FindByToken(token)
	if s == nil {
		writeJSON(w, 404, map[string]any{"ok": false, "error_code": 404, "description": "unknown bot token"})
		return
	}
	if !caller.SessionAllowed(s.Alias) {
		writeJSON(w, 403, map[string]any{"ok": false, "error_code": 403,
			"description": "session not in this client's scope: " + s.Alias})
		return
	}
	a.dispatchProxy(w, r, s, method, caller)
}

// splitBotTokenPath parses "<prefix>/bot<token>/<rest>" paths.
func splitBotTokenPath(path, prefix string) (token, rest string, ok bool) {
	p := strings.TrimPrefix(path, prefix)
	p = strings.TrimPrefix(p, "/")
	if !strings.HasPrefix(p, "bot") {
		return "", "", false
	}
	remainder := p[len("bot"):]
	idx := strings.Index(remainder, "/")
	if idx < 0 {
		return "", "", false
	}
	return remainder[:idx], remainder[idx+1:], true
}

// extractChatRef resolves the rate-guard chat scope: chat_id, else
// chat_username, else chat; numeric strings coerce, anything else (a
// @username) has no numeric scope.
func extractChatRef(body map[string]any) *int64 {
	var v any
	for _, k := range []string{"chat_id", "chat_username", "chat"} {
		if val, ok := body[k]; ok && val != nil && val != "" {
			v = val
			break
		}
	}
	if v == nil {
		return nil
	}
	switch n := v.(type) {
	case float64:
		c := int64(n)
		return &c
	case int64:
		return &n
	case int:
		c := int64(n)
		return &c
	case string:
		numeric := strings.TrimLeft(n, "-")
		if numeric != "" && isAllDigits(numeric) {
			if i, err := strconv.ParseInt(n, 10, 64); err == nil {
				return &i
			}
		}
	}
	return nil
}

func isAllDigits(s string) bool {
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// dispatchProxy is the shared alias/token proxy body — the port of
// proxy_method: caller allowlist, idempotency, E4 pause, rate guard,
// adapter allowlist, flood-wait reporting.
func (a *App) dispatchProxy(w http.ResponseWriter, r *http.Request, s *Session, method string, caller *Caller) {
	rctx, span := tracing.Tracer("mtproto").Start(r.Context(), "tggw.mtproxy",
		trace.WithAttributes(
			attribute.String("tggw.method", method),
			attribute.String("tggw.alias", s.Alias),
		))
	defer span.End()
	r = r.WithContext(rctx)
	if !caller.MethodAllowed(method) {
		writeJSON(w, 403, map[string]any{
			"ok": false, "error_code": 403,
			"description": "method not in this client's allowlist: " + method,
		})
		return
	}
	if s.LiveClient() == nil {
		writeJSON(w, 503, map[string]any{
			"ok": false, "error_code": 503,
			"description": "session state: " + string(s.CurrentState()),
			"retry_in":    3,
		})
		return
	}

	body := map[string]any{}
	raw, readErr := readAll(r)
	if readErr != nil && isTooLarge(readErr) {
		writeJSON(w, 413, map[string]any{
			"ok": false, "error_code": 413,
			"description": "request body exceeds the gateway limit",
		})
		return
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &body); err != nil {
			writeJSON(w, 400, map[string]any{"ok": false, "error_code": 400, "description": "invalid JSON body"})
			return
		}
	}

	chatRef := extractChatRef(body)

	// E2: idempotency — atomic claim; a FAILED send releases the key,
	// only a completed send suppresses replays.
	idemKey := ""
	if k, ok := body["_idempotency_key"].(string); ok {
		idemKey = k
		delete(body, "_idempotency_key")
	}
	if idemKey != "" {
		if s.CheckIdempotency(idemKey) == "replay" {
			writeJSON(w, 200, map[string]any{
				"ok": true, "result": nil, "idempotent_replay": true,
				"description": "duplicate send suppressed (idempotency key already seen)",
			})
			return
		}
	}

	// E4: send-paused sessions accept reads, reject writes
	if s.SendPausedNow() && !isReadMethod(method) {
		writeJSON(w, 423, map[string]any{
			"ok": false, "error_code": 423,
			"description": "sending is paused for this session (E4)",
		})
		return
	}

	// rate guard admission
	paidRequested := false
	if v, ok := body["allow_paid_broadcast"].(bool); ok {
		paidRequested = v
	}
	s.Guard.EnterPaidLane(paidRequested)
	defer s.Guard.ExitPaidLane()
	if paidRequested && !s.Guard.PaidEnabled {
		writeJSON(w, 403, map[string]any{
			"ok": false, "error_code": 403,
			"description": "paid broadcast requires gateway opt-in",
		})
		return
	}

	// rate guard admission through the lane scheduler: interactive
	// first, bulk last, round-robin between clients within a lane
	lane := MethodLane(strings.ToLower(method), caller.Lane)
	admitted := false
	if a.Cfg.Policy.OnLimit == "reject" {
		admitted = s.Guard.TryAcquire(method, chatRef)
	} else {
		deadline := time.Now().Add(time.Duration(a.Cfg.Policy.QueueWaitTimeout * float64(time.Second)))
		admitted = s.lanes.Admit(r.Context(), lane, caller.ID, deadline, func() bool {
			return s.Guard.TryAcquire(method, chatRef)
		})
	}
	if !admitted {
		s.noteSynthetic429()
		retry := s.Guard.WaitTime(method, chatRef)
		if retry < 1.0 {
			retry = 1.0
		} else if retry > 60.0 {
			retry = 60.0
		}
		writeJSON(w, 429, map[string]any{
			"ok": false, "error_code": 429,
			"description": fmt.Sprintf("Too Many Requests: retry after %d", int(retry)),
			"parameters":  map[string]any{"retry_after": int(retry)},
		})
		return
	}

	client := s.LiveClient()
	result, err := Dispatch(r.Context(), client, method, body)

	if err == ErrUnsupported {
		writeJSON(w, 501, map[string]any{
			"ok": false, "error_code": 501,
			"description": "unsupported method (not in the adapter allowlist): " + method +
				"; supported: " + strings.Join(SupportedMethods(), ", "),
		})
		return
	}

	if err != nil {
		// the send FAILED — release the claim so a retry is not suppressed
		if idemKey != "" {
			a.Store.IdempotencyFail(s.Alias, idemKey)
		}
		if info := rateguard.ParseFloodWait(err.Error()); info != nil {
			s.noteRealFloodWait()
			// account-level flood (no chat scope): degrade the lanes —
			// bulk pauses for the full wait, normal for half
			if chatRef == nil {
				s.lanes.PauseForFlood(float64(info.Wait))
			}
			adaptive := s.Guard.ReportFloodWait(err.Error(), chatRef)
			retry := info.Wait
			if adaptive != nil {
				if aw := s.Guard.AdaptiveWait(adaptive, chatRef); aw > 0 {
					retry = aw
				}
			}
			s.noteLastFloodWait(info, chatRef)
			writeJSON(w, 429, map[string]any{
				"ok": false, "error_code": 429,
				"description": fmt.Sprintf("FLOOD_WAIT: retry after %d", retry),
				"parameters":  map[string]any{"retry_after": retry},
			})
			return
		}
		msg := err.Error()
		if len(msg) > 200 {
			msg = msg[:200]
		}
		writeJSON(w, 500, map[string]any{"ok": false, "error_code": 500, "description": msg})
		return
	}

	// the send completed — the key now suppresses replays
	if idemKey != "" {
		a.Store.IdempotencyFinish(s.Alias, idemKey)
		s.NoteIdempotencyDone(idemKey)
	}
	// clear backoff on success (positive signal)
	if chatRef != nil {
		s.Guard.ClearPeerBackoff(*chatRef)
	}
	// E7: deploy-to-first-message SLO
	s.NoteFirstSend()

	writeJSON(w, 200, map[string]any{"ok": true, "result": result})
}

// isReadMethod lists calls exempt from the E4 send pause.
func isReadMethod(method string) bool {
	switch strings.ToLower(method) {
	case "answer_callback_query", "answer_inline_query", "get_updates", "getupdates",
		"get_me", "get_chat", "resolve_username",
		"get_history", "get_messages", "get_media", "get_dialogs", "get_entity",
		"get_full_channel", "get_participant", "get_participants",
		"get_inline_bot_results":
		return true
	}
	return false
}

func (s *Session) noteSynthetic429() {
	s.mu.Lock()
	s.Synthetic429++
	s.mu.Unlock()
}

func (s *Session) noteRealFloodWait() {
	s.mu.Lock()
	s.RealFloodWait++
	s.mu.Unlock()
}

func (s *Session) noteLastFloodWait(info *rateguard.FloodInfo, chatRef *int64) {
	m := map[string]any{"type": info.Type, "wait": info.Wait, "at": wallNow()}
	if chatRef != nil {
		m["chat_id"] = *chatRef
	}
	s.mu.Lock()
	s.LastFloodWait = m
	s.mu.Unlock()
}

// ── pull updates (Bot API compat) ──────────────────────────────────

// handleGetUpdates is POST /v1/sessions/{alias}/getUpdates.
// Offset mode: offset = FIRST update wanted; everything strictly below
// is acked (delivery does NOT ack). No-offset mode keeps the legacy
// delivery=ack behavior.
func (a *App) handleGetUpdates(w http.ResponseWriter, r *http.Request) {
	caller := a.resolveCaller(r)
	if caller == nil {
		writeJSON(w, 401, map[string]any{"ok": false, "error_code": 401})
		return
	}
	s := a.Mgr.Get(r.PathValue("alias"))
	if s == nil {
		writeJSON(w, 404, map[string]any{"ok": false, "error_code": 404})
		return
	}
	if !caller.SessionAllowed(s.Alias) || !caller.AllowsUpdates() {
		writeJSON(w, 403, map[string]any{"ok": false, "error_code": 403,
			"description": "update stream not in this client's allowlist/scope"})
		return
	}

	body := map[string]any{}
	raw, _ := readAll(r)
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &body) // tolerant: bad JSON pulls defaults
	}

	timeout := 0.0
	if v, ok := anyToFloat(body["timeout"]); ok {
		timeout = v
	}
	if timeout > 50.0 {
		timeout = 50.0
	}
	limit := 100
	if v, ok := anyToInt64(body["limit"]); ok && v > 0 {
		limit = int(v)
	}

	// reader-group mode: this group acks its own cursor; rows live until
	// every group (and the legacy offset) has passed them
	if group := argStr(body, "group"); group != "" {
		a.handleGroupGetUpdates(w, r, s, group, body, timeout, limit)
		return
	}

	if off, ok := anyToInt64(body["offset"]); ok {
		// Bot API offset semantics: ack everything strictly below
		_ = a.Store.QueueAck(s.Alias, off-1)
		deadline := monoNow() + timeout
		for {
			if raws := a.Store.QueuePullRaw(s.Alias, off-1, limit); len(raws) > 0 {
				writeRawSplice(w, raws)
				return
			}
			remaining := deadline - monoNow()
			if remaining <= 0 {
				writeJSON(w, 200, map[string]any{"ok": true, "result": []any{}})
				return
			}
			if remaining > 0.2 {
				remaining = 0.2
			}
			select {
			case <-r.Context().Done():
				return
			case <-time.After(time.Duration(remaining * float64(time.Second))):
			}
		}
	}

	// legacy no-offset mode: delivery = ack
	if timeout == 0 {
		updates := drainUpdateCh(s, limit)
		_ = a.Store.QueueAck(s.Alias, maxSeq(updates))
		writeJSON(w, 200, map[string]any{"ok": true, "result": updates})
		return
	}

	// long-poll
	deadline := monoNow() + timeout
	for {
		updates := drainUpdateCh(s, limit)
		if len(updates) > 0 {
			_ = a.Store.QueueAck(s.Alias, maxSeq(updates))
			writeJSON(w, 200, map[string]any{"ok": true, "result": updates})
			return
		}
		remaining := deadline - monoNow()
		if remaining <= 0 {
			writeJSON(w, 200, map[string]any{"ok": true, "result": []any{}})
			return
		}
		if remaining > 0.5 {
			remaining = 0.5
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(time.Duration(remaining * float64(time.Second))):
		}
	}
}

// handleGroupGetUpdates is the reader-group pull: cursor + filters are
// per group; the physical rows are shared (deleted once every group
// passed them, or by TTL).
func (a *App) handleGroupGetUpdates(w http.ResponseWriter, r *http.Request, s *Session, group string, body map[string]any, timeout float64, limit int) {
	// every group pull registers the group (cursor 0 until first ack) —
	// an unacked group must hold its rows; filters update whenever the
	// request carries them: {"group":"scan","channels":[…],"document_only":true}
	channels := ""
	if raw, ok := body["channels"].([]any); ok {
		if b, err := json.Marshal(raw); err == nil {
			channels = string(b)
		}
	}
	_ = a.Store.EnsureGroup(s.Alias, group, channels, argBool(body, "document_only"))
	cursor := a.Store.GroupCursorOf(s.Alias, group)
	filter := groupFilter(a.Store, cursor)

	off := cursor.AckedSeq + 1
	if req, ok := anyToInt64(body["offset"]); ok {
		off = req
		_ = a.Store.GroupAck(s.Alias, group, off-1)
	}

	deadline := monoNow() + timeout
	for {
		if raws := a.Store.QueuePullRaw(s.Alias, off-1, limit*3); len(raws) > 0 {
			if filter == nil {
				writeRawSplice(w, raws[:min(len(raws), limit)])
				return
			}
			// filtered path: decode → filter → re-encode (only groups
			// with filters pay this; the rest keep the raw splice)
			out := make([]store.RawUpdate, 0, limit)
			for _, ru := range raws {
				var u map[string]any
				if json.Unmarshal(ru.JSON, &u) != nil {
					continue
				}
				if filter(u) {
					out = append(out, ru)
					if len(out) >= limit {
						break
					}
				}
			}
			if len(out) > 0 {
				writeRawSplice(w, out)
				return
			}
		}
		remaining := deadline - monoNow()
		if remaining <= 0 {
			writeJSON(w, 200, map[string]any{"ok": true, "result": []any{}, "group": group})
			return
		}
		if remaining > 0.2 {
			remaining = 0.2
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(time.Duration(remaining * float64(time.Second))):
		}
	}
}

// groupFilter builds the group's update filter from its stored config
// (nil = accept everything).
func groupFilter(st *store.MT, cursor store.GroupCursor) func(map[string]any) bool {
	var channels map[int64]bool
	if cursor.Channels != "" {
		var list []any
		if json.Unmarshal([]byte(cursor.Channels), &list) == nil {
			channels = map[int64]bool{}
			for _, v := range list {
				if id, ok := anyToInt64(v); ok {
					channels[id] = true
				}
			}
		}
	}
	if channels == nil && !cursor.DocumentOnly {
		return nil
	}
	return func(u map[string]any) bool {
		msg, _ := u["message"].(map[string]any)
		if msg == nil {
			return false // only message updates carry a chat filter
		}
		if channels != nil {
			chat, _ := msg["chat"].(map[string]any)
			id, _ := anyToInt64(chat["id"])
			if !channels[id] {
				return false
			}
		}
		if cursor.DocumentOnly {
			media, _ := msg["media"].(map[string]any)
			if media == nil || media["_"] != "MessageMediaDocument" {
				return false
			}
		}
		return true
	}
}

// writeRawSplice answers getUpdates by joining the persisted JSON
// fragments verbatim — no per-update decode/re-encode on the hot
// consumer-pull path.
func writeRawSplice(w http.ResponseWriter, raws []store.RawUpdate) {
	var b strings.Builder
	b.WriteString(`{"ok":true,"result":[`)
	for i, r := range raws {
		if i > 0 {
			b.WriteByte(',')
		}
		b.Write(r.JSON)
	}
	b.WriteString("]}")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	_, _ = io.WriteString(w, b.String())
}

func drainUpdateCh(s *Session, limit int) []map[string]any {
	out := []map[string]any{}
	for len(out) < limit {
		select {
		case u := <-s.updateCh:
			out = append(out, u)
		default:
			return out
		}
	}
	return out
}

func maxSeq(updates []map[string]any) int64 {
	max := int64(0)
	for _, u := range updates {
		if v, ok := anyToInt64(u["_gw_seq"]); ok && v > max {
			max = v
		}
	}
	return max
}

// ── WebSocket push updates ─────────────────────────────────────────

// handleWSUpdates is GET /v1/sessions/{alias}/updates.
func (a *App) handleWSUpdates(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = c.CloseNow() }()

	alias := r.PathValue("alias")
	s := a.Mgr.Get(alias)
	if s == nil {
		_ = c.Write(r.Context(), websocket.MessageText,
			mustJSON(map[string]any{"ok": false, "error": "unknown session"}))
		_ = c.Close(websocket.StatusCode(4404), "unknown session")
		return
	}
	caller := a.resolveCaller(r)
	if caller == nil || !caller.SessionAllowed(alias) || !caller.AllowsUpdates() {
		_ = c.Write(r.Context(), websocket.MessageText,
			mustJSON(map[string]any{"ok": false, "error": "unauthorized"}))
		_ = c.Close(websocket.StatusCode(4401), "unauthorized")
		return
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	consumerID := randSuffix(8)
	writeCh := make(chan []byte, 64)
	go func() {
		for msg := range writeCh {
			wctx, wcancel := context.WithTimeout(ctx, 10*time.Second)
			err := c.Write(wctx, websocket.MessageText, msg)
			wcancel()
			if err != nil {
				cancel()
				return
			}
		}
	}()

	group := r.URL.Query().Get("group")
	var groupCursor store.GroupCursor
	var groupFilterFn func(map[string]any) bool
	if group != "" {
		groupCursor = a.Store.GroupCursorOf(alias, group)
		groupFilterFn = groupFilter(a.Store, groupCursor)
	}
	s.AddConsumer(&Consumer{
		ID:          consumerID,
		Group:       group,
		Filter:      groupFilterFn,
		Send:        func(data string) error { return trySend(writeCh, []byte(data)) },
		ConnectedAt: time.Now(),
		LastSeen:    time.Now(),
	})
	defer func() {
		s.RemoveConsumer(consumerID)
		close(writeCh)
	}()

	// group replay: everything this group has not acked yet rides first
	if group != "" {
		for _, ru := range a.Store.QueuePullRaw(alias, groupCursor.AckedSeq, 500) {
			if groupFilterFn != nil {
				var u map[string]any
				if json.Unmarshal(ru.JSON, &u) != nil || !groupFilterFn(u) {
					continue
				}
			}
			if trySend(writeCh, ru.JSON) != nil {
				break // slow consumer — it will re-pull by cursor
			}
		}
	}

	_ = c.Write(ctx, websocket.MessageText, mustJSON(map[string]any{
		"ok": true, "consumer_id": consumerID, "session": alias,
		"state": string(s.CurrentState()), "group": group,
	}))

	for {
		_, data, err := c.Read(ctx)
		if err != nil {
			return
		}
		var msg map[string]any
		if err := json.Unmarshal(data, &msg); err == nil {
			switch t, _ := msg["type"].(string); t {
			case "ping":
				select {
				case writeCh <- mustJSON(map[string]any{"type": "pong"}):
				default:
				}
			case "ack":
				// group cursor advance: {"type":"ack","seq":N}
				if group != "" {
					if seq, ok := anyToInt64(msg["seq"]); ok {
						_ = a.Store.GroupAck(alias, group, seq)
					}
				}
			}
		}
	}
}

// trySend enqueues without blocking the supervisor goroutine; a full
// buffer means the consumer is slow — drop rather than stall Telegram.
func trySend(ch chan []byte, data []byte) error {
	select {
	case ch <- data:
		return nil
	default:
		return fmt.Errorf("consumer write buffer full")
	}
}

// ── session health ─────────────────────────────────────────────────

func (a *App) handleSessionHealth(w http.ResponseWriter, r *http.Request) {
	caller := a.resolveCaller(r)
	if caller == nil {
		writeJSON(w, 401, map[string]any{"ok": false, "error_code": 401})
		return
	}
	s := a.Mgr.Get(r.PathValue("alias"))
	if s == nil {
		writeJSON(w, 404, map[string]any{"ok": false, "error_code": 404})
		return
	}
	if !caller.SessionAllowed(s.Alias) {
		writeJSON(w, 403, map[string]any{"ok": false, "error_code": 403,
			"description": "session not in this client's scope"})
		return
	}
	out := map[string]any{"ok": true}
	for k, v := range s.Stats() {
		out[k] = v
	}
	out["rate"] = s.Guard.Snapshot()
	writeJSON(w, 200, out)
}

// ── media file proxy ───────────────────────────────────────────────

func (a *App) handleDownloadFile(w http.ResponseWriter, r *http.Request) {
	caller := a.resolveCaller(r)
	if caller == nil {
		writeJSON(w, 401, map[string]any{"ok": false, "error_code": 401})
		return
	}
	s := a.Mgr.Get(r.PathValue("alias"))
	if s == nil {
		writeJSON(w, 404, map[string]any{"ok": false, "error_code": 404})
		return
	}
	if !caller.SessionAllowed(s.Alias) {
		writeJSON(w, 403, map[string]any{"ok": false, "error_code": 403,
			"description": "session not in this client's scope"})
		return
	}
	client := s.LiveClient()
	if client == nil {
		writeJSON(w, 404, map[string]any{"ok": false, "error_code": 404})
		return
	}
	data, err := client.DownloadMedia(r.Context(), r.PathValue("file_id"))
	if err != nil {
		msg := err.Error()
		if len(msg) > 200 {
			msg = msg[:200]
		}
		writeJSON(w, 500, map[string]any{"ok": false, "error_code": 500, "description": msg})
		return
	}
	if data == nil {
		writeJSON(w, 404, map[string]any{"ok": false, "error_code": 404, "description": "media not found"})
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(200)
	_, _ = w.Write(data)
}

// ── admin endpoints ────────────────────────────────────────────────

func (a *App) adminRegister(w http.ResponseWriter, r *http.Request) {
	if !a.adminAuthed(r) {
		writeJSON(w, 401, map[string]any{"ok": false, "error_code": 401})
		return
	}
	var body struct {
		Alias    string `json:"alias"`
		Token    string `json:"token"`
		Kind     string `json:"kind"`
		Phone    string `json:"phone"`
		ConnOpts string `json:"conn_opts"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Alias == "" {
		writeJSON(w, 400, map[string]any{"ok": false, "error_code": 400, "description": "alias required"})
		return
	}
	kind := body.Kind
	if kind == "" {
		kind = "bot"
	}
	if kind != "bot" && kind != "user" {
		writeJSON(w, 400, map[string]any{"ok": false, "error_code": 400, "description": "kind must be bot or user"})
		return
	}
	if kind == "user" {
		if body.ConnOpts != "" && !json.Valid([]byte(body.ConnOpts)) {
			writeJSON(w, 400, map[string]any{"ok": false, "error_code": 400, "description": "conn_opts must be a JSON object"})
			return
		}
		s, err := a.Mgr.RegisterUser(r.Context(), body.Alias, body.Phone, body.ConnOpts)
		if err != nil {
			writeJSON(w, 500, map[string]any{"ok": false, "error_code": 500, "description": err.Error()})
			return
		}
		a.Store.Audit("register", body.Alias, "kind=user phone=***"+last4(body.Phone))
		writeJSON(w, 200, map[string]any{"ok": true, "alias": s.Alias, "kind": "user", "state": string(s.CurrentState())})
		return
	}
	if body.Token == "" {
		writeJSON(w, 400, map[string]any{"ok": false, "error_code": 400, "description": "token required for kind=bot"})
		return
	}
	s, err := a.Mgr.Register(r.Context(), body.Alias, body.Token)
	if err != nil {
		writeJSON(w, 500, map[string]any{"ok": false, "error_code": 500, "description": err.Error()})
		return
	}
	a.Store.Audit("register", body.Alias, "token=…"+last4(body.Token))
	writeJSON(w, 200, map[string]any{"ok": true, "alias": s.Alias, "kind": "bot", "state": string(s.CurrentState())})
}

// ── user login (stepwise) + session import ─────────────────────────

// adminLoginStart is step 1: Telegram sends the code to phone.
func (a *App) adminLoginStart(w http.ResponseWriter, r *http.Request) {
	if !a.adminAuthed(r) {
		writeJSON(w, 401, map[string]any{"ok": false, "error_code": 401})
		return
	}
	alias := r.PathValue("alias")
	if a.Mgr.Get(alias) == nil {
		writeJSON(w, 404, map[string]any{"ok": false, "error_code": 404})
		return
	}
	var body struct {
		Phone string `json:"phone"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.Phone) == "" {
		writeJSON(w, 400, map[string]any{"ok": false, "error_code": 400, "description": "phone required"})
		return
	}
	stage, err := a.Mgr.LoginStart(r.Context(), alias, strings.TrimSpace(body.Phone))
	if err != nil {
		writeJSON(w, 400, map[string]any{"ok": false, "error_code": 400, "description": err.Error()})
		return
	}
	a.Store.Audit("login_start", alias, "phone=***"+last4(body.Phone))
	writeJSON(w, 200, map[string]any{"ok": true, "stage": stage})
}

// adminLoginCode is step 2. 409 + password_required when 2FA is on —
// the password step follows. The code never reaches logs or audit.
func (a *App) adminLoginCode(w http.ResponseWriter, r *http.Request) {
	if !a.adminAuthed(r) {
		writeJSON(w, 401, map[string]any{"ok": false, "error_code": 401})
		return
	}
	alias := r.PathValue("alias")
	if a.Mgr.Get(alias) == nil {
		writeJSON(w, 404, map[string]any{"ok": false, "error_code": 404})
		return
	}
	var body struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.Code) == "" {
		writeJSON(w, 400, map[string]any{"ok": false, "error_code": 400, "description": "code required"})
		return
	}
	passwordRequired, stage, err := a.Mgr.LoginCode(r.Context(), alias, strings.TrimSpace(body.Code))
	if err != nil {
		writeJSON(w, 400, map[string]any{"ok": false, "error_code": 400, "description": err.Error()})
		return
	}
	if passwordRequired {
		a.Store.Audit("login_code", alias, "password_required=true")
		writeJSON(w, 409, map[string]any{
			"ok": false, "error_code": 409, "stage": stage,
			"password_required": true,
			"description":       "2FA is enabled — submit the password via login/password",
		})
		return
	}
	a.Store.Audit("login_code", alias, "authorized=true")
	writeJSON(w, 200, map[string]any{"ok": true, "stage": stage})
}

// adminLoginPassword is step 3 (only when 2FA asked for it).
func (a *App) adminLoginPassword(w http.ResponseWriter, r *http.Request) {
	if !a.adminAuthed(r) {
		writeJSON(w, 401, map[string]any{"ok": false, "error_code": 401})
		return
	}
	alias := r.PathValue("alias")
	if a.Mgr.Get(alias) == nil {
		writeJSON(w, 404, map[string]any{"ok": false, "error_code": 404})
		return
	}
	var body struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Password == "" {
		writeJSON(w, 400, map[string]any{"ok": false, "error_code": 400, "description": "password required"})
		return
	}
	stage, err := a.Mgr.LoginPassword(r.Context(), alias, body.Password)
	if err != nil {
		writeJSON(w, 400, map[string]any{"ok": false, "error_code": 400, "description": err.Error()})
		return
	}
	a.Store.Audit("login_password", alias, "authorized=true")
	writeJSON(w, 200, map[string]any{"ok": true, "stage": stage})
}

// adminImportSession installs an existing authorization without a new
// login: a Telethon StringSession (decoded with gotd) or a raw gotd
// session JSON blob (base64). The material is sealed at rest and never
// logged. force replaces an existing stored session — only after the
// old holder stopped (Telegram answers AUTH_KEY_DUPLICATED to both).
func (a *App) adminImportSession(w http.ResponseWriter, r *http.Request) {
	if !a.adminAuthed(r) {
		writeJSON(w, 401, map[string]any{"ok": false, "error_code": 401})
		return
	}
	alias := r.PathValue("alias")
	var body struct {
		Kind           string `json:"kind"`
		Phone          string `json:"phone"`
		ConnOpts       string `json:"conn_opts"`
		Telethon       string `json:"telethon_string"`
		GotdSessionB64 string `json:"gotd_session_b64"`
		Force          bool   `json:"force"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || alias == "" {
		writeJSON(w, 400, map[string]any{"ok": false, "error_code": 400, "description": "invalid body"})
		return
	}
	if (body.Telethon == "") == (body.GotdSessionB64 == "") {
		writeJSON(w, 400, map[string]any{"ok": false, "error_code": 400,
			"description": "exactly one source required: telethon_string or gotd_session_b64"})
		return
	}
	kind := body.Kind
	if kind == "" {
		kind = "user"
	}
	if kind != "user" && kind != "bot" {
		writeJSON(w, 400, map[string]any{"ok": false, "error_code": 400, "description": "kind must be bot or user"})
		return
	}
	if body.ConnOpts != "" && !json.Valid([]byte(body.ConnOpts)) {
		writeJSON(w, 400, map[string]any{"ok": false, "error_code": 400, "description": "conn_opts must be a JSON object"})
		return
	}

	var blob []byte
	source := "telethon"
	if body.Telethon != "" {
		data, err := sessionTelethonDecode(body.Telethon)
		if err != nil {
			writeJSON(w, 400, map[string]any{"ok": false, "error_code": 400, "description": err.Error()})
			return
		}
		blob = data
	} else {
		source = "gotd"
		raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(body.GotdSessionB64))
		if err != nil {
			writeJSON(w, 400, map[string]any{"ok": false, "error_code": 400, "description": "gotd_session_b64 must be base64"})
			return
		}
		if !json.Valid(raw) {
			writeJSON(w, 400, map[string]any{"ok": false, "error_code": 400, "description": "gotd session blob must be JSON"})
			return
		}
		blob = raw
	}

	if a.Store.HasGotdSession(alias) && !body.Force {
		writeJSON(w, 409, map[string]any{"ok": false, "error_code": 409,
			"description": "a session is already stored for this alias; pass force=true to replace it (the old holder must be stopped first — see AUTH_KEY_DUPLICATED)"})
		return
	}
	// tear down any live session before overwriting its authorization
	if a.Mgr.Get(alias) != nil {
		a.Mgr.Unregister(r.Context(), alias)
	}
	if err := a.Store.RegisterUser(alias, body.Phone, body.ConnOpts); err != nil {
		writeJSON(w, 500, map[string]any{"ok": false, "error_code": 500, "description": err.Error()})
		return
	}
	if err := a.Store.SaveGotdSession(alias, blob); err != nil {
		writeJSON(w, 500, map[string]any{"ok": false, "error_code": 500, "description": err.Error()})
		return
	}
	s, err := a.Mgr.RegisterUser(r.Context(), alias, body.Phone, body.ConnOpts)
	if err != nil {
		writeJSON(w, 500, map[string]any{"ok": false, "error_code": 500, "description": err.Error()})
		return
	}
	a.Store.Audit("import", alias, "source="+source+" kind="+kind+" force="+boolStr(body.Force))
	writeJSON(w, 200, map[string]any{"ok": true, "alias": alias, "kind": kind, "state": string(s.CurrentState())})
}

func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

func (a *App) adminStatus(w http.ResponseWriter, r *http.Request) {
	if !a.adminAuthed(r) {
		writeJSON(w, 401, map[string]any{"ok": false, "error_code": 401})
		return
	}
	sessions := a.Mgr.Sessions()
	aliases := make([]string, 0, len(sessions))
	for alias := range sessions {
		aliases = append(aliases, alias)
	}
	sort.Strings(aliases)
	out := make([]map[string]any, 0, len(aliases))
	for _, alias := range aliases {
		row := sessions[alias].Stats()
		if row["kind"] == "user" {
			stage, phone, lastErr := a.Mgr.LoginStage(alias)
			row["login_stage"] = stage
			if phone != "" {
				row["login_phone"] = "***" + last4(phone)
			}
			if lastErr != "" {
				row["login_error"] = lastErr
			}
		}
		out = append(out, row)
	}
	writeJSON(w, 200, map[string]any{"ok": true, "sessions": out})
}

func (a *App) adminLifecycle(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !a.adminAuthed(r) {
			writeJSON(w, 401, map[string]any{"ok": false, "error_code": 401})
			return
		}
		alias := r.PathValue("alias")
		var ok bool
		switch action {
		case "pause":
			ok = a.Mgr.Pause(alias)
		case "resume":
			ok = a.Mgr.Resume(alias)
		case "drain":
			ok = a.Mgr.Drain(alias)
		case "pause_sending":
			ok = a.Mgr.PauseSending(alias)
		case "resume_sending":
			ok = a.Mgr.ResumeSending(alias)
		}
		if ok {
			a.Store.Audit(action, alias, "")
		}
		writeJSON(w, 200, map[string]any{"ok": ok})
	}
}

func (a *App) adminPause(w http.ResponseWriter, r *http.Request)  { a.adminLifecycle("pause")(w, r) }
func (a *App) adminResume(w http.ResponseWriter, r *http.Request) { a.adminLifecycle("resume")(w, r) }
func (a *App) adminDrain(w http.ResponseWriter, r *http.Request)  { a.adminLifecycle("drain")(w, r) }
func (a *App) adminPauseSending(w http.ResponseWriter, r *http.Request) {
	a.adminLifecycle("pause_sending")(w, r)
}
func (a *App) adminResumeSending(w http.ResponseWriter, r *http.Request) {
	a.adminLifecycle("resume_sending")(w, r)
}

// adminRestart is escalation rung 1: reconnect ONE session (never the
// process). Terminal (quarantined) sessions are refused — a revoked
// key needs unregister + re-auth instead.
func (a *App) adminRestart(w http.ResponseWriter, r *http.Request) {
	if !a.adminAuthed(r) {
		writeJSON(w, 401, map[string]any{"ok": false, "error_code": 401})
		return
	}
	s := a.Mgr.Get(r.PathValue("alias"))
	if s == nil {
		writeJSON(w, 404, map[string]any{"ok": false, "error_code": 404})
		return
	}
	if s.IsTerminal() {
		writeJSON(w, 409, map[string]any{
			"ok": false, "error_code": 409,
			"description": "session quarantined (terminal error) — unregister and re-register instead",
		})
		return
	}
	ok := a.Mgr.Restart(r.PathValue("alias"))
	if ok {
		a.Store.Audit("restart", r.PathValue("alias"), "")
	}
	writeJSON(w, 200, map[string]any{"ok": ok})
}

func (a *App) adminSafeModeAck(w http.ResponseWriter, r *http.Request) {
	if !a.adminAuthed(r) {
		writeJSON(w, 401, map[string]any{"ok": false, "error_code": 401})
		return
	}
	a.Boot.Clear()
	a.SafeMode.Store(false)
	restored := a.Mgr.RestoreAll(r.Context())
	a.Store.Audit("safe_mode_ack", "global", fmt.Sprintf("restored=%d", restored))
	writeJSON(w, 200, map[string]any{"ok": true, "safe_mode": false, "restored": restored})
}

func (a *App) adminListDeadLetters(w http.ResponseWriter, r *http.Request) {
	if !a.adminAuthed(r) {
		writeJSON(w, 401, map[string]any{"ok": false, "error_code": 401})
		return
	}
	alias := r.PathValue("alias")
	if a.Mgr.Get(alias) == nil {
		writeJSON(w, 404, map[string]any{"ok": false, "error_code": 404})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "dead_letters": a.Store.ListDeadLetters(alias, 200)})
}

func (a *App) adminClearDeadLetters(w http.ResponseWriter, r *http.Request) {
	if !a.adminAuthed(r) {
		writeJSON(w, 401, map[string]any{"ok": false, "error_code": 401})
		return
	}
	alias := r.PathValue("alias")
	n := a.Store.ClearDeadLetters(alias)
	a.Store.Audit("deadletters_clear", alias, fmt.Sprintf("count=%d", n))
	writeJSON(w, 200, map[string]any{"ok": true, "cleared": n})
}

func (a *App) adminDelete(w http.ResponseWriter, r *http.Request) {
	if !a.adminAuthed(r) {
		writeJSON(w, 401, map[string]any{"ok": false, "error_code": 401})
		return
	}
	alias := r.PathValue("alias")
	if a.Mgr.Unregister(r.Context(), alias) {
		a.Store.Audit("delete", alias, "")
		writeJSON(w, 200, map[string]any{"ok": true})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": false})
}

func (a *App) adminSetPaid(w http.ResponseWriter, r *http.Request) {
	if !a.adminAuthed(r) {
		writeJSON(w, 401, map[string]any{"ok": false, "error_code": 401})
		return
	}
	s := a.Mgr.Get(r.PathValue("alias"))
	if s == nil {
		writeJSON(w, 404, map[string]any{"ok": false, "error_code": 404})
		return
	}
	var body struct {
		Enabled bool `json:"enabled"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	s.Guard.PaidEnabled = body.Enabled
	a.Store.Audit("set_paid", s.Alias, fmt.Sprintf("enabled=%v", body.Enabled))
	writeJSON(w, 200, map[string]any{"ok": true, "paid_broadcasts": s.Guard.PaidEnabled})
}

func (a *App) adminAudit(w http.ResponseWriter, r *http.Request) {
	if !a.adminAuthed(r) {
		writeJSON(w, 401, map[string]any{"ok": false, "error_code": 401})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "entries": a.Store.GetAudit(100)})
}

// ── client tokens (per-consumer allowlists) ────────────────────────

// adminRegisterClient issues a client token. The token appears exactly
// once, in this response; only its SHA-256 is stored.
func (a *App) adminRegisterClient(w http.ResponseWriter, r *http.Request) {
	if !a.adminAuthed(r) {
		writeJSON(w, 401, map[string]any{"ok": false, "error_code": 401})
		return
	}
	var body struct {
		Name      string   `json:"name"`
		Allowlist []string `json:"allowlist"`
		Sessions  []string `json:"sessions"`
		Lane      string   `json:"lane"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.Name) == "" {
		writeJSON(w, 400, map[string]any{"ok": false, "error_code": 400,
			"description": "name required"})
		return
	}
	if len(body.Sessions) == 0 {
		writeJSON(w, 400, map[string]any{"ok": false, "error_code": 400,
			"description": "sessions required: the explicit list of session aliases this client may use"})
		return
	}
	if _, err := ExpandAllowlist(body.Allowlist); err != nil {
		writeJSON(w, 400, map[string]any{"ok": false, "error_code": 400, "description": err.Error()})
		return
	}
	if body.Lane != "" && body.Lane != "interactive" && body.Lane != "normal" && body.Lane != "bulk" {
		writeJSON(w, 400, map[string]any{"ok": false, "error_code": 400,
			"description": "lane must be interactive, normal or bulk"})
		return
	}
	id, err := newClientID()
	if err != nil {
		writeJSON(w, 500, map[string]any{"ok": false, "error_code": 500, "description": err.Error()})
		return
	}
	token, err := newClientToken()
	if err != nil {
		writeJSON(w, 500, map[string]any{"ok": false, "error_code": 500, "description": err.Error()})
		return
	}
	if err := a.Store.RegisterClient(id, body.Name, hashToken(token), body.Allowlist, body.Sessions, body.Lane); err != nil {
		writeJSON(w, 500, map[string]any{"ok": false, "error_code": 500, "description": err.Error()})
		return
	}
	_ = a.Clients.Reload()
	a.Store.Audit("client_register", body.Name,
		fmt.Sprintf("id=%s allowlist=[%s] sessions=[%s]", id, strings.Join(body.Allowlist, ","), strings.Join(body.Sessions, ",")))
	writeJSON(w, 200, map[string]any{
		"ok": true, "id": id, "name": body.Name,
		"allowlist": body.Allowlist, "sessions": body.Sessions, "lane": body.Lane,
		"token":       token,
		"description": "store this token now — it is shown once and only its hash is kept",
	})
}

func (a *App) adminListClients(w http.ResponseWriter, r *http.Request) {
	if !a.adminAuthed(r) {
		writeJSON(w, 401, map[string]any{"ok": false, "error_code": 401})
		return
	}
	rows, err := a.Store.ListClients()
	if err != nil {
		writeJSON(w, 500, map[string]any{"ok": false, "error_code": 500, "description": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "clients": rows})
}

// adminUpdateClient rewrites allowlist/sessions/lane; omitted fields
// keep their stored value. The token itself never rotates here — issue
// a new client and revoke this one instead.
func (a *App) adminUpdateClient(w http.ResponseWriter, r *http.Request) {
	if !a.adminAuthed(r) {
		writeJSON(w, 401, map[string]any{"ok": false, "error_code": 401})
		return
	}
	id := r.PathValue("id")
	var body struct {
		Allowlist *[]string `json:"allowlist"`
		Sessions  *[]string `json:"sessions"`
		Lane      *string   `json:"lane"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, 400, map[string]any{"ok": false, "error_code": 400, "description": "invalid JSON body"})
		return
	}
	var allowlist, sessions []string
	if body.Allowlist != nil {
		if _, err := ExpandAllowlist(*body.Allowlist); err != nil {
			writeJSON(w, 400, map[string]any{"ok": false, "error_code": 400, "description": err.Error()})
			return
		}
		allowlist = *body.Allowlist
	}
	if body.Sessions != nil {
		if len(*body.Sessions) == 0 {
			writeJSON(w, 400, map[string]any{"ok": false, "error_code": 400,
				"description": "sessions cannot be empty — revoke the client instead"})
			return
		}
		sessions = *body.Sessions
	}
	if body.Lane != nil && *body.Lane != "" && *body.Lane != "interactive" && *body.Lane != "normal" && *body.Lane != "bulk" {
		writeJSON(w, 400, map[string]any{"ok": false, "error_code": 400,
			"description": "lane must be interactive, normal or bulk"})
		return
	}
	ok, err := a.Store.UpdateClient(id, allowlist, sessions, body.Lane)
	if err != nil {
		writeJSON(w, 500, map[string]any{"ok": false, "error_code": 500, "description": err.Error()})
		return
	}
	if ok {
		_ = a.Clients.Reload()
		a.Store.Audit("client_update", id, "")
	}
	writeJSON(w, 200, map[string]any{"ok": ok})
}

func (a *App) adminRevokeClient(w http.ResponseWriter, r *http.Request) {
	if !a.adminAuthed(r) {
		writeJSON(w, 401, map[string]any{"ok": false, "error_code": 401})
		return
	}
	id := r.PathValue("id")
	ok, err := a.Store.RevokeClient(id)
	if err != nil {
		writeJSON(w, 500, map[string]any{"ok": false, "error_code": 500, "description": err.Error()})
		return
	}
	if ok {
		_ = a.Clients.Reload()
		a.Store.Audit("client_revoke", id, "")
	}
	writeJSON(w, 200, map[string]any{"ok": ok})
}

// ── health & metrics ───────────────────────────────────────────────

// bearerOK compares secrets in constant time (timing side channels).
func bearerOK(header, secret string) bool {
	got := strings.TrimPrefix(header, "Bearer ")
	if len(got) != len(secret) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(secret)) == 1
}

func (a *App) handleHealthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"ok": a.Beat.Alive(), "version": version.Version, "loop_lag_s": round2(a.Beat.Lag())})
}

func (a *App) handleReadyz(w http.ResponseWriter, r *http.Request) {
	// write probe: catches full/read-only/locked storage
	if _, err := a.Store.DB.Exec("BEGIN IMMEDIATE"); err != nil {
		writeJSON(w, 503, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if _, err := a.Store.DB.Exec("ROLLBACK"); err != nil {
		writeJSON(w, 503, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if reason := a.Health.Degraded(); reason != "" {
		writeJSON(w, 503, map[string]any{"ok": false, "storage": a.Health.Snapshot()})
		return
	}
	if a.SafeMode.Load() {
		writeJSON(w, 503, map[string]any{
			"ok": false, "safe_mode": true,
			"description": "crash-loop safe mode — ack via POST /v1/admin/safe-mode/ack",
		})
		return
	}
	states := map[string]string{}
	live := 0
	for alias, s := range a.Mgr.Sessions() {
		st := string(s.CurrentState())
		states[alias] = st
		if st == "live" {
			live++
		}
	}
	writeJSON(w, 200, map[string]any{"ok": true, "sessions": states, "live": live})
}

func (a *App) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if !a.Cfg.MetricsEnabled {
		w.WriteHeader(404)
		return
	}
	var lines []string
	sessions := a.Mgr.Sessions()
	aliases := make([]string, 0, len(sessions))
	for alias := range sessions {
		aliases = append(aliases, alias)
	}
	sort.Strings(aliases)
	for _, alias := range aliases {
		s := sessions[alias]
		labels := fmt.Sprintf("alias=%q", alias)
		stateVal := 0
		if s.CurrentState() == StateLive {
			stateVal = 1
		}
		s.mu.Lock()
		connectedSince := s.ConnectedSince
		realFlood := s.RealFloodWait
		synth := s.Synthetic429
		sendPaused := s.SendPaused
		reconnects := s.reconnects
		startAttempts := s.startAttempts
		terminal := s.terminalError
		idemClaims := s.IdempotencyClaims
		persistFails := s.PersistFailures
		queueDepth := len(s.updateCh)
		consumers := len(s.consumers)
		lastUpdateAt := s.LastUpdateAt
		lastPingOKAt := s.LastPingOKAt
		s.mu.Unlock()

		age := 0
		if connectedSince > 0 {
			age = int(wallNow() - connectedSince)
		}
		awaitingLogin := 0
		if s.CurrentState() == StateAwaitingLogin {
			awaitingLogin = 1
		}
		lines = append(lines,
			fmt.Sprintf("tg_gateway_session_state{%s} %d", labels, stateVal),
			fmt.Sprintf("tg_gateway_session_awaiting_login{%s} %d", labels, awaitingLogin),
			fmt.Sprintf("tg_gateway_session_connection_age_seconds{%s} %d", labels, age),
			fmt.Sprintf("tg_gateway_update_queue_depth{%s} %d", labels, queueDepth),
			fmt.Sprintf("tg_gateway_real_flood_wait_total{%s} %d", labels, realFlood),
			fmt.Sprintf("tg_gateway_synthetic_429_total{%s} %d", labels, synth),
			fmt.Sprintf("tg_gateway_consumers{%s} %d", labels, consumers),
			fmt.Sprintf("tg_gateway_send_paused{%s} %d", labels, b2i(sendPaused)),
			fmt.Sprintf("tg_gateway_session_reconnects_total{%s} %d", labels, reconnects),
			fmt.Sprintf("tg_gateway_session_start_attempts_total{%s} %d", labels, startAttempts),
			fmt.Sprintf("tg_gateway_session_terminal{%s} %d", labels, b2i(terminal)),
			fmt.Sprintf("tg_gateway_idempotency_claims_total{%s} %d", labels, idemClaims),
			fmt.Sprintf("tg_gateway_persist_failures_total{%s} %d", labels, persistFails),
		)
		if slo := s.DeployToFirstMessageS(); slo > 0 {
			lines = append(lines, fmt.Sprintf("tg_gateway_deploy_to_first_message_seconds{%s} %.2f", labels, slo))
		}
		if lastUpdateAt > 0 {
			lines = append(lines, fmt.Sprintf("tg_gateway_seconds_since_last_update{%s} %.1f", labels, wallNow()-lastUpdateAt))
		}
		if lastPingOKAt > 0 {
			lines = append(lines, fmt.Sprintf("tg_gateway_seconds_since_ping_ok{%s} %.1f", labels, monoNow()-lastPingOKAt))
		}
		for lane, depth := range s.lanes.Depth() {
			lines = append(lines, fmt.Sprintf("tg_gateway_lane_queue_depth{alias=%q,lane=%q} %d", alias, lane, depth))
		}
		for lane, n := range s.lanes.Admissions() {
			lines = append(lines, fmt.Sprintf("tg_gateway_lane_admissions_total{alias=%q,lane=%q} %d", alias, lane, n))
		}
	}
	degraded := 0
	if a.Health.Degraded() != "" {
		degraded = 1
	}
	lines = append(lines,
		fmt.Sprintf("tg_gateway_persist_failures_total{plane=\"mt\"} %d", a.Health.PersistFailures),
		fmt.Sprintf("tg_gateway_corrupt_rows_total{plane=\"mt\"} %d", a.Health.CorruptRows),
		fmt.Sprintf("tg_gateway_quarantined_files_total{plane=\"mt\"} %d", a.Health.QuarantinedFiles),
		fmt.Sprintf("tg_gateway_storage_degraded{plane=\"mt\"} %d", degraded),
		fmt.Sprintf("tg_gateway_lock_reclaims_total{plane=\"mt\"} %d", lock.ReclaimsTotal()),
		fmt.Sprintf("tg_gateway_loop_lag_seconds{plane=\"mt\"} %v", round2(a.Beat.Lag())),
	)
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	w.WriteHeader(200)
	_, _ = w.Write([]byte(strings.Join(lines, "\n") + "\n"))
}

// ── helpers ────────────────────────────────────────────────────────

func writeJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

// maxMethodBody bounds method-call bodies: the allowlist is text
// (messages, markups, base64 media handles) — 10MB is generous and
// keeps a hostile client from ballooning memory.
const maxMethodBody = 10 << 20

func readAll(r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	defer r.Body.Close()
	return io.ReadAll(http.MaxBytesReader(nil, r.Body, maxMethodBody))
}

func isTooLarge(err error) bool {
	var maxErr *http.MaxBytesError
	return errors.As(err, &maxErr)
}

// randSuffix returns n random lowercase-hex chars (consumer ids).
func randSuffix(n int) string {
	b := make([]byte, n)
	for i := range b {
		v, _ := rand.Int(rand.Reader, big.NewInt(16))
		b[i] = "0123456789abcdef"[v.Int64()]
	}
	return hex.EncodeToString(b)[:n]
}

func last4(s string) string {
	if len(s) <= 4 {
		return s
	}
	return s[len(s)-4:]
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func round2(f float64) float64 { return float64(int64(f*100+0.5)) / 100 }
