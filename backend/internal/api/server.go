// Package api implements the HTTP API and middleware (§10): routes, bearer
// auth, CORS, audit, and write-time validation.
package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"arclamp/internal/auth"
	"arclamp/internal/scene"
	"arclamp/internal/sink"
	"arclamp/internal/state"
)

type ctxKey int

const identityKey ctxKey = 0

// Server wires the API to the scene manager and auth.
type Server struct {
	mgr          *scene.Manager
	cfg          *state.Config
	verifier     auth.Verifier
	store        *auth.TokenStore
	ws           *sink.WebSocketSink
	logger       *slog.Logger
	audit        io.Writer
	sandboxBin   string
	prelude      func() string
	allowOrigins []string // empty = dev permissive (CORS * + open WS origin); M10.2

	radioHealth func() []RadioHealth
	dryRun      bool

	// sched is the X-Arclamp-Schedule queue (schedule.go).
	sched *scheduler

	// auditMu serializes audit lines: they come from handlers, the frame
	// hook and scheduled evals finishing, and the writer needn't be safe for
	// concurrent use.
	auditMu sync.Mutex

	// The event streams' watchers (events.go).
	sceneEvents, healthEvents *watch
}

// RadioHealth is one base station's projection of broadcast.Stats, for the
// health endpoint (§10).
type RadioHealth struct {
	Name      string  `json:"name"`
	Connected bool    `json:"connected"`
	Port      string  `json:"port,omitempty"`
	Channel   uint8   `json:"channel"`
	Rate      uint8   `json:"rate"`
	PPS       float64 `json:"pps"`
	Drain     float64 `json:"drain"`
	QDepth    uint16  `json:"qdepth"`
	TxTotal   uint32  `json:"tx_total"`
	Dropped   uint32  `json:"dropped"`
	TxErr     uint32  `json:"tx_err"`
	TxFail    uint32  `json:"tx_fail"`
	LatAvgUS  uint32  `json:"lat_avg_us"`
	LatMaxUS  uint32  `json:"lat_max_us"`
	// instrumentation, us (zero on pre-instrumentation firmware)
	ArrMinUS    uint32   `json:"arr_min_us"`
	ArrMaxUS    uint32   `json:"arr_max_us"`
	ArrAvgUS    uint32   `json:"arr_avg_us"`
	TxDoneMinUS uint32   `json:"txdone_min_us"`
	TxDoneAvgUS uint32   `json:"txdone_avg_us"`
	TxDoneMaxUS uint32   `json:"txdone_max_us"`
	WaitMaxUS   uint32   `json:"wait_max_us"`
	TxPauses    []uint32 `json:"tx_pauses,omitempty"`
}

// Option configures a Server.
type Option func(*Server)

// WithRadioHealth sets the provider for the health endpoint's radios array.
func WithRadioHealth(fn func() []RadioHealth) Option {
	return func(s *Server) { s.radioHealth = fn }
}

// WithDryRun marks the run as simulation-only (no broadcast built): the
// health payload reports dry_run:true with an empty radios array.
func WithDryRun() Option {
	return func(s *Server) { s.dryRun = true }
}

func New(mgr *scene.Manager, cfg *state.Config, verifier auth.Verifier, store *auth.TokenStore, ws *sink.WebSocketSink, logger *slog.Logger, sandboxBin string, prelude func() string, audit io.Writer, allowOrigins []string, opts ...Option) *Server {
	s := &Server{
		mgr: mgr, cfg: cfg, verifier: verifier, store: store, ws: ws, logger: logger,
		audit: audit, sandboxBin: sandboxBin, prelude: prelude,
		allowOrigins: allowOrigins,
		sched:        newScheduler(mgr, logger),
	}
	for _, o := range opts {
		o(s)
	}
	// The websocket origin policy is the same allowlist/permisive closure that
	// gates CORS, installed once: allowOrigins never changes at runtime, and a
	// per-request write to the shared upgrader would race concurrent
	// handshakes.
	ws.SetCheckOrigin(func(r *http.Request) bool { return s.allowedOrigin(r) != "" })
	ws.SetShaderBits(mgr.ShaderBits)
	s.sceneEvents = sceneWatch(mgr)
	s.healthEvents = healthWatch(func() any { return s.health() })
	return s
}

