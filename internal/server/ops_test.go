package server_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"stewrd/internal/server"
)

// raw sends a request with extra headers and returns the response (body already read).
func (e *env) raw(method, path string, header map[string]string) (*http.Response, string) {
	e.t.Helper()
	req, err := http.NewRequest(method, e.srvs[0].URL+path, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

// requestLogs returns the request log entries (JSON lines) for path.
func requestLogs(t *testing.T, logs string, path string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) != nil {
			t.Fatalf("log line isn't JSON: %s", line)
		}
		if m["msg"] == "request" && m["path"] == path {
			out = append(out, m)
		}
	}
	return out
}

func TestRequestsCarryAnIDIntoTheLogs(t *testing.T) {
	logs := &syncBuffer{}
	e := newEnv(t, envOpts{logTo: logs})

	resp, _ := e.raw("GET", "/api/user", map[string]string{"Authorization": tok(testToken), "X-Request-Id": "req-abc-123"})
	if got := resp.Header.Get("X-Request-Id"); got != "req-abc-123" {
		t.Fatalf("X-Request-Id echoed as %q", got)
	}
	resp, _ = e.raw("GET", "/api/capabilities", nil)
	generated := resp.Header.Get("X-Request-Id")
	if len(generated) < 16 {
		t.Fatalf("no request ID generated: %q", generated)
	}

	user := requestLogs(t, logs.String(), "/api/user")
	if len(user) != 1 || user[0]["request_id"] != "req-abc-123" || user[0]["route"] != "GET /api/user" {
		t.Fatalf("request log for /api/user: %v", user)
	}
	if caps := requestLogs(t, logs.String(), "/api/capabilities"); len(caps) != 1 || caps[0]["request_id"] != generated {
		t.Fatalf("request log for /api/capabilities: %v", caps)
	}
	// A client can't inject arbitrary text into the logs through the header.
	resp, _ = e.raw("GET", "/api/capabilities", map[string]string{"X-Request-Id": strings.Repeat("x", 300)})
	if len(resp.Header.Get("X-Request-Id")) > 128 {
		t.Fatal("an oversized request ID was accepted")
	}
}

func TestSecretsAndTokensNeverReachTheLogs(t *testing.T) {
	logs := &syncBuffer{}
	e := newEnv(t, envOpts{logTo: logs})
	e.raw("GET", "/api/user", map[string]string{"Authorization": tok(testToken)})
	e.raw("GET", "/api/user?accessToken=leaked-token&code=leaked-code&state=leaked-state&page=2", nil)
	e.raw("GET", "/api/user", map[string]string{"Authorization": "token not-a-real-token-but-secret"})

	out := logs.String()
	for _, secret := range []string{testToken, "leaked-token", "leaked-code", "leaked-state", "not-a-real-token-but-secret"} {
		if strings.Contains(out, secret) {
			t.Errorf("%q appears in the logs", secret)
		}
	}
	if !strings.Contains(out, "page=2") {
		t.Error("harmless query parameters were dropped from the log")
	}
}

func TestMetricsCountRequestsPerRoute(t *testing.T) {
	e := newEnv(t)
	stack := e.stackIn("dev")
	id, lease := e.startUpdate(stack)
	e.checkpoint(stack, id, lease, "m")
	e.raw("GET", "/api/nope/not/a/route", nil)

	rec := httptest.NewRecorder()
	e.apps[0].MetricsHandler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	body := rec.Body.String()
	for _, want := range []string{
		`stewrd_http_requests_total{code="200",method="POST",route="POST /api/stacks/{org}/{project}"}`,
		`stewrd_http_request_duration_seconds_bucket{method="POST",route="POST /api/stacks/{org}/{project}"`,
		`route="unmatched"`, // unknown paths don't create a label value each
		`stewrd_checkpoint_bytes_count{kind="full"}`,
		"stewrd_active_operations 1",
		"stewrd_key_service_calls_total",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics lack %s", want)
		}
	}
	if strings.Contains(body, "/api/nope") {
		t.Error("an unknown path became a metric label")
	}
}

