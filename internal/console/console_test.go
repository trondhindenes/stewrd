package console

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"stewrd/internal/access"
	"stewrd/internal/blob"
	"stewrd/internal/store"
	"stewrd/internal/testdb"
)

const checkpoint = `{"version":3,"deployment":{"manifest":{"time":"2026-01-01T00:00:00Z","magic":"","version":""},
 "secrets_providers":{"type":"service","state":{"owner":"acme","project":"web","stack":"dev"}},
 "resources":[
  {"urn":"urn:pulumi:dev::web::pulumi:pulumi:Stack::web-dev","custom":false,"type":"pulumi:pulumi:Stack",
   "outputs":{"url":"https://example.com","token":{"4dabf18193072939515e22adb298388d":"1b47061264138c4ac30d75fd1eb44270","ciphertext":"c2VjcmV0LWNpcGhlcnRleHQ="}}},
  {"urn":"urn:pulumi:dev::web::random:index/randomPet:RandomPet::pet","custom":true,"id":"happy-cat",
   "type":"random:index/randomPet:RandomPet","parent":"urn:pulumi:dev::web::pulumi:pulumi:Stack::web-dev",
   "inputs":{"length":2},"outputs":{"id":"happy-cat","length":2}}
 ]}}`

func setup(t *testing.T) (*httptest.Server, *store.Store) {
	f := setupFixture(t, Options{})
	return f.srv, f.st
}

type fixture struct {
	srv     *httptest.Server
	st      *store.Store
	console *Console
	dsn     string
	blobs   blob.Store
}

// another starts a second app server (store + console) on the same database.
func (f *fixture) another(t *testing.T, opts Options) *fixture {
	t.Helper()
	st, err := store.Open(context.Background(), f.dsn, store.Options{Blobs: f.blobs})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	c, err := New(st, "acme", slog.New(slog.NewTextHandler(io.Discard, nil)), opts)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(c.Handler())
	t.Cleanup(srv.Close)
	return &fixture{srv: srv, st: st, console: c, dsn: f.dsn, blobs: f.blobs}
}

