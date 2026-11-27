package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/time/rate"

	"stewrd/internal/obs"
)

// Limits are per-server rate limits (each replica counts on its own). For each rate, zero means
// the default and a negative value turns the limit off.
type Limits struct {
	// TokenRate/TokenBurst: requests per second per access token or operation's lease. Default 100/s,
	// burst 300: a large `pulumi up` sends dozens of checkpoint and event requests per second.
	TokenRate  float64
	TokenBurst int
	// IPRate/IPBurst: requests per second per client IP, whatever the credentials. Default 200/s,
	// burst 400.
	IPRate  float64
	IPBurst int
	// SignInPerMinute: console sign-in attempts (token form and SSO) per client IP. Default 10.
	SignInPerMinute int
}

func (l *Limits) defaults() {
	if l.TokenRate == 0 {
		l.TokenRate = 100
	}
	if l.TokenBurst <= 0 {
		l.TokenBurst = 300
	}
	if l.IPRate == 0 {
		l.IPRate = 200
	}
	if l.IPBurst <= 0 {
		l.IPBurst = 400
	}
	if l.SignInPerMinute == 0 {
		l.SignInPerMinute = 10
	}
}

// ops is the per-server state of the operational middleware.
type ops struct {
	token, ip, signIn *limiterSet // nil when off
	trusted           []netip.Prefix
}

func newOps(cfg *Config) *ops {
	cfg.Limits.defaults()
	l := cfg.Limits
	o := &ops{trusted: cfg.TrustedProxies}
	if l.TokenRate > 0 {
		o.token = newLimiterSet(rate.Limit(l.TokenRate), l.TokenBurst)
	}
	if l.IPRate > 0 {
		o.ip = newLimiterSet(rate.Limit(l.IPRate), l.IPBurst)
	}
	if l.SignInPerMinute > 0 {
		o.signIn = newLimiterSet(rate.Every(time.Minute/time.Duration(l.SignInPerMinute)), l.SignInPerMinute)
	}
	return o
}

// ---- request IDs and logging ----

type requestIDKey struct{}

var validRequestID = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

func requestID(r *http.Request) string {
	if id := r.Header.Get("X-Request-Id"); validRequestID.MatchString(id) {
		return id // e.g. set by a load balancer, so its logs and ours line up
	}
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// withRequestID adds the request ID to every log entry made with a request's context.
type withRequestID struct{ slog.Handler }

func (h withRequestID) Handle(ctx context.Context, rec slog.Record) error {
	if id, ok := ctx.Value(requestIDKey{}).(string); ok {
		rec.AddAttrs(slog.String("request_id", id))
	}
	return h.Handler.Handle(ctx, rec)
}

func (h withRequestID) WithAttrs(as []slog.Attr) slog.Handler {
	return withRequestID{h.Handler.WithAttrs(as)}
}
func (h withRequestID) WithGroup(n string) slog.Handler { return withRequestID{h.Handler.WithGroup(n)} }

// sensitiveParams are query parameters whose values never go into logs (SSO codes and state,
// tokens the CLI login flow passes around, nonces).
var sensitiveParams = map[string]bool{"accesstoken": true, "token": true, "code": true, "state": true,
	"nonce": true, "clisessionnonce": true, "password": true, "secret": true, "key": true, "id_token": true}

func redactQuery(raw string) string {
	if raw == "" {
		return ""
	}
	q, err := url.ParseQuery(raw)
	if err != nil {
		return "[unparseable]"
	}
	for k := range q {
		if sensitiveParams[strings.ToLower(k)] {
			q[k] = []string{"[redacted]"}
		}
	}
	return q.Encode()
}

// ---- trusted proxies ----

// fromTrustedProxy rewrites a request that came through a trusted reverse proxy so the rest of
// stewrd sees the real client: RemoteAddr becomes the client address from X-Forwarded-For. From
// anyone else, X-Forwarded-* headers are removed, so they can't be spoofed.
func (o *ops) fromTrustedProxy(r *http.Request) {
	peer := addrOf(r.RemoteAddr)
	if !o.isTrusted(peer) {
		r.Header.Del("X-Forwarded-For")
		r.Header.Del("X-Forwarded-Proto")
		r.Header.Del("X-Forwarded-Host")
		return
	}
	// Walk X-Forwarded-For from the right (the hop closest to us); the first address that isn't
	// one of our proxies is the client. Anything further left was supplied by the client.
	var hops []string
	for _, h := range r.Header.Values("X-Forwarded-For") {
		hops = append(hops, strings.Split(h, ",")...)
	}
	for i := len(hops) - 1; i >= 0; i-- {
		a, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			break
		}
		if !o.isTrusted(a) || i == 0 {
			r.RemoteAddr = net.JoinHostPort(a.String(), "0")
			break
		}
	}
}

