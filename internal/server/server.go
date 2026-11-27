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
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pulumi/pulumi/sdk/v3/go/common/apitype"

	"stewrd/internal/keys"
	"stewrd/internal/store"
)

type Config struct {
	// Orgs every authenticated user belongs to, in addition to their personal org (their login).
	Orgs []string
	// DefaultOrg is returned from /api/user/organizations/default. Empty means the user's login.
	DefaultOrg string
	// MaxBodyBytes caps (decompressed) request bodies.
	MaxBodyBytes int64
	// LeaseDuration is the initial update lease; the CLI renews it while running.
	LeaseDuration time.Duration
	// KeyCacheTTL is how long an unwrapped data key is used before it's unwrapped again.
	// Default 1h.
	KeyCacheTTL time.Duration
}

type Server struct {
	cfg   Config
	store *store.Store
	keys  *keys.Keyring
	log   *slog.Logger

	dekMu    sync.Mutex
	dekCache map[string]cachedCipher

	draining atomic.Bool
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
	return &Server{cfg: cfg, store: st, keys: kr, log: log, dekCache: map[string]cachedCipher{}}
}

const stackPath = "/api/stacks/{org}/{project}/{stack}"
const updatePath = stackPath + "/{kind}/{updateID}"

// Handler serves the REST API under /api/ and, if console is non-nil, the web console elsewhere.
// They use separate muxes because the console's /{org}/{project}/{stack} paths would otherwise
// conflict with API patterns.
func (s *Server) Handler(console http.Handler) http.Handler {
	api := s.apiHandler()
	probes := s.probes()
	return s.logRequests(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	mux.HandleFunc("POST /api/stacks/{org}/{project}", s.user(s.createStack))
	mux.HandleFunc("GET "+stackPath, s.stack(s.getStack))
	mux.HandleFunc("DELETE "+stackPath, s.stack(s.deleteStack))
	mux.HandleFunc("POST "+stackPath+"/rename", s.stack(s.renameStack))
	mux.HandleFunc("PATCH "+stackPath+"/tags", s.stack(s.updateTags))
	mux.HandleFunc("GET "+stackPath+"/export", s.stack(s.exportStack))
	mux.HandleFunc("GET "+stackPath+"/export/{version}", s.stack(s.exportStack))
	mux.HandleFunc("POST "+stackPath+"/import", s.stack(s.importStack))
	mux.HandleFunc("GET "+stackPath+"/outputs", s.stack(s.stackOutputs))
	mux.HandleFunc("GET "+stackPath+"/updates", s.stack(s.history))
	mux.HandleFunc("GET "+stackPath+"/updates/latest", s.stack(s.latestUpdate))
	mux.HandleFunc("GET "+stackPath+"/updates/{version}", s.stack(s.updateByVersion))

	// Managed secrets.
	mux.HandleFunc("POST "+stackPath+"/encrypt", s.stack(s.encrypt))
	mux.HandleFunc("POST "+stackPath+"/decrypt", s.stack(s.decrypt))
	mux.HandleFunc("POST "+stackPath+"/batch-encrypt", s.stack(s.batchEncrypt))
	mux.HandleFunc("POST "+stackPath+"/batch-decrypt", s.stack(s.batchDecrypt))
	mux.HandleFunc("POST "+stackPath+"/decrypt/log-decryption", s.stack(noContent))
	mux.HandleFunc("POST "+stackPath+"/decrypt/log-batch-decryption", s.stack(noContent))

	// Update lifecycle.
	for _, kind := range []string{"update", "preview", "refresh", "destroy"} {
		mux.HandleFunc("POST "+stackPath+"/"+kind, s.stack(s.createUpdate(kind)))
	}
	mux.HandleFunc("GET "+updatePath, s.stack(s.getUpdateStatus))
	mux.HandleFunc("POST "+updatePath, s.stack(s.startUpdate))
	mux.HandleFunc("POST "+updatePath+"/cancel", s.stack(s.cancelUpdate))
	mux.HandleFunc("PATCH "+updatePath+"/checkpoint", s.lease(s.patchCheckpoint))
	mux.HandleFunc("POST "+updatePath+"/events", s.lease(s.postEvent))
	mux.HandleFunc("POST "+updatePath+"/events/batch", s.lease(s.postEventBatch))
	mux.HandleFunc("POST "+updatePath+"/renew_lease", s.lease(s.renewLease))
	mux.HandleFunc("POST "+updatePath+"/complete", s.lease(s.completeUpdate))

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

func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: 200}
		next.ServeHTTP(rec, r)
		s.log.Info("request", "method", r.Method, "path", r.URL.Path, "query", r.URL.RawQuery,
			"status", rec.status, "dur", time.Since(start).Round(time.Microsecond))
	})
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