func setupFixture(t *testing.T, opts Options) *fixture {
	t.Helper()
	ctx := context.Background()
	blobs, err := blob.Open(context.Background(), "file://"+t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dsn := testdb.New(t)
	st, err := store.Open(context.Background(), dsn, store.Options{Blobs: blobs})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.AddToken(ctx, "alice", "test", "tok-alice"); err != nil {
		t.Fatal(err)
	}
	for _, s := range []*store.Stack{
		{ID: store.NewID(), Org: "acme", Project: "web", Name: "dev", DEK: []byte{1}},
		{ID: store.NewID(), Org: "other", Project: "secret", Name: "prod", DEK: []byte{1}},
	} {
		if err := st.CreateStack(ctx, s, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	dev, _ := st.GetStack(ctx, "acme", "web", "dev")
	if _, err := st.ImportDeployment(ctx, dev.ID, []byte(checkpoint), 2); err != nil {
		t.Fatal(err)
	}
	// A preview with a planned create.
	pv := &store.Update{ID: "prev-1", StackID: dev.ID, Kind: "preview", Status: "not started", Program: []byte("{}")}
	if err := st.CreateUpdate(ctx, pv); err != nil {
		t.Fatal(err)
	}
	// Previews mark every step as a planning event.
	ev := json.RawMessage(`{"sequence":1,"timestamp":1,"resOutputsEvent":{"planning":true,"metadata":{"op":"update",
		"urn":"urn:pulumi:dev::web::random:index/randomId:RandomId::id","type":"random:index/randomId:RandomId",
		"diffs":["byteLength"]}}}`)
	if err := st.SaveEvents(ctx, pv.ID, []json.RawMessage{ev}, []int{1}); err != nil {
		t.Fatal(err)
	}
	if err := st.CompleteUpdate(ctx, pv, "succeeded", 0); err != nil {
		t.Fatal(err)
	}

	c, err := New(st, "acme", slog.New(slog.NewTextHandler(io.Discard, nil)), opts)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(c.Handler())
	t.Cleanup(srv.Close)
	return &fixture{srv: srv, st: st, console: c, dsn: dsn, blobs: blobs}
}

func client(t *testing.T) *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func get(t *testing.T, c *http.Client, u string) (int, string) {
	t.Helper()
	resp, err := c.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestConsole(t *testing.T) {
	srv, _ := setup(t)
	c := client(t)

	// Unauthenticated -> login redirect.
	if code, _ := get(t, c, srv.URL+"/acme/web/dev"); code != http.StatusSeeOther {
		t.Fatalf("unauthenticated: %d", code)
	}

	// Bad token.
	resp, _ := c.PostForm(srv.URL+"/login", url.Values{"token": {"nope"}})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad login: %d", resp.StatusCode)
	}

	// Open-redirect guard.
	resp, _ = c.PostForm(srv.URL+"/login", url.Values{"token": {"tok-alice"}, "next": {"//evil.example"}})
	if loc := resp.Header.Get("Location"); loc != "/" {
		t.Fatalf("next not sanitised: %q", loc)
	}

	pages := map[string][]string{
		"/":                             {"dev", "web"},
		"/acme":                         {"dev"},
		"/acme/web/dev":                 {"https://example.com", "[secret]"},
		"/acme/web/dev/resources":       {"pet", "random:index/randomPet:RandomPet", "happy-cat"},
		"/acme/web/dev/updates":         {"Import"},
		"/acme/web/dev/updates/1":       {"Import #1", "pet"},
		"/acme/web/dev/previews/prev-1": {"Preview", "id would be updated [diff: ~byteLength]"},
		"/acme/web/dev/resources?urn=" + url.QueryEscape("urn:pulumi:dev::web::random:index/randomPet:RandomPet::pet"): {
			"Outputs", "happy-cat", "Parent"},
	}
	for path, wants := range pages {
		code, body := get(t, c, srv.URL+path)
		if code != http.StatusOK {
			t.Errorf("%s: status %d", path, code)
			continue
		}
		for _, w := range wants {
			if !strings.Contains(body, w) && !strings.Contains(body, strings.ReplaceAll(w, "/", "&#47;")) {
				t.Errorf("%s: missing %q", path, w)
			}
		}
		if strings.Contains(body, "c2VjcmV0LWNpcGhlcnRleHQ=") {
			t.Errorf("%s: leaked ciphertext", path)
		}
	}

	// The stacks list groups stacks under their project.
	if _, body := get(t, c, srv.URL+"/acme"); !regexp.MustCompile(`(?s)<tr class="project">.*>web<.*<tr class="stack">.*href="/acme/web/dev"`).MatchString(body) {
		t.Error("stack dev not listed under project web")
	}

	// Stacks in orgs the user doesn't belong to are invisible.
	if code, _ := get(t, c, srv.URL+"/other/secret/prod"); code != http.StatusNotFound {
		t.Errorf("foreign org stack: %d", code)
	}
	if _, body := get(t, c, srv.URL+"/"); strings.Contains(body, "secret/prod") || strings.Contains(body, ">prod<") {
		t.Error("foreign org stack listed")
	}

	// Logout ends the session.
	resp, _ = c.PostForm(srv.URL+"/logout", nil)
	resp.Body.Close()
	if code, _ := get(t, c, srv.URL+"/acme"); code != http.StatusSeeOther {
		t.Errorf("after logout: %d", code)
	}
}

func TestLiveStream(t *testing.T) {
	srv, st := setup(t)
	ctx := context.Background()
	c := client(t)
	resp, err := c.PostForm(srv.URL+"/login", url.Values{"token": {"tok-alice"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	dev, _ := st.GetStack(ctx, "acme", "web", "dev")
	u := &store.Update{ID: "live-1", StackID: dev.ID, Kind: "update", Status: "not started", Program: []byte("{}")}
	if err := st.CreateUpdate(ctx, u); err != nil {
		t.Fatal(err)
	}
	version, _, _, err := st.StartUpdate(ctx, dev.ID, u.ID, nil, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	pre := json.RawMessage(`{"sequence":1,"timestamp":100,"resourcePreEvent":{"metadata":{"op":"create",
		"urn":"urn:pulumi:dev::web::random:index/randomPet:RandomPet::pet2","type":"random:index/randomPet:RandomPet",
		"new":{"parent":"urn:pulumi:dev::web::pulumi:pulumi:Stack::web-dev"}}}}`)
	if err := st.SaveEvents(ctx, u.ID, []json.RawMessage{pre}, []int{1}); err != nil {
		t.Fatal(err)
	}

	// The page itself is in live mode.
	_, body := get(t, c, fmt.Sprintf("%s/acme/web/dev/updates/%d", srv.URL, version))
	if !strings.Contains(body, `id="live"`) || !strings.Contains(body, "/live") {
		t.Fatal("running update page is not in live mode")
	}

	resp, err = c.Get(fmt.Sprintf("%s/acme/web/dev/updates/%d/live", srv.URL, version))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content-type %q", ct)
	}
	events := make(chan string, 64)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			events <- sc.Text()
		}
		close(events)
	}()
	waitFor := func(prefix, contains string) {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			select {
			case l, ok := <-events:
				if !ok {
					t.Fatalf("stream closed waiting for %q", prefix)
				}
				if strings.HasPrefix(l, prefix) && strings.Contains(l, contains) {
					return
				}
			case <-deadline:
				t.Fatalf("timed out waiting for %q %q", prefix, contains)
			}
		}
	}
	waitFor("event: step", "")
	waitFor("data: ", `"label":"creating"`)

	// New events arrive while the client is connected.
	done := json.RawMessage(`{"sequence":2,"timestamp":102,"resOutputsEvent":{"metadata":{"op":"create",
		"urn":"urn:pulumi:dev::web::random:index/randomPet:RandomPet::pet2","type":"random:index/randomPet:RandomPet"}}}`)
	if err := st.SaveEvents(ctx, u.ID, []json.RawMessage{done}, []int{2}); err != nil {
		t.Fatal(err)
	}
	waitFor("data: ", `"label":"created"`)

	full, _ := st.GetUpdate(ctx, dev.ID, u.ID)
	if err := st.CompleteUpdate(ctx, full, "succeeded", 3); err != nil {
		t.Fatal(err)
	}
	waitFor("event: done", "")
}

func TestTimelinesSayWhenTheirEventsHaveExpired(t *testing.T) {
	srv, st := setup(t)
	ctx := context.Background()
	c := client(t)
	if resp, err := c.PostForm(srv.URL+"/login", url.Values{"token": {"tok-alice"}}); err != nil {
		t.Fatal(err)
	} else {
		resp.Body.Close()
	}

	dev, _ := st.GetStack(ctx, "acme", "web", "dev")
	u := &store.Update{ID: "upd-1", StackID: dev.ID, Kind: "update", Status: "not started", Program: []byte("{}")}
	if err := st.CreateUpdate(ctx, u); err != nil {
		t.Fatal(err)
	}
	version, _, _, err := st.StartUpdate(ctx, dev.ID, u.ID, nil, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	ev := json.RawMessage(`{"sequence":1,"timestamp":100,"resOutputsEvent":{"metadata":{"op":"create",
		"urn":"urn:pulumi:dev::web::random:index/randomPet:RandomPet::pet2","type":"random:index/randomPet:RandomPet"}}}`)
	if err := st.SaveEvents(ctx, u.ID, []json.RawMessage{ev}, []int{1}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetResourceChanges(ctx, u.ID, json.RawMessage(`{"create":1}`)); err != nil {
		t.Fatal(err)
	}
	full, _ := st.GetUpdate(ctx, dev.ID, u.ID)
	if err := st.CompleteUpdate(ctx, full, "succeeded", 3); err != nil {
		t.Fatal(err)
	}
	page := fmt.Sprintf("%s/acme/web/dev/updates/%d", srv.URL, version)
	if _, body := get(t, c, page); !strings.Contains(body, "pet2 created") {
		t.Fatal("timeline missing before expiry")
	}

	// A year later, with previews kept 30 days and updates 180 days.
	later := time.Now().Add(365 * 24 * time.Hour)
	if err := st.Maintain(ctx, later, store.Retention{Previews: 30 * 24 * time.Hour, Operations: 180 * 24 * time.Hour}); err != nil {
		t.Fatal(err)
	}

	for _, p := range []string{page, srv.URL + "/acme/web/dev/previews/prev-1"} {
		code, body := get(t, c, p)
		if code != 200 {
			t.Fatalf("%s: %d", p, code)
		}
		if strings.Contains(body, "pet2 created") || strings.Contains(body, "would be updated") {
			t.Errorf("%s: still shows expired events", p)
		}
		if !strings.Contains(body, "timeline has expired") {
			t.Errorf("%s: doesn't say the timeline expired", p)
		}
	}
	if _, body := get(t, c, page); !strings.Contains(body, "1 created") {
		t.Error("change counts lost with the events")
	}
}

func TestRetentionKeepsRecentEvents(t *testing.T) {
	srv, st := setup(t)
	ctx := context.Background()
	c := client(t)
	if resp, err := c.PostForm(srv.URL+"/login", url.Values{"token": {"tok-alice"}}); err == nil {
		resp.Body.Close()
	}
	// Ten days on: the preview is well within a 30-day retention.
	if err := st.Maintain(ctx, time.Now().Add(10*24*time.Hour), store.Retention{Previews: 30 * 24 * time.Hour}); err != nil {
		t.Fatal(err)
	}
	if _, body := get(t, c, srv.URL+"/acme/web/dev/previews/prev-1"); !strings.Contains(body, "would be updated") {
		t.Fatal("recent preview events were deleted")
	}
}

// startRunningUpdate creates and starts an update on acme/web/dev and returns it with its version.
func startRunningUpdate(t *testing.T, st *store.Store, id string) (*store.Update, int) {
	t.Helper()
	ctx := context.Background()
	dev, _ := st.GetStack(ctx, "acme", "web", "dev")
	u := &store.Update{ID: id, StackID: dev.ID, Kind: "update", Status: "not started", Program: []byte("{}")}
	if err := st.CreateUpdate(ctx, u); err != nil {
		t.Fatal(err)
	}
	v, _, _, err := st.StartUpdate(ctx, dev.ID, u.ID, nil, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return u, v
}

// openStream signs in on srv and opens the live stream for update version v.
func openStream(t *testing.T, srv *httptest.Server, v int) (lines <-chan string, done <-chan struct{}) {
	t.Helper()
	c := client(t)
	resp, err := c.PostForm(srv.URL+"/login", url.Values{"token": {"tok-alice"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	resp, err = c.Get(fmt.Sprintf("%s/acme/web/dev/updates/%d/live", srv.URL, v))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	ch := make(chan string, 64)
	fin := make(chan struct{})
	go func() {
		defer close(fin)
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			ch <- sc.Text()
		}
	}()
	return ch, fin
}

func TestLiveStreamFollowsEventsWrittenThroughAnotherServer(t *testing.T) {
	a := setupFixture(t, Options{})
	// Server B only polls as a rare fallback, so prompt delivery must come from notifications.
	b := a.another(t, Options{LiveFallbackPoll: time.Minute})
	u, v := startRunningUpdate(t, a.st, "upd-x")
	lines, _ := openStream(t, b.srv, v)

	time.Sleep(300 * time.Millisecond) // let the stream settle on an empty update
	ev := json.RawMessage(`{"sequence":1,"timestamp":100,"resourcePreEvent":{"metadata":{"op":"create",
		"urn":"urn:pulumi:dev::web::random:index/randomPet:RandomPet::fromA","type":"random:index/randomPet:RandomPet"}}}`)
	if err := a.st.SaveEvents(context.Background(), u.ID, []json.RawMessage{ev}, []int{1}); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(3 * time.Second)
	for {
		select {
		case l := <-lines:
			if strings.Contains(l, "fromA") {
				return
			}
		case <-deadline:
			t.Fatal("event written through server A didn't reach server B's live stream within 3s")
		}
	}
}

func TestShutdownEndsOpenLiveStreams(t *testing.T) {
	f := setupFixture(t, Options{})
	_, v := startRunningUpdate(t, f.st, "upd-y")
	_, done := openStream(t, f.srv, v)
	time.Sleep(200 * time.Millisecond)
	f.console.Shutdown()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("live stream still open 3s after shutdown")
	}
}

func TestWarningBannerIsShownToAdminsOnly(t *testing.T) {
	f := setupFixture(t, Options{Warning: "The master key is in a local file"})
	if _, body := get(t, client(t), f.srv.URL+"/login"); strings.Contains(body, "master key is in a local file") {
		t.Error("banner shown before sign-in")
	}
	member := signIn(t, f, "tok-alice")
	if _, body := get(t, member, f.srv.URL+"/acme"); strings.Contains(body, "master key is in a local file") {
		t.Error("banner shown to a member, who can't act on it")
	}
	admin := signIn(t, f, f.addUser(t, "root", access.RoleAdmin))
	if _, body := get(t, admin, f.srv.URL+"/acme"); !strings.Contains(body, "master key is in a local file") {
		t.Error("banner missing for an admin")
	}
}
