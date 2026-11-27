// Package server implements the subset of the Pulumi Cloud REST API that the pulumi CLI's
// "httpstate" backend needs for state storage, locking and managed secrets.
package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pulumi/pulumi/sdk/v3/go/common/apitype"

	"stewrd/internal/access"
	"stewrd/internal/keys"
	"stewrd/internal/store"
	"stewrd/internal/tokens"
)

type Config struct {
	// Org is the installation's org: the first part of every stack name (ADR 0001).
	Org string
	// MaxBodyBytes caps (decompressed) request bodies.
	MaxBodyBytes int64
	// LeaseDuration is the initial update lease; the CLI renews it while running.
	LeaseDuration time.Duration
	// KeyCacheTTL is how long an unwrapped data key is used before it's unwrapped again.
	// Default 1h.
	KeyCacheTTL time.Duration
	// KeyCacheMaxStale is how much longer an expired cache entry may be used while the key
	// provider is unreachable. After that, secrets of that stack fail (503) until the provider
	// is back, so revoking stewrd's access to the key takes effect. Default 24h.
	KeyCacheMaxStale time.Duration
	// AuditStream, if set, also receives every audit entry as a JSON line.
	AuditStream io.Writer
	// DisableCapabilities stops advertising delta checkpoints and batch encryption, so the CLI
	// uses its simplest protocol (for benchmarks and troubleshooting).
	DisableCapabilities bool
	// DeltaCutoffBytes: the CLI sends deltas only for checkpoints at least this large. Default 64 KiB.
	DeltaCutoffBytes int
	// Limits are the rate limits (see Limits for defaults).
	Limits Limits
	// TrustedProxies are the reverse proxies whose X-Forwarded-For and X-Forwarded-Proto headers
	// are believed. From anyone else those headers are dropped.
	TrustedProxies []netip.Prefix
}

type Server struct {
	cfg   Config
	store *store.Store
	keys  *keys.Keyring
	log   *slog.Logger

	dekMu    sync.Mutex
	dekCache map[string]cachedCipher

	draining atomic.Bool
	audit    *auditStream
	ops      *ops
}

func New(cfg Config, st *store.Store, kr *keys.Keyring, log *slog.Logger) *Server {
	if cfg.MaxBodyBytes == 0 {
		cfg.MaxBodyBytes = 512 << 20
	}
	if cfg.LeaseDuration == 0 {
		cfg.LeaseDuration = 5 * time.Minute
	}
	if cfg.KeyCacheTTL == 0 {
		cfg.KeyCacheTTL = time.Hour
	}
	if cfg.KeyCacheMaxStale == 0 {
		cfg.KeyCacheMaxStale = 24 * time.Hour
	}
	if cfg.DeltaCutoffBytes == 0 {
		cfg.DeltaCutoffBytes = 64 << 10
	}
	o := newOps(&cfg)
	log = slog.New(withRequestID{log.Handler()})
	return &Server{cfg: cfg, store: st, keys: kr, log: log, dekCache: map[string]cachedCipher{},
		audit: &auditStream{w: cfg.AuditStream}, ops: o}
}

const stackPath = "/api/stacks/{org}/{project}/{stack}"
const updatePath = stackPath + "/{kind}/{updateID}"

// Handler serves the REST API under /api/ and, if console is non-nil, the web console elsewhere.
// They use separate muxes because the console's /{org}/{project}/{stack} paths would otherwise
// conflict with API patterns.
func (s *Server) Handler(console http.Handler) http.Handler {
	api := s.apiHandler()
	probes := s.probes()
	return s.observe(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
			probes.ServeHTTP(w, r)
			return
		}
		if console == nil || strings.HasPrefix(r.URL.Path, "/api/") {
			api.ServeHTTP(w, r)
			return
		}
		console.ServeHTTP(w, r)
	}))
}

// Drain makes /readyz fail, so the load balancer stops sending new requests before shutdown.
func (s *Server) Drain() { s.draining.Store(true) }

