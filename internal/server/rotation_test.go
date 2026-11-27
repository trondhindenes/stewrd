package server_test

import (
	"context"
	"testing"

	"github.com/pulumi/pulumi/sdk/v3/go/common/apitype"

	"stewrd/internal/access"
	"stewrd/internal/keys"
	"stewrd/internal/keys/keystest"
	"stewrd/internal/server"
)

func TestRotatingAStacksDataKeyKeepsOldSecretsReadable(t *testing.T) {
	e := newEnv(t)
	stack := e.stackIn("dev")
	old := e.encrypt(0, stack, "before rotation")

	var rotated server.RotateKeyResponse
	if code := e.call(0, "POST", stack+"/keys/rotate", tok(testToken), nil, &rotated); code != 200 || rotated.Version != 1 {
		t.Fatalf("rotate: %d %+v", code, rotated)
	}
	if pt, code := e.decrypt(0, stack, old); code != 200 || pt != "before rotation" {
		t.Fatalf("old secret after rotation (%d): %q", code, pt)
	}
	fresh := e.encrypt(0, stack, "after rotation")
	if fresh[0] != 2 || fresh[4] != 1 {
		t.Fatalf("new ciphertext should name key version 1, header % x", fresh[:5])
	}
	if pt, code := e.decrypt(0, stack, fresh); code != 200 || pt != "after rotation" {
		t.Fatalf("new secret (%d): %q", code, pt)
	}
	if a := e.lastAudit("keys.rotate-stack"); a.Target != "acme/web/dev" || a.Details["version"] != float64(1) {
		t.Fatalf("audit: %+v", a)
	}
}

func TestOnlyStackAdminsRotateKeys(t *testing.T) {
	e := newEnv(t)
	stack := e.stackIn("dev")
	e.setDefault(access.Write)
	writer := e.user("writer", access.RoleMember)
	if code := e.call(0, "POST", stack+"/keys/rotate", writer, nil, nil); code != 403 {
		t.Fatalf("writer rotates: %d, want 403", code)
	}
}

func TestKeyStatusAndRewrapAreForOrgAdmins(t *testing.T) {
	oldP, newP := keystest.NewFake("old"), keystest.NewFake("new")
	e := newEnv(t, envOpts{keyring: keys.NewKeyring(oldP)})
	stack := e.stackIn("dev")
	e.call(0, "POST", stack+"/keys/rotate", tok(testToken), nil, nil) // two key versions, both "old"
	e.addServer(envOpts{keyring: keys.NewKeyring(newP, oldP)})

	member := e.user("bob", access.RoleMember)
	if code := e.call(1, "GET", "/api/orgs/acme/keys", member, nil, nil); code != 403 {
		t.Fatalf("member reads key status: %d", code)
	}
	var status server.KeyStatus
	e.call(1, "GET", "/api/orgs/acme/keys", tok(testToken), nil, &status)
	if status.Active != "new" || status.Providers["old"] != 2 || status.Providers["new"] != 0 {
		t.Fatalf("status before rewrap: %+v", status)
	}
	var res server.RewrapResponse
	if code := e.call(1, "POST", "/api/orgs/acme/keys/rewrap", tok(testToken), server.RewrapRequest{}, &res); code != 200 || res.Moved != 2 {
		t.Fatalf("rewrap: %d %+v", code, res)
	}
	var after server.KeyStatus // fresh: decoding into the old value would merge the maps
	e.call(1, "GET", "/api/orgs/acme/keys", tok(testToken), nil, &after)
	if after.Providers["old"] != 0 || after.Providers["new"] != 2 {
		t.Fatalf("status after rewrap: %+v", after)
	}
	if a := e.lastAudit("keys.rewrap"); a.Details["moved"] != float64(2) {
		t.Fatalf("audit: %+v", a)
	}
}

func TestRewrapAllResumesAfterAnInterruption(t *testing.T) {
	ctx := context.Background()
	kms := keystest.NewFake("kms")
	e := newEnv(t, envOpts{keyring: keys.NewKeyring(kms)})
	for _, s := range []string{"a", "b", "c", "d"} {
		e.stackIn(s)
	}
	kr := keys.NewKeyring(kms)
	st := e.openStore()

	// The key service fails part-way through a rewrap of every key (e.g. after a KMS key rotation).
	kms.FailAfter(4) // unwrap+wrap per key: two keys get through
	moved, err := server.RewrapDataKeys(ctx, st, kr, nil, server.RewrapOptions{All: true})
	if err == nil || moved != 2 {
		t.Fatalf("interrupted run: moved %d, err %v", moved, err)
	}
	kms.FailAfter(0)
	again, err := server.RewrapDataKeys(ctx, st, kr, nil, server.RewrapOptions{All: true})
	if err != nil || again != 2 {
		t.Fatalf("resumed run: moved %d (want the remaining 2), err %v", again, err)
	}
	// Finished: a new run starts over.
	if n, _ := server.RewrapDataKeys(ctx, st, kr, nil, server.RewrapOptions{All: true}); n != 4 {
		t.Fatalf("fresh run after completion: moved %d, want 4", n)
	}
	// Secrets still work.
	ct := e.encrypt(0, "/api/stacks/acme/web/a", "x")
	if pt, code := e.decrypt(0, "/api/stacks/acme/web/a", ct); code != 200 || pt != "x" {
		t.Fatalf("after rewraps (%d): %q", code, pt)
	}
	_ = apitype.EncryptValueRequest{}
}
