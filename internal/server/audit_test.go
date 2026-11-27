package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/pulumi/pulumi/sdk/v3/go/common/apitype"

	"stewrd/internal/access"
	"stewrd/internal/keys"
	"stewrd/internal/server"
	"stewrd/internal/store"
)

func (e *env) audit(f store.AuditFilter) []store.AuditEntry {
	e.t.Helper()
	entries, err := e.openStore().ListAudit(context.Background(), f)
	if err != nil {
		e.t.Fatal(err)
	}
	return entries
}

// lastAudit returns the newest entry with the given action, failing if there is none.
func (e *env) lastAudit(action string) store.AuditEntry {
	e.t.Helper()
	entries := e.audit(store.AuditFilter{Action: action, Limit: 1})
	if len(entries) == 0 {
		e.t.Fatalf("no audit entry for %s", action)
	}
	return entries[0]
}

func TestWriteOperationsAreAudited(t *testing.T) {
	e := newEnv(t)
	stack := e.stackIn("dev")
	if code := e.call(0, "PATCH", stack+"/tags", tok(testToken), map[string]string{"team": "a"}, nil); code != 204 {
		t.Fatalf("tags: %d", code)
	}
	if code := e.call(0, "DELETE", stack, tok(testToken), nil, nil); code != 204 {
		t.Fatalf("delete: %d", code)
	}

	created := e.lastAudit("stack.create")
	if created.Actor != "alice" || created.ActorKind != "user" || created.Target != "acme/web/dev" || created.Result != "ok" {
		t.Fatalf("stack.create entry: %+v", created)
	}
	if created.IP == "" || created.TokenID == "" || created.Time == 0 {
		t.Fatalf("entry lacks IP, token or time: %+v", created)
	}
	e.lastAudit("stack.tags")
	if d := e.lastAudit("stack.delete"); d.Target != "acme/web/dev" {
		t.Fatalf("stack.delete entry: %+v", d)
	}
}

func TestDecryptionsAreAudited(t *testing.T) {
	e := newEnv(t)
	stack := e.stackIn("dev")
	ct := e.encrypt(0, stack, "hunter2")
	e.setDefault(access.Read)
	reader := e.user("reader", access.RoleMember)
	e.call(0, "POST", stack+"/decrypt", reader, apitype.DecryptValueRequest{Ciphertext: ct}, nil)
	e.call(0, "POST", stack+"/batch-decrypt", reader, apitype.BatchDecryptRequest{Ciphertexts: [][]byte{ct, ct}}, nil)

	single := e.lastAudit("secrets.decrypt")
	if single.Actor != "reader" || single.Target != "acme/web/dev" || single.Details["values"] != float64(1) {
		t.Fatalf("decrypt entry: %+v", single)
	}
	if batch := e.lastAudit("secrets.batch-decrypt"); batch.Details["values"] != float64(2) {
		t.Fatalf("batch-decrypt entry: %+v", batch)
	}
}

func TestDeniedRequestsAreAudited(t *testing.T) {
	e := newEnv(t)
	stack := e.stackIn("dev")
	e.setDefault(access.Read)
	reader := e.user("reader", access.RoleMember)
	e.call(0, "DELETE", stack, reader, nil, nil)
	if d := e.lastAudit("stack.delete"); d.Actor != "reader" || d.Result != "denied" {
		t.Fatalf("denied delete entry: %+v", d)
	}
}

func TestOperationsAreAuditedFromStartToCompletion(t *testing.T) {
	e := newEnv(t)
	stack := e.stackIn("dev")
	id, lease := e.startUpdate(stack)
	e.complete(stack, id, lease)

	start := e.lastAudit("operation.start")
	if start.Actor != "alice" || start.Details["kind"] != "update" || start.Details["operation"] != id {
		t.Fatalf("start entry: %+v", start)
	}
	// Completion arrives with only the lease token, but is still attributed to whoever started it.
	done := e.lastAudit("operation.complete")
	if done.Actor != "alice" || done.Details["status"] != "succeeded" || done.Details["operation"] != id {
		t.Fatalf("complete entry: %+v", done)
	}
}

func TestTokenChangesAreAuditedAndOrgTokensActAsTheOrg(t *testing.T) {
	e := newEnv(t)
	stack := e.stackIn("dev")
	ot, _ := e.newToken(0, "/api/orgs/acme/tokens", tok(testToken), server.CreateTokenRequest{Name: "ci", Level: "write"})
	if c := e.lastAudit("token.create"); c.Actor != "alice" || c.Details["kind"] != "org" {
		t.Fatalf("token.create entry: %+v", c)
	}
	e.call(0, "PATCH", stack+"/tags", tok(ot.TokenValue), map[string]string{"x": "y"}, nil)
	if tg := e.lastAudit("stack.tags"); tg.ActorKind != "org" || tg.Actor != "acme" {
		t.Fatalf("org token's change is attributed to %s %s, want the org", tg.ActorKind, tg.Actor)
	}
	e.call(0, "DELETE", "/api/orgs/acme/tokens/"+ot.ID, tok(testToken), nil, nil)
	e.lastAudit("token.revoke")
}

// syncBuffer is a goroutine-safe buffer for the audit stream.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func TestAuditEntriesAreStreamedAsJSONLines(t *testing.T) {
	e := newEnv(t)
	var sink syncBuffer
	local, _ := keys.LoadLocal("", e.master)
	srv := server.New(server.Config{Org: "acme", AuditStream: &sink}, e.openStore(), keys.NewKeyring(local),
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	hs := httptest.NewServer(srv.Handler(nil))
	defer hs.Close()
	e.srvs = append(e.srvs, hs)
	e.call(len(e.srvs)-1, "POST", "/api/stacks/acme/web", tok(testToken), apitype.CreateStackRequest{StackName: "streamed"}, nil)

	lines := strings.Split(strings.TrimSpace(sink.String()), "\n")
	var entry map[string]any
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &entry); err != nil {
		t.Fatalf("stream line isn't JSON: %q", sink.String())
	}
	if entry["action"] != "stack.create" || entry["target"] != "acme/web/streamed" || entry["actor"] != "alice" {
		t.Fatalf("streamed entry: %v", entry)
	}
}