// probes serves Kubernetes-style health checks. /healthz: the process is up. /readyz: it can
// reach Postgres and isn't draining.
func (s *Server) probes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if s.draining.Load() {
			http.Error(w, "draining", http.StatusServiceUnavailable)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := s.store.Ping(ctx); err != nil {
			s.log.Warn("readiness: database unreachable", "err", err)
			http.Error(w, "database unreachable", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	return mux
}

func (s *Server) apiHandler() http.Handler {
	mux := http.NewServeMux()

	// Identity / discovery.
	mux.HandleFunc("GET /api/capabilities", s.capabilities)
	mux.HandleFunc("GET /api/cli/version", s.cliVersion)
	mux.HandleFunc("GET /api/user", s.user(s.getUser))
	mux.HandleFunc("GET /api/user/organizations/default", s.user(s.getDefaultOrg))
	mux.HandleFunc("GET /api/user/stacks", s.user(s.listStacks))

	// Projects & stacks.
	mux.HandleFunc("HEAD /api/stacks/{org}/{project}", s.user(s.projectExists))
	mux.HandleFunc("POST /api/stacks/{org}/{project}", s.audited("stack.create", s.user(s.createStack)))
	// Every stack route names the action it performs; see access.Needs for the level each needs.
	mux.HandleFunc("GET "+stackPath, s.stack(access.ViewStack, s.getStack))
	mux.HandleFunc("DELETE "+stackPath, s.audited("stack.delete", s.stack(access.Delete, s.deleteStack)))
	mux.HandleFunc("POST "+stackPath+"/rename", s.audited("stack.rename", s.stack(access.Rename, s.renameStack)))
	mux.HandleFunc("PATCH "+stackPath+"/tags", s.audited("stack.tags", s.stack(access.EditTags, s.updateTags)))
	mux.HandleFunc("GET "+stackPath+"/export", s.stack(access.ReadState, s.exportStack))
	mux.HandleFunc("GET "+stackPath+"/export/{version}", s.stack(access.ReadState, s.exportStack))
	mux.HandleFunc("POST "+stackPath+"/import", s.audited("stack.import", s.stack(access.ChangeStack, s.importStack)))
	mux.HandleFunc("GET "+stackPath+"/outputs", s.stack(access.ReadState, s.stackOutputs))
	mux.HandleFunc("GET "+stackPath+"/updates", s.stack(access.ViewStack, s.history))
	mux.HandleFunc("GET "+stackPath+"/updates/latest", s.stack(access.ViewStack, s.latestUpdate))
	mux.HandleFunc("GET "+stackPath+"/updates/{version}", s.stack(access.ViewStack, s.updateByVersion))

	// Managed secrets. Read access is enough to decrypt (ADR 0005).
	mux.HandleFunc("POST "+stackPath+"/encrypt", s.stack(access.Encrypt, s.encrypt))
	mux.HandleFunc("POST "+stackPath+"/decrypt", s.audited("secrets.decrypt", s.stack(access.Decrypt, s.decrypt)))
	mux.HandleFunc("POST "+stackPath+"/batch-encrypt", s.stack(access.Encrypt, s.batchEncrypt))
	mux.HandleFunc("POST "+stackPath+"/batch-decrypt", s.audited("secrets.batch-decrypt", s.stack(access.Decrypt, s.batchDecrypt)))
	mux.HandleFunc("POST "+stackPath+"/decrypt/log-decryption", s.stack(access.Decrypt, noContent))
	mux.HandleFunc("POST "+stackPath+"/decrypt/log-batch-decryption", s.stack(access.Decrypt, noContent))

	// Operations. Previews need read; everything that changes the stack needs write. Starting an
	// operation re-checks by its kind, since the CLI starts every kind through the same URL.
	mux.HandleFunc("POST "+stackPath+"/preview", s.stack(access.Preview, s.createUpdate("preview")))
	for _, kind := range []string{"update", "refresh", "destroy"} {
		mux.HandleFunc("POST "+stackPath+"/"+kind, s.stack(access.ChangeStack, s.createUpdate(kind)))
	}
	mux.HandleFunc("GET "+updatePath, s.stack(access.ViewStack, s.getUpdateStatus))
	mux.HandleFunc("POST "+updatePath, s.audited("operation.start", s.stack(access.Preview, s.startUpdate)))
	mux.HandleFunc("POST "+updatePath+"/cancel", s.audited("operation.cancel", s.stack(access.ChangeStack, s.cancelUpdate)))
	mux.HandleFunc("PATCH "+updatePath+"/checkpoint", s.lease(s.patchCheckpoint))
	mux.HandleFunc("PATCH "+updatePath+"/checkpointverbatim", s.lease(s.patchCheckpointVerbatim))
	mux.HandleFunc("PATCH "+updatePath+"/checkpointdelta", s.lease(s.patchCheckpointDelta))
	mux.HandleFunc("POST "+updatePath+"/events", s.lease(s.postEvent))
	mux.HandleFunc("POST "+updatePath+"/events/batch", s.lease(s.postEventBatch))
	mux.HandleFunc("POST "+updatePath+"/renew_lease", s.lease(s.renewLease))
	mux.HandleFunc("POST "+updatePath+"/complete", s.audited("operation.complete", s.lease(s.completeUpdate)))

	s.tokenRoutes(mux)
	s.keyRoutes(mux)

	mux.HandleFunc("/", s.unknown)

	return s.decompress(mux)
}

// ---- middleware ----

type statusRecorder struct {
	http.ResponseWriter
	status int
}

// Unwrap lets http.ResponseController reach the underlying writer (needed to flush live streams).
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (s *Server) decompress(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.EqualFold(r.Header.Get("Content-Encoding"), "gzip") {
			gz, err := gzip.NewReader(r.Body)
			if err != nil {
				writeError(w, http.StatusBadRequest, "invalid gzip body")
				return
			}
			r.Body = io.NopCloser(gz)
			r.Header.Del("Content-Encoding")
		}
		r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxBodyBytes)
		next.ServeHTTP(w, r)
	})
}