func identityFrom(ctx context.Context) (auth.Identity, bool) {
	id, ok := ctx.Value(identityKey).(auth.Identity)
	return id, ok
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]string{"error": msg, "code": code})
}

// Handler builds the full route mux with auth, CORS, and streaming.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/scene", s.authenticate(s.getScene))
	mux.HandleFunc("DELETE /v1/scene", s.authenticate(s.deleteScene))
	mux.HandleFunc("POST /v1/scene/shader", s.authenticate(s.createShader))
	mux.HandleFunc("GET /v1/shader/{id}", s.authenticate(s.getShader))
	mux.HandleFunc("PUT /v1/shader/{id}", s.authenticate(s.putShader))
	mux.HandleFunc("DELETE /v1/shader/{id}", s.authenticate(s.deleteShader))
	mux.HandleFunc("POST /v1/shader/{id}/position", s.authenticate(s.moveShader))
	mux.HandleFunc("POST /v1/shader/{id}/muted", s.authenticate(s.setMuted))
	mux.HandleFunc("POST /v1/shader/{id}/mask", s.authenticate(s.setMask))
	mux.HandleFunc("POST /v1/shader/{id}/eval", s.authenticate(s.evalShader))
	mux.HandleFunc("GET /v1/shader/{id}/logs", s.authenticateStream(s.getShaderLogs))
	mux.HandleFunc("GET /v1/lights", s.authenticate(s.getLights))
	mux.HandleFunc("GET /v1/tokens", s.authenticate(s.requireMint(s.listTokens)))
	mux.HandleFunc("POST /v1/tokens", s.authenticate(s.requireMint(s.mintToken)))
	mux.HandleFunc("DELETE /v1/tokens/{id}", s.authenticate(s.requireMint(s.revokeToken)))
	mux.HandleFunc("GET /v1/scene/ws", s.authenticateStream(s.wsHandler))
	mux.HandleFunc("GET /v1/scene/events", s.authenticateStream(s.getSceneEvents))
	mux.HandleFunc("GET /v1/scene/health", s.authenticate(s.getHealth))
	mux.HandleFunc("GET /v1/scene/health/events", s.authenticateStream(s.getHealthEvents))
	mux.HandleFunc("GET /v1/time", s.authenticate(s.getTime))
	return s.cors(mux)
}

// allowedOrigin returns the Access-Control-Allow-Origin value for a request:
// "*" in dev (empty allowlist), a matched origin echo under lockdown, or ""
// when the request origin is not allowed (browser blocks the call).
func (s *Server) allowedOrigin(r *http.Request) string {
	if len(s.allowOrigins) == 0 {
		return "*"
	}
	o := r.Header.Get("Origin")
	for _, a := range s.allowOrigins {
		if o == a {
			return o
		}
	}
	return ""
}

func (s *Server) cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, "+ScheduleHeader+", "+ScheduleIDHeader+", "+ScheduleEmplaceHeader)
		w.Header().Set("Access-Control-Expose-Headers", ScheduleEmplacedHeader)
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		if ao := s.allowedOrigin(r); ao != "" {
			w.Header().Set("Access-Control-Allow-Origin", ao)
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) authenticate(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := bearerToken(r)
		if token == "" {
			writeErr(w, http.StatusUnauthorized, "unauthorized", "missing bearer token")
			return
		}
		id, err := s.verifier.Verify(r.Context(), token)
		if err != nil {
			if err == auth.ErrUnknown {
				writeErr(w, http.StatusUnauthorized, "unauthorized", "token not recognized")
				return
			}
			s.logger.Error("auth provider outage", "err", err)
			writeErr(w, http.StatusServiceUnavailable, "service", "auth provider unavailable")
			return
		}
		ctx := context.WithValue(r.Context(), identityKey, id)
		next(w, r.WithContext(ctx))
	}
}

