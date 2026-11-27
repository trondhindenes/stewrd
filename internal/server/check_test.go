package server_test

import (
	"context"
	"testing"

	"stewrd/internal/store"
)

func (e *env) completedUpdate(stack, marker string) {
	e.t.Helper()
	id, lease := e.startUpdate(stack)
	e.checkpoint(stack, id, lease, marker)
	e.complete(stack, id, lease)
}

func TestCheckFindsMissingCorruptAndOrphanedCheckpoints(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	web := e.stackIn("dev")
	e.completedUpdate(web, "one")
	e.completedUpdate(web, "two")
	st := e.openStore()

	clean, err := st.Check(ctx, store.CheckOptions{Verify: true})
	if err != nil {
		t.Fatal(err)
	}
	if clean.Checked != 2 || len(clean.Missing)+len(clean.Corrupt)+len(clean.Orphaned) != 0 {
		t.Fatalf("a healthy installation: %+v", clean)
	}

	// Damage the checkpoint store behind stewrd's back, as a bad restore would.
	objs := e.objects()
	if len(objs) != 2 {
		t.Fatalf("objects: %v", objs)
	}
	if err := e.blobs.Delete(ctx, objs[0]); err != nil {
		t.Fatal(err)
	}
	if err := e.blobs.Put(ctx, objs[1], []byte(`{"tampered":true}`)); err != nil {
		t.Fatal(err)
	}
	if err := e.blobs.Put(ctx, "stacks/gone/1-0123456789abcdef.json", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}

	rep, err := st.Check(ctx, store.CheckOptions{Verify: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Missing) != 1 || rep.Missing[0].Stack != "acme/web/dev" || rep.Missing[0].Key != objs[0] {
		t.Errorf("missing: %+v", rep.Missing)
	}
	if len(rep.Corrupt) != 1 || rep.Corrupt[0].Key != objs[1] {
		t.Errorf("corrupt: %+v", rep.Corrupt)
	}
	if len(rep.Orphaned) != 1 || rep.Orphaned[0] != "stacks/gone/1-0123456789abcdef.json" {
		t.Errorf("orphaned: %+v", rep.Orphaned)
	}
	if !rep.Problems() {
		t.Error("the report doesn't count as a problem")
	}

	// Without Verify, contents aren't read, so the tampered object isn't noticed.
	quick, _ := st.Check(ctx, store.CheckOptions{})
	if len(quick.Corrupt) != 0 || len(quick.Missing) != 1 {
		t.Errorf("quick check: %+v", quick)
	}
}