// ---- auth ----

// principal is who a request acts as: a user (personal token), a team (team token) or the org
// (org token).
type principal struct {
	token   *store.Token
	user    *store.User // personal tokens only
	subject access.Subject
}

// login is the identity reported to the CLI.
func (p principal) login() string {
	switch p.token.Kind {
	case tokens.Team:
		return "team:" + p.token.Owner
	case tokens.Org:
		return "org:" + p.token.Owner
	}
	return p.user.Login
}

// personal reports whether the request uses a user's own (personal) token.
func (p principal) personal() bool { return p.token.Kind == tokens.Personal }

type ctxKey int

const (
	principalKey ctxKey = iota
	stackKey
	updateKey
	levelKey
)

// authenticate resolves an access token: an unexpired token whose user is enabled (personal),
// whose team still exists (team), or that belongs to this installation's org (org).
func (s *Server) authenticate(r *http.Request) (principal, bool) {
	scheme, value, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || scheme != "token" || value == "" {
		return principal{}, false
	}
	t, err := s.store.LookupAccessToken(r.Context(), value, clientIP(r))
	if err != nil {
		return principal{}, false
	}
	p := principal{token: t}
	switch t.Kind {
	case tokens.Personal:
		u, err := s.store.GetUser(r.Context(), t.Owner)
		if err != nil || u.Disabled {
			return principal{}, false
		}
		p.user, p.subject = u, u.Subject()
	case tokens.Team:
		if ok, err := s.store.TeamExists(r.Context(), t.Owner); err != nil || !ok {
			return principal{}, false
		}
		p.subject = access.Subject{Login: "team:" + t.Owner, Role: access.RoleMember, Teams: []string{t.Owner}}
	case tokens.Org:
		if t.Owner != s.cfg.Org {
			return principal{}, false
		}
		p.subject = access.Subject{Login: "org:" + t.Owner}
	default:
		return principal{}, false
	}
	return p, true
}

// clientIP is the request's remote address (without port).
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// user requires a valid access token for an enabled user, and that any org in the path is the
// installation's org.
func (s *Server) user(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, ok := s.authenticate(r)
		if !ok {
			writeError(w, http.StatusUnauthorized, "Unauthorized: No credentials provided or are invalid.")
			return
		}
		auditActor(r, p)
		if org := r.PathValue("org"); org != "" && org != s.cfg.Org {
			writeError(w, http.StatusNotFound, fmt.Sprintf("Organization '%s' not found", org))
			return
		}
		h(w, r.WithContext(context.WithValue(r.Context(), principalKey, p)))
	}
}

// stack requires a valid access token, loads the stack named in the path, and checks that the
// user's access level on it allows action. Without any access the stack is reported as not
// found, so its existence isn't revealed; with too little access the request is forbidden.
func (s *Server) stack(action access.Action, h http.HandlerFunc) http.HandlerFunc {
	return s.user(func(w http.ResponseWriter, r *http.Request) {
		notFound := func() {
			writeError(w, http.StatusNotFound, fmt.Sprintf("Stack '%s/%s/%s' not found",
				r.PathValue("org"), r.PathValue("project"), r.PathValue("stack")))
		}
		st, err := s.store.GetStack(r.Context(), r.PathValue("org"), r.PathValue("project"), r.PathValue("stack"))
		if errors.Is(err, store.ErrNotFound) {
			notFound()
			return
		}
		if err != nil {
			s.internalError(w, r, err)
			return
		}
		level, err := s.levelOn(r, st)
		if err != nil {
			s.internalError(w, r, err)
			return
		}
		if level == access.None {
			auditDenied(r)
			notFound()
			return
		}
		if !access.Allows(level, action) {
			forbidden(w, action)
			return
		}
		ctx := context.WithValue(r.Context(), stackKey, st)
		h(w, r.WithContext(context.WithValue(ctx, levelKey, level)))
	})
}