// authenticateStream is authenticate for the websocket and the event
// streams, which also take the token as ?access_token= (a browser's
// WebSocket and EventSource can't set headers).
func (s *Server) authenticateStream(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := ""
		q := r.URL.Query()
		if at := q.Get("access_token"); at != "" {
			token = at
			q.Del("access_token")
			r.URL.RawQuery = q.Encode()
		}
		if token == "" {
			token = bearerToken(r)
		}
		if token == "" {
			writeErr(w, http.StatusUnauthorized, "unauthorized", "missing bearer token")
			return
		}
		id, err := s.verifier.Verify(r.Context(), token)
		if err != nil {
			if err == auth.ErrUnknown {
				writeErr(w, http.StatusUnauthorized, "unauthorized", "token not recognized")
				return
			}
			writeErr(w, http.StatusServiceUnavailable, "service", "auth provider unavailable")
			return
		}
		ctx := context.WithValue(r.Context(), identityKey, id)
		next(w, r.WithContext(ctx))
	}
}

func bearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if strings.HasPrefix(h, "Bearer ") {
		return strings.TrimPrefix(h, "Bearer ")
	}
	return ""
}

// wsHandler upgrades the websocket connection. The origin policy is installed
// once at New (same closure that gates CORS, M10.2) — a per-request write to
// the shared upgrader would race concurrent handshakes.
// ?include= picks what each message carries (sink.Include); without it, the
// frames alone, as ever.
func (s *Server) wsHandler(w http.ResponseWriter, r *http.Request) {
	fullJSON := r.URL.Query().Get("full") == "json"
	inc, err := sink.ParseInclude(r.URL.Query()["include"])
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad_include", err.Error())
		return
	}
	if id, ok := identityFrom(r.Context()); ok {
		s.logger.Info("ws connecting", "user", id.Name())
	}
	s.ws.HandleUpgradeWith(w, r, fullJSON, inc)
}

// auditLine emits one JSON line per mutating request (§11).
func (s *Server) auditLine(id auth.Identity, action string, extra map[string]any) record {
	user := id.Name()
	if id.TokenID() != "" {
		user = fmt.Sprintf("%s (token %s)", id.Name(), id.TokenID())
	}
	rec := record{Ts: time.Now().UTC().Format(time.RFC3339), User: user, Action: action}
	for k, v := range extra {
		switch k {
		case "code":
			rec.Code = fmt.Sprint(v)
		case "token_id":
			rec.TokenID = fmt.Sprint(v)
		case "target":
			rec.TargetName = fmt.Sprint(v)
		case "shader_id":
			switch t := v.(type) {
			case int64:
				rec.ShaderID = t
			case int:
				rec.ShaderID = int64(t)
			case string:
				rec.ShaderID, _ = strconv.ParseInt(t, 10, 64)
			}
		case "from":
			rec.From = fmt.Sprint(v)
		case "to":
			rec.To = fmt.Sprint(v)
		}
	}
	if s.audit != nil {
		b, _ := json.Marshal(rec)
		s.auditMu.Lock()
		s.audit.Write(append(b, '\n'))
		s.auditMu.Unlock()
	}
	return rec
}

type record struct {
	Ts         string `json:"ts"`
	User       string `json:"user"`
	Action     string `json:"action"`
	ShaderID   int64  `json:"shader_id,omitempty"`
	From       string `json:"from,omitempty"`
	To         string `json:"to,omitempty"`
	TokenID    string `json:"token_id,omitempty"`
	TargetName string `json:"target,omitempty"`
	Code       string `json:"code,omitempty"` // shader.eval: the statement that ran
}