func (o *ops) isTrusted(a netip.Addr) bool {
	if !a.IsValid() {
		return false
	}
	a = a.Unmap()
	for _, p := range o.trusted {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

func addrOf(remote string) netip.Addr {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	a, _ := netip.ParseAddr(host)
	return a
}

// ---- rate limits ----

type limiterSet struct {
	mu    sync.Mutex
	r     rate.Limit
	burst int
	m     map[string]*limiterEntry
	swept time.Time
}

type limiterEntry struct {
	l    *rate.Limiter
	seen time.Time
}

func newLimiterSet(r rate.Limit, burst int) *limiterSet {
	return &limiterSet{r: r, burst: burst, m: map[string]*limiterEntry{}, swept: time.Now()}
}

// allow takes a token for key; if there's none, it returns how long until there is.
func (s *limiterSet) allow(key string) (bool, time.Duration) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if now.Sub(s.swept) > time.Minute { // forget idle clients (their buckets are full again anyway)
		for k, e := range s.m {
			if now.Sub(e.seen) > 10*time.Minute {
				delete(s.m, k)
			}
		}
		s.swept = now
	}
	e, ok := s.m[key]
	if !ok {
		e = &limiterEntry{l: rate.NewLimiter(s.r, s.burst)}
		s.m[key] = e
	}
	e.seen = now
	res := e.l.ReserveN(now, 1)
	if d := res.DelayFrom(now); d > 0 {
		res.CancelAt(now)
		return false, d
	}
	return true, 0
}

func tooMany(w http.ResponseWriter, limit string, wait time.Duration) {
	obs.RateLimited.WithLabelValues(limit).Inc()
	// The pulumi CLI retries 429s after Retry-After.
	w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(max(wait.Seconds(), 1)))))
	writeError(w, http.StatusTooManyRequests, "Too Many Requests")
}

func isSignIn(r *http.Request) bool {
	return (r.Method == http.MethodPost && r.URL.Path == "/login") ||
		(r.Method == http.MethodGet && (r.URL.Path == "/auth/login" || r.URL.Path == "/auth/callback"))
}

// limit applies the rate limits; it returns false (having answered 429) when one is exceeded.
func (o *ops) limit(w http.ResponseWriter, r *http.Request) bool {
	ip := addrOf(r.RemoteAddr).String()
	if o.ip != nil {
		if ok, wait := o.ip.allow(ip); !ok {
			tooMany(w, "ip", wait)
			return false
		}
	}
	if o.signIn != nil && isSignIn(r) {
		if ok, wait := o.signIn.allow(ip); !ok {
			tooMany(w, "sign-in", wait)
			return false
		}
	}
	if auth := r.Header.Get("Authorization"); auth != "" && o.token != nil {
		sum := sha256.Sum256([]byte(auth)) // never keep credentials in memory longer than needed
		if ok, wait := o.token.allow(hex.EncodeToString(sum[:16])); !ok {
			tooMany(w, "token", wait)
			return false
		}
	}
	return true
}

// ---- the middleware ----

// observe wraps every request: request ID, client address, rate limits, tracing span, metrics
// and the request log line.
func (s *Server) observe(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		s.ops.fromTrustedProxy(r)
		id := requestID(r)
		w.Header().Set("X-Request-Id", id)

		ctx := otel.GetTextMapPropagator().Extract(r.Context(), propagation.HeaderCarrier(r.Header))
		ctx, span := obs.Tracer().Start(ctx, r.Method+" "+r.URL.Path, trace.WithSpanKind(trace.SpanKindServer))
		defer span.End()
		r = r.WithContext(context.WithValue(ctx, requestIDKey{}, id))
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}

		probe := r.URL.Path == "/healthz" || r.URL.Path == "/readyz"
		if probe || s.ops.limit(rec, r) {
			next.ServeHTTP(rec, r)
		}

		// ServeMux sets the matched pattern on the request; unmatched paths share one label so
		// scanners can't blow up the metrics.
		route := r.Pattern
		if route == "" || route == "/" { // "/" is the catch-all for unknown paths
			route = "unmatched"
		}
		dur := time.Since(start)
		span.SetName(route)
		span.SetAttributes(attribute.String("http.request.method", r.Method), attribute.String("http.route", route),
			attribute.Int("http.response.status_code", rec.status), attribute.String("stewrd.request_id", id))
		if rec.status >= 500 {
			span.SetStatus(codes.Error, http.StatusText(rec.status))
		}
		obs.HTTPRequests.WithLabelValues(route, r.Method, strconv.Itoa(rec.status)).Inc()
		obs.HTTPDuration.WithLabelValues(route, r.Method).Observe(dur.Seconds())
		if !probe {
			s.log.InfoContext(r.Context(), "request", "method", r.Method, "path", r.URL.Path, "route", route,
				"query", redactQuery(r.URL.RawQuery), "status", rec.status, "bytes", r.ContentLength,
				"ip", addrOf(r.RemoteAddr).String(), "dur_ms", float64(dur.Microseconds())/1000)
		}
	})
}

// MetricsHandler serves Prometheus metrics: the process-wide ones (package obs) plus this
// server's view of the database (running operations across all servers).
func (s *Server) MetricsHandler() http.Handler {
	local := prometheus.NewRegistry()
	local.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "stewrd_active_operations", Help: "Operations (updates, previews, refreshes, ...) running across all servers.",
	}, func() float64 {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		n, err := s.store.CountRunningOperations(ctx)
		if err != nil {
			return math.NaN()
		}
		return float64(n)
	}))
	return promhttp.HandlerFor(prometheus.Gatherers{obs.Registry, local}, promhttp.HandlerOpts{})
}