// levelOn is the request's access level on st.
func (s *Server) levelOn(r *http.Request, st *store.Stack) (access.Level, error) {
	def, err := s.store.DefaultAccessLevel(r.Context())
	if err != nil {
		return access.None, err
	}
	grants, err := s.store.StackGrants(r.Context(), st.ID)
	if err != nil {
		return access.None, err
	}
	return principalFrom(r).levelOn(def, grants, st.Project, st.Name), nil
}

// levelOn combines who the principal is with its token's limits: org tokens have their own
// level; other tokens get their subject's level, capped by the token's level; and a token scoped
// to particular projects or stacks has no access outside them.
func (p principal) levelOn(def access.Level, grants []access.Grant, project, stack string) access.Level {
	if !inScope(p.token.Stacks, project, stack) {
		return access.None
	}
	if p.token.Kind == tokens.Org {
		return p.token.Level
	}
	return min(access.Effective(p.subject, def, grants), p.token.Level)
}

// inScope reports whether project/stack is covered by a token scope ("project" or
// "project/stack" entries); an empty scope covers everything.
func inScope(scope []string, project, stack string) bool {
	if len(scope) == 0 {
		return true
	}
	for _, s := range scope {
		if s == project || s == project+"/"+stack {
			return true
		}
	}
	return false
}

func forbidden(w http.ResponseWriter, a access.Action) {
	writeError(w, http.StatusForbidden, fmt.Sprintf("Forbidden: you need %s access to this stack to %s",
		access.Needs(a), a))
}

// lease requires "Authorization: update-token <lease>" matching the running update in the path.
func (s *Server) lease(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scheme, tok, ok := strings.Cut(r.Header.Get("Authorization"), " ")
		if !ok || scheme != "update-token" || tok == "" {
			writeError(w, http.StatusUnauthorized, "Unauthorized: update token required")
			return
		}
		st, err := s.store.GetStack(r.Context(), r.PathValue("org"), r.PathValue("project"), r.PathValue("stack"))
		if err != nil {
			s.notFoundOr(w, r, err)
			return
		}
		u, err := s.store.GetUpdate(r.Context(), st.ID, r.PathValue("updateID"))
		if err != nil {
			s.notFoundOr(w, r, err)
			return
		}
		if u.LeaseHash == "" || u.LeaseHash != store.HashToken(tok) {
			writeError(w, http.StatusUnauthorized, "Unauthorized: invalid update token")
			return
		}
		if u.Status != "running" {
			writeError(w, http.StatusConflict, fmt.Sprintf("Conflict: update is %s", u.Status))
			return
		}
		if u.LeaseExpires < time.Now().Unix() {
			writeError(w, http.StatusUnauthorized, "Unauthorized: update lease expired")
			return
		}
		if rec := auditFrom(r.Context()); rec != nil {
			// Lease calls carry no user; attribute them to whoever started the operation.
			if kind, who, err := s.store.OperationStarter(r.Context(), u.ID); err == nil && who != "" {
				rec.entry.ActorKind, rec.entry.Actor = kind, who
			}
			auditDetail(r, "operation", u.ID)
			auditDetail(r, "kind", u.Kind)
		}
		ctx := context.WithValue(r.Context(), stackKey, st)
		ctx = context.WithValue(ctx, updateKey, u)
		h(w, r.WithContext(ctx))
	}
}

func principalFrom(r *http.Request) principal { return r.Context().Value(principalKey).(principal) }
func stackFrom(r *http.Request) *store.Stack  { return r.Context().Value(stackKey).(*store.Stack) }
func levelFrom(r *http.Request) access.Level  { return r.Context().Value(levelKey).(access.Level) }
func updateFrom(r *http.Request) *store.Update {
	return r.Context().Value(updateKey).(*store.Update)
}

// ---- helpers ----

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if v != nil {
		_ = json.NewEncoder(w).Encode(v)
	}
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, apitype.ErrorResponse{Code: status, Message: msg})
}

func (s *Server) internalError(w http.ResponseWriter, r *http.Request, err error) {
	s.log.ErrorContext(r.Context(), "internal error", "err", err)
	writeError(w, http.StatusInternalServerError, "Internal Server Error")
}

func (s *Server) notFoundOr(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "Not Found")
	case errors.Is(err, store.ErrConflict):
		writeError(w, http.StatusConflict, "Conflict: "+strings.TrimPrefix(err.Error(), "conflict: "))
	default:
		s.internalError(w, r, err)
	}
}

func readJSON(r *http.Request, v any) error {
	b, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return nil
	}
	return json.Unmarshal(b, v)
}

func noContent(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }

func (s *Server) unknown(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 2048))
	s.log.Warn("unhandled route", "method", r.Method, "path", r.URL.Path, "query", r.URL.RawQuery,
		"body", string(body))
	writeError(w, http.StatusNotFound, "Not Found")
}