type principal struct {
	login     string
	tokenName string
	orgs      []string
}

func (p principal) memberOf(org string) bool {
	for _, o := range p.orgs {
		if o == org {
			return true
		}
	}
	return false
}

type ctxKey int

const (
	principalKey ctxKey = iota
	stackKey
	updateKey
)

func (s *Server) authenticate(r *http.Request) (principal, bool) {
	scheme, tok, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || scheme != "token" || tok == "" {
		return principal{}, false
	}
	login, name, err := s.store.LookupToken(r.Context(), tok)
	if err != nil {
		return principal{}, false
	}
	return principal{login: login, tokenName: name, orgs: s.OrgsFor(login)}, true
}

// OrgsFor returns the orgs a user belongs to: their personal org plus the configured ones.
func (s *Server) OrgsFor(login string) []string {
	orgs := []string{login}
	for _, o := range s.cfg.Orgs {
		if o != login {
			orgs = append(orgs, o)
		}
	}
	return orgs
}

// user requires a valid access token.
func (s *Server) user(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, ok := s.authenticate(r)
		if !ok {
			writeError(w, http.StatusUnauthorized, "Unauthorized: No credentials provided or are invalid.")
			return
		}
		if org := r.PathValue("org"); org != "" && !p.memberOf(org) {
			writeError(w, http.StatusNotFound, fmt.Sprintf("Organization '%s' not found", org))
			return
		}
		h(w, r.WithContext(context.WithValue(r.Context(), principalKey, p)))
	}
}

// stack requires a valid access token and loads the stack named in the path.
func (s *Server) stack(h http.HandlerFunc) http.HandlerFunc {
	return s.user(func(w http.ResponseWriter, r *http.Request) {
		st, err := s.store.GetStack(r.Context(), r.PathValue("org"), r.PathValue("project"), r.PathValue("stack"))
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, fmt.Sprintf("Stack '%s/%s/%s' not found",
				r.PathValue("org"), r.PathValue("project"), r.PathValue("stack")))
			return
		}
		if err != nil {
			s.internalError(w, err)
			return
		}
		h(w, r.WithContext(context.WithValue(r.Context(), stackKey, st)))
	})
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
			s.notFoundOr(w, err)
			return
		}
		u, err := s.store.GetUpdate(r.Context(), st.ID, r.PathValue("updateID"))
		if err != nil {
			s.notFoundOr(w, err)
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
		ctx := context.WithValue(r.Context(), stackKey, st)
		ctx = context.WithValue(ctx, updateKey, u)
		h(w, r.WithContext(ctx))
	}
}

func principalFrom(r *http.Request) principal { return r.Context().Value(principalKey).(principal) }
func stackFrom(r *http.Request) *store.Stack  { return r.Context().Value(stackKey).(*store.Stack) }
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

func (s *Server) internalError(w http.ResponseWriter, err error) {
	s.log.Error("internal error", "err", err)
	writeError(w, http.StatusInternalServerError, "Internal Server Error")
}

func (s *Server) notFoundOr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "Not Found")
	case errors.Is(err, store.ErrConflict):
		writeError(w, http.StatusConflict, "Conflict: "+strings.TrimPrefix(err.Error(), "conflict: "))
	default:
		s.internalError(w, err)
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
