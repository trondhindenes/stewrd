package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pulumi/pulumi/sdk/v3/go/common/apitype"

	"stewrd/internal/keys"
	"stewrd/internal/server"
	"stewrd/internal/store"
	"stewrd/internal/testdb"
)

const testToken = "test-token"

// env is one stewrd database with one or more app servers in front of it.
type env struct {
	t      *testing.T
	dsn    string
	master string
	srvs   []*httptest.Server
}

type envOpts struct {
	lease time.Duration
}

func newEnv(t *testing.T, opts ...envOpts) *env {
	t.Helper()
	e := &env{t: t, dsn: testdb.New(t), master: t.TempDir()}
	o := envOpts{}
	if len(opts) > 0 {
		o = opts[0]
	}
	e.addServer(o)
	st := e.openStore()
	if err := st.AddToken(context.Background(), "alice", "test", testToken); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) openStore() *store.Store {
	e.t.Helper()
	st, err := store.Open(context.Background(), e.dsn)
	if err != nil {
		e.t.Fatalf("opening store: %v", err)
	}
	e.t.Cleanup(func() { st.Close() })
	return st
}

// addServer starts another app server against the same database.
func (e *env) addServer(o envOpts) *httptest.Server {
	e.t.Helper()
	kr, err := keys.LoadMaster("", e.master)
	if err != nil {
		e.t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := server.New(server.Config{Orgs: []string{"acme"}, LeaseDuration: o.lease}, e.openStore(), kr, log)
	hs := httptest.NewServer(srv.Handler(nil))
	e.t.Cleanup(hs.Close)
	e.srvs = append(e.srvs, hs)
	return hs
}

// call makes a request to server i and decodes a JSON response into out (if non-nil).
func (e *env) call(i int, method, path, auth string, body, out any) int {
	e.t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			e.t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, e.srvs[i].URL+path, rd)
	if err != nil {
		e.t.Fatal(err)
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	if out != nil && resp.StatusCode < 300 {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			e.t.Fatalf("%s %s: decoding response: %v", method, path, err)
		}
	}
	return resp.StatusCode
}

func tok(t string) string { return "token " + t }

func (e *env) createStack(name string) string {
	e.t.Helper()
	if code := e.call(0, "POST", "/api/stacks/acme/web", tok(testToken),
		apitype.CreateStackRequest{StackName: name}, nil); code != 200 {
		e.t.Fatalf("create stack: %d", code)
	}
	return "/api/stacks/acme/web/" + name
}

// createUpdate creates (but doesn't start) an update and returns its ID.
func (e *env) createUpdate(i int, stack string) string {
	e.t.Helper()
	var resp apitype.UpdateProgramResponse
	if code := e.call(i, "POST", stack+"/update", tok(testToken),
		apitype.UpdateProgramRequest{Name: "web", Runtime: "yaml"}, &resp); code != 200 {
		e.t.Fatalf("create update: %d", code)
	}
	return resp.UpdateID
}

func TestOnlyOneUpdateHoldsTheLeaseAcrossServers(t *testing.T) {
	e := newEnv(t)
	e.addServer(envOpts{})
	stack := e.createStack("dev")

	// Several updates, created and started at the same moment through different servers.
	const n = 6
	ids := make([]string, n)
	for i := range ids {
		ids[i] = e.createUpdate(i%2, stack)
	}
	codes := make([]int, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range ids {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			codes[i] = e.call(i%2, "POST", stack+"/update/"+ids[i], tok(testToken), apitype.StartUpdateRequest{}, nil)
		}(i)
	}
	close(start)
	wg.Wait()

	won := 0
	for i, c := range codes {
		switch c {
		case 200:
			won++
		case 409:
		default:
			t.Errorf("update %d: unexpected status %d", i, c)
		}
	}
	if won != 1 {
		t.Fatalf("%d updates got the lease, want exactly 1 (statuses %v)", won, codes)
	}
}

func TestExpiredLeaseIsTakenOver(t *testing.T) {
	e := newEnv(t, envOpts{lease: time.Second})
	stack := e.createStack("dev")

	first := e.createUpdate(0, stack)
	var started apitype.StartUpdateResponse
	if code := e.call(0, "POST", stack+"/update/"+first, tok(testToken), apitype.StartUpdateRequest{}, &started); code != 200 {
		t.Fatalf("start first: %d", code)
	}
	second := e.createUpdate(0, stack)
	if code := e.call(0, "POST", stack+"/update/"+second, tok(testToken), apitype.StartUpdateRequest{}, nil); code != 409 {
		t.Fatalf("second update while lease is live: got %d, want 409", code)
	}

	time.Sleep(2100 * time.Millisecond) // the first CLI "died" without renewing
	third := e.createUpdate(0, stack)
	if code := e.call(0, "POST", stack+"/update/"+third, tok(testToken), apitype.StartUpdateRequest{}, nil); code != 200 {
		t.Fatalf("update after lease expiry: got %d, want 200", code)
	}
	// The abandoned update can no longer write.
	code := e.call(0, "PATCH", stack+"/update/"+first+"/checkpoint", "update-token "+started.Token,
		apitype.PatchUpdateCheckpointRequest{Version: 3, Deployment: json.RawMessage(`{}`)}, nil)
	if code < 400 {
		t.Fatalf("checkpoint from abandoned update: got %d, want an error", code)
	}
}

func TestCheckpointRoundTripsThroughExport(t *testing.T) {
	e := newEnv(t)
	stack := e.createStack("dev")
	id := e.createUpdate(0, stack)
	var started apitype.StartUpdateResponse
	e.call(0, "POST", stack+"/update/"+id, tok(testToken), apitype.StartUpdateRequest{}, &started)

	dep := json.RawMessage(`{"manifest":{"time":"2026-01-01T00:00:00Z","magic":"m","version":"v"},"resources":[{"urn":"urn:pulumi:dev::web::pulumi:pulumi:Stack::web-dev","custom":false,"type":"pulumi:pulumi:Stack"}]}`)
	lease := "update-token " + started.Token
	if code := e.call(0, "PATCH", stack+"/update/"+id+"/checkpoint", lease,
		apitype.PatchUpdateCheckpointRequest{Version: 3, Deployment: dep}, nil); code >= 300 {
		t.Fatalf("checkpoint: %d", code)
	}
	if code := e.call(0, "POST", stack+"/update/"+id+"/complete", lease,
		apitype.CompleteUpdateRequest{Status: apitype.StatusSucceeded}, nil); code >= 300 {
		t.Fatalf("complete: %d", code)
	}

	var exported apitype.UntypedDeployment
	if code := e.call(0, "GET", stack+"/export", tok(testToken), nil, &exported); code != 200 {
		t.Fatalf("export: %d", code)
	}
	if !strings.Contains(string(exported.Deployment), "web-dev") || exported.Version != 3 {
		t.Fatalf("export returned %s (version %d)", exported.Deployment, exported.Version)
	}
	var st apitype.Stack
	e.call(0, "GET", stack, tok(testToken), nil, &st)
	if st.Version != 1 || st.ActiveUpdate != "" {
		t.Fatalf("stack after update: version %d, active %q", st.Version, st.ActiveUpdate)
	}
}

