package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pulumi/pulumi/sdk/v3/go/common/apitype"

	"stewrd/internal/access"
	"stewrd/internal/blob"
	"stewrd/internal/keys"
	"stewrd/internal/keys/keystest"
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
	blobs  blob.Store
	opts   envOpts
	srvs   []*httptest.Server
	apps   []*server.Server
}

type envOpts struct {
	lease        time.Duration
	keepVersions int
	keyring      *keys.Keyring // default: a local key file shared by all servers
	keyCacheTTL  time.Duration
	maxStale     time.Duration
	config       func(*server.Config) // adjust the server's config
	logTo        io.Writer            // JSON request logs (default: discarded)
}

func newEnv(t *testing.T, opts ...envOpts) *env {
	t.Helper()
	e := &env{t: t, dsn: testdb.New(t), master: t.TempDir()}
	if len(opts) > 0 {
		e.opts = opts[0]
	}
	b, err := blob.Open(context.Background(), "file://"+t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e.blobs = b
	e.addServer(e.opts)
	st := e.openStore()
	if err := st.CreateUser(context.Background(), "alice", access.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	if err := st.AddToken(context.Background(), "alice", "test", testToken); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) openStore() *store.Store {
	e.t.Helper()
	st, err := store.Open(context.Background(), e.dsn,
		store.Options{Blobs: e.blobs, KeepVersions: e.opts.keepVersions})
	if err != nil {
		e.t.Fatalf("opening store: %v", err)
	}
	e.t.Cleanup(func() { st.Close() })
	return st
}

// addServer starts another app server against the same database.
func (e *env) addServer(o envOpts) *httptest.Server {
	e.t.Helper()
	kr := o.keyring
	if kr == nil {
		local, err := keys.LoadLocal("", e.master)
		if err != nil {
			e.t.Fatal(err)
		}
		kr = keys.NewKeyring(local)
	}
	logTo := o.logTo
	if logTo == nil {
		logTo = io.Discard
	}
	log := slog.New(slog.NewJSONHandler(logTo, nil))
	cfg := server.Config{Org: "acme", LeaseDuration: o.lease, KeyCacheTTL: o.keyCacheTTL, KeyCacheMaxStale: o.maxStale}
	if o.config != nil {
		o.config(&cfg)
	}
	srv := server.New(cfg, e.openStore(), kr, log)
	hs := httptest.NewServer(srv.Handler(nil))
	e.t.Cleanup(hs.Close)
	e.srvs = append(e.srvs, hs)
	e.apps = append(e.apps, srv)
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

// startUpdate creates and starts an update, returning its ID and lease header.
func (e *env) startUpdate(stack string) (id, lease string) {
	e.t.Helper()
	id = e.createUpdate(0, stack)
	var started apitype.StartUpdateResponse
	if code := e.call(0, "POST", stack+"/update/"+id, tok(testToken), apitype.StartUpdateRequest{}, &started); code != 200 {
		e.t.Fatalf("start update: %d", code)
	}
	return id, "update-token " + started.Token
}

func (e *env) checkpoint(stack, id, lease, marker string) {
	e.t.Helper()
	dep := json.RawMessage(`{"resources":[{"urn":"urn:pulumi:dev::web::pulumi:pulumi:Stack::web-dev","custom":false,"type":"pulumi:pulumi:Stack","outputs":{"marker":"` + marker + `"}}]}`)
	if code := e.call(0, "PATCH", stack+"/update/"+id+"/checkpoint", lease,
		apitype.PatchUpdateCheckpointRequest{Version: 3, Deployment: dep}, nil); code >= 300 {
		e.t.Fatalf("checkpoint: %d", code)
	}
}

func (e *env) complete(stack, id, lease string) {
	e.t.Helper()
	if code := e.call(0, "POST", stack+"/update/"+id+"/complete", lease,
		apitype.CompleteUpdateRequest{Status: apitype.StatusSucceeded}, nil); code >= 300 {
		e.t.Fatalf("complete: %d", code)
	}
}

// exported returns the stack's exported deployment (at version v, or latest if v<0) and the
// HTTP status.
func (e *env) exported(stack string, v int) (string, int) {
	e.t.Helper()
	path := stack + "/export"
	if v >= 0 {
		path += "/" + strconv.Itoa(v)
	}
	var ud apitype.UntypedDeployment
	code := e.call(0, "GET", path, tok(testToken), nil, &ud)
	return string(ud.Deployment), code
}

func (e *env) objects() []string {
	e.t.Helper()
	keys, err := e.blobs.List(context.Background(), "")
	if err != nil {
		e.t.Fatal(err)
	}
	return keys
}

func TestInProgressCheckpointsOnlyBecomeAnObjectWhenTheUpdateCompletes(t *testing.T) {
	e := newEnv(t)
	stack := e.createStack("dev")
	id, lease := e.startUpdate(stack)
	for i := 0; i < 5; i++ {
		e.checkpoint(stack, id, lease, "step-"+strconv.Itoa(i))
	}
	if objs := e.objects(); len(objs) != 0 {
		t.Fatalf("objects before completion: %v", objs)
	}
	e.complete(stack, id, lease)
	if objs := e.objects(); len(objs) != 1 {
		t.Fatalf("objects after completion: %v, want exactly 1", objs)
	}
	if dep, _ := e.exported(stack, -1); !strings.Contains(dep, "step-4") {
		t.Fatalf("export after completion: %s", dep)
	}
}

func TestAbandonedUpdatesLastCheckpointSurvivesLeaseTakeover(t *testing.T) {
	e := newEnv(t, envOpts{lease: time.Second})
	stack := e.createStack("dev")
	id, lease := e.startUpdate(stack)
	e.checkpoint(stack, id, lease, "created-before-crash")
	// The CLI crashes here: no complete, no lease renewal.
	time.Sleep(2100 * time.Millisecond)

	e.startUpdate(stack) // takes over the expired lease
	if dep, code := e.exported(stack, -1); code != 200 || !strings.Contains(dep, "created-before-crash") {
		t.Fatalf("export after takeover (%d): %s", code, dep)
	}
}

func TestOnlyTheConfiguredNumberOfVersionsIsKept(t *testing.T) {
	e := newEnv(t, envOpts{keepVersions: 2})
	stack := e.createStack("dev")
	for i := 1; i <= 3; i++ {
		id, lease := e.startUpdate(stack)
		e.checkpoint(stack, id, lease, "v"+strconv.Itoa(i))
		e.complete(stack, id, lease)
	}
	if _, code := e.exported(stack, 1); code != 404 {
		t.Fatalf("export of pruned version 1: got %d, want 404", code)
	}
	for v := 2; v <= 3; v++ {
		if dep, code := e.exported(stack, v); code != 200 || !strings.Contains(dep, "v"+strconv.Itoa(v)) {
			t.Fatalf("export of version %d (%d): %s", v, code, dep)
		}
	}
	if objs := e.objects(); len(objs) != 2 {
		t.Fatalf("objects: %v, want 2", objs)
	}
}

func TestAnUpdateCanMoveBetweenServersMidway(t *testing.T) {
	e := newEnv(t)
	e.addServer(envOpts{})
	stack := e.createStack("dev")

	id := e.createUpdate(0, stack)
	var started apitype.StartUpdateResponse
	if code := e.call(1, "POST", stack+"/update/"+id, tok(testToken), apitype.StartUpdateRequest{}, &started); code != 200 {
		t.Fatalf("start on server 1: %d", code)
	}
	lease := "update-token " + started.Token
	dep := json.RawMessage(`{"resources":[{"urn":"urn:pulumi:dev::web::pulumi:pulumi:Stack::web-dev","custom":false,"type":"pulumi:pulumi:Stack","outputs":{"marker":"spanned"}}]}`)
	if code := e.call(0, "PATCH", stack+"/update/"+id+"/checkpoint", lease,
		apitype.PatchUpdateCheckpointRequest{Version: 3, Deployment: dep}, nil); code >= 300 {
		t.Fatalf("checkpoint on server 0: %d", code)
	}
	var renewed apitype.RenewUpdateLeaseResponse
	if code := e.call(1, "POST", stack+"/update/"+id+"/renew_lease", lease,
		apitype.RenewUpdateLeaseRequest{Duration: 60}, &renewed); code != 200 {
		t.Fatalf("renew on server 1: %d", code)
	}
	if code := e.call(0, "POST", stack+"/update/"+id+"/complete", lease,
		apitype.CompleteUpdateRequest{Status: apitype.StatusSucceeded}, nil); code >= 300 {
		t.Fatalf("complete on server 0: %d", code)
	}
	var ud apitype.UntypedDeployment
	if code := e.call(1, "GET", stack+"/export", tok(testToken), nil, &ud); code != 200 || !strings.Contains(string(ud.Deployment), "spanned") {
		t.Fatalf("export on server 1 (%d): %s", code, ud.Deployment)
	}
}

func TestSecretsWorkOnEveryServer(t *testing.T) {
	e := newEnv(t)
	e.addServer(envOpts{})
	stack := e.createStack("dev")
	var enc apitype.EncryptValueResponse
	if code := e.call(0, "POST", stack+"/encrypt", tok(testToken), apitype.EncryptValueRequest{Plaintext: []byte("hunter2")}, &enc); code != 200 {
		t.Fatalf("encrypt: %d", code)
	}
	var dec apitype.DecryptValueResponse
	if code := e.call(1, "POST", stack+"/decrypt", tok(testToken), apitype.DecryptValueRequest{Ciphertext: enc.Ciphertext}, &dec); code != 200 || string(dec.Plaintext) != "hunter2" {
		t.Fatalf("decrypt on the other server (%d): %q", code, dec.Plaintext)
	}
}

func TestHealthAndReadiness(t *testing.T) {
	e := newEnv(t)
	for _, p := range []string{"/healthz", "/readyz"} {
		if code := e.call(0, "GET", p, "", nil, nil); code != 200 {
			t.Fatalf("%s: %d", p, code)
		}
	}
	e.apps[0].Drain()
	if code := e.call(0, "GET", "/readyz", "", nil, nil); code != 503 {
		t.Fatalf("readyz while draining: got %d, want 503", code)
	}
	if code := e.call(0, "GET", "/healthz", "", nil, nil); code != 200 {
		t.Fatalf("healthz while draining: got %d, want 200", code)
	}
}

func (e *env) encrypt(i int, stack, plaintext string) []byte {
	e.t.Helper()
	var enc apitype.EncryptValueResponse
	if code := e.call(i, "POST", stack+"/encrypt", tok(testToken), apitype.EncryptValueRequest{Plaintext: []byte(plaintext)}, &enc); code != 200 {
		e.t.Fatalf("encrypt: %d", code)
	}
	return enc.Ciphertext
}

func (e *env) decrypt(i int, stack string, ct []byte) (string, int) {
	e.t.Helper()
	var dec apitype.DecryptValueResponse
	code := e.call(i, "POST", stack+"/decrypt", tok(testToken), apitype.DecryptValueRequest{Ciphertext: ct}, &dec)
	return string(dec.Plaintext), code
}

func TestSecretsSurviveMovingToANewKeyProvider(t *testing.T) {
	ctx := context.Background()
	oldP, newP := keystest.NewFake("old-provider"), keystest.NewFake("new-provider")
	e := newEnv(t, envOpts{keyring: keys.NewKeyring(oldP)})
	stack := e.createStack("dev")
	ct := e.encrypt(0, stack, "hunter2")

	// Switch the active provider, keeping the old one configured for existing keys.
	e.addServer(envOpts{keyring: keys.NewKeyring(newP, oldP)})
	if pt, code := e.decrypt(1, stack, ct); code != 200 || pt != "hunter2" {
		t.Fatalf("decrypt after switching providers (%d): %q", code, pt)
	}

	// Rewrap every data key with the new provider; after that the old one can be removed.
	moved, err := server.RewrapDataKeys(ctx, e.openStore(), keys.NewKeyring(newP, oldP), nil)
	if err != nil || moved != 1 {
		t.Fatalf("rewrap: moved %d, err %v", moved, err)
	}
	e.addServer(envOpts{keyring: keys.NewKeyring(newP)})
	if pt, code := e.decrypt(2, stack, ct); code != 200 || pt != "hunter2" {
		t.Fatalf("decrypt with only the new provider (%d): %q", code, pt)
	}
	if again, _ := server.RewrapDataKeys(ctx, e.openStore(), keys.NewKeyring(newP), nil); again != 0 {
		t.Fatalf("second rewrap moved %d keys, want 0", again)
	}
}

func TestShortKeyServiceOutageDoesNotBreakSecrets(t *testing.T) {
	kms := keystest.NewFake("kms")
	e := newEnv(t, envOpts{keyring: keys.NewKeyring(kms), keyCacheTTL: 200 * time.Millisecond})
	stack := e.createStack("dev")
	ct := e.encrypt(0, stack, "hunter2") // unwraps the data key into the cache

	kms.SetDown(true)
	if pt, code := e.decrypt(0, stack, ct); code != 200 || pt != "hunter2" {
		t.Fatalf("decrypt during outage, cache fresh (%d): %q", code, pt)
	}
	time.Sleep(300 * time.Millisecond) // cache entry now stale, key service still down
	if pt, code := e.decrypt(0, stack, ct); code != 200 || pt != "hunter2" {
		t.Fatalf("decrypt during outage, cache stale (%d): %q", code, pt)
	}
	// A stack whose key isn't cached can't be served until the key service is back.
	if code := e.call(0, "POST", "/api/stacks/acme/web", tok(testToken), apitype.CreateStackRequest{StackName: "new"}, nil); code != 503 {
		t.Fatalf("creating a stack during the outage: got %d, want 503", code)
	}
	kms.SetDown(false)
	if code := e.call(0, "POST", "/api/stacks/acme/web", tok(testToken), apitype.CreateStackRequest{StackName: "new"}, nil); code != 200 {
		t.Fatalf("creating a stack after the outage: %d", code)
	}
}

func TestALongKeyServiceOutageStopsServingSecrets(t *testing.T) {
	kms := keystest.NewFake("kms")
	e := newEnv(t, envOpts{keyring: keys.NewKeyring(kms), keyCacheTTL: 100 * time.Millisecond,
		maxStale: 200 * time.Millisecond})
	stack := e.createStack("dev")
	ct := e.encrypt(0, stack, "hunter2")

	// Revoking stewrd's access to the key (or a long outage) must take effect on running
	// servers, not only on new ones.
	kms.SetDown(true)
	time.Sleep(150 * time.Millisecond) // stale, within the grace period
	if pt, code := e.decrypt(0, stack, ct); code != 200 || pt != "hunter2" {
		t.Fatalf("decrypt within the grace period (%d): %q", code, pt)
	}
	time.Sleep(250 * time.Millisecond) // past TTL + grace
	if _, code := e.decrypt(0, stack, ct); code != 503 {
		t.Fatalf("decrypt long after the key service went away: %d, want 503", code)
	}
	kms.SetDown(false)
	if pt, code := e.decrypt(0, stack, ct); code != 200 || pt != "hunter2" {
		t.Fatalf("decrypt once the key service is back (%d): %q", code, pt)
	}
}

func TestDataKeysAreUnwrappedOncePerServerNotPerSecret(t *testing.T) {
	kms := keystest.NewFake("kms")
	e := newEnv(t, envOpts{keyring: keys.NewKeyring(kms)})
	stack := e.createStack("dev")
	before := kms.Calls()
	for i := 0; i < 20; i++ {
		e.encrypt(0, stack, "v")
	}
	if n := kms.Calls() - before; n > 1 {
		t.Fatalf("20 encryptions made %d key service calls, want at most 1", n)
	}
}