func TestPerTokenRateLimit(t *testing.T) {
	e := newEnv(t, envOpts{config: func(c *server.Config) { c.Limits.TokenRate, c.Limits.TokenBurst = 0.001, 3 }})
	auth := map[string]string{"Authorization": tok(testToken)}
	for i := range 3 {
		if resp, _ := e.raw("GET", "/api/user", auth); resp.StatusCode != 200 {
			t.Fatalf("request %d: %d", i, resp.StatusCode)
		}
	}
	resp, _ := e.raw("GET", "/api/user", auth)
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("over the limit: %d, Retry-After %q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	// Probes are never limited.
	if resp, _ := e.raw("GET", "/healthz", nil); resp.StatusCode != 200 {
		t.Fatalf("healthz: %d", resp.StatusCode)
	}
}

func TestPerIPRateLimitHonoursTrustedProxies(t *testing.T) {
	limits := func(c *server.Config) { c.Limits.IPRate, c.Limits.IPBurst = 0.001, 1 }
	direct := newEnv(t, envOpts{config: limits})
	first, _ := direct.raw("GET", "/api/capabilities", map[string]string{"X-Forwarded-For": "10.0.0.1"})
	second, _ := direct.raw("GET", "/api/capabilities", map[string]string{"X-Forwarded-For": "10.0.0.2"})
	if first.StatusCode != 200 || second.StatusCode != 429 {
		t.Fatalf("untrusted X-Forwarded-For must be ignored: %d, %d", first.StatusCode, second.StatusCode)
	}

	proxied := newEnv(t, envOpts{config: func(c *server.Config) {
		limits(c)
		c.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}
	}})
	codes := []int{}
	for _, ip := range []string{"10.0.0.1", "10.0.0.2", "10.0.0.1"} {
		// The proxy appends the client's address; anything before it came from the client.
		resp, _ := proxied.raw("GET", "/api/capabilities", map[string]string{"X-Forwarded-For": "6.6.6.6, " + ip})
		codes = append(codes, resp.StatusCode)
	}
	if codes[0] != 200 || codes[1] != 200 || codes[2] != 429 {
		t.Fatalf("per-client limits behind a trusted proxy: %v", codes)
	}
}

func TestSignInHasAStricterLimit(t *testing.T) {
	e := newEnv(t, envOpts{config: func(c *server.Config) { c.Limits.SignInPerMinute = 2 }})
	console := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	hs := httptest.NewServer(e.apps[0].Handler(console))
	defer hs.Close()
	post := func(path string) int {
		resp, err := http.Post(hs.URL+path, "application/x-www-form-urlencoded", strings.NewReader("token=x"))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if post("/login") != 200 || post("/login") != 200 || post("/login") != 429 {
		t.Fatal("sign-in attempts weren't limited")
	}
	resp, err := http.Get(hs.URL + "/acme")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("other console pages share the sign-in limit: %d", resp.StatusCode)
	}
}

func TestRequestsAreTracedIntoTheDatabase(t *testing.T) {
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(prev); _ = tp.Shutdown(context.Background()) })

	e := newEnv(t)
	e.stackIn("dev")
	names := map[string]bool{}
	var serverTrace string
	for _, s := range exp.GetSpans() {
		names[s.Name] = true
		if s.Name == "POST /api/stacks/{org}/{project}" {
			serverTrace = s.SpanContext.TraceID().String()
		}
	}
	if serverTrace == "" {
		t.Fatalf("no server span for the create-stack route; spans: %v", names)
	}
	var dbInTrace, keyInTrace bool
	for _, s := range exp.GetSpans() {
		if s.SpanContext.TraceID().String() != serverTrace {
			continue
		}
		for _, a := range s.Attributes {
			dbInTrace = dbInTrace || strings.HasPrefix(string(a.Key), "db.")
		}
		keyInTrace = keyInTrace || strings.HasPrefix(s.Name, "keys.")
	}
	if !dbInTrace || !keyInTrace {
		t.Fatalf("database or key service spans missing from the request's trace (db %v, keys %v): %v", dbInTrace, keyInTrace, names)
	}
}
