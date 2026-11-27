package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestLockAndStaleLeaseTakeover(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	st := &Stack{ID: NewID(), Org: "o", Project: "p", Name: "s", DEK: []byte{1}}
	if err := s.CreateStack(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	newUpdate := func() string {
		u := &Update{ID: NewID(), StackID: st.ID, Kind: "update", Status: "not started", Program: []byte("{}")}
		if err := s.CreateUpdate(ctx, u); err != nil {
			t.Fatal(err)
		}
		return u.ID
	}

	first := newUpdate()
	v, _, _, err := s.StartUpdate(ctx, st.ID, first, nil, -time.Second) // already-expired lease
	if err != nil || v != 1 {
		t.Fatalf("start first: v=%d err=%v", v, err)
	}

	// A live lease blocks others...
	second := newUpdate()
	if _, _, _, err := s.StartUpdate(ctx, st.ID, second, nil, time.Minute); err != nil {
		t.Fatalf("stale lease should be taken over: %v", err)
	}
	third := newUpdate()
	if _, _, _, err := s.StartUpdate(ctx, st.ID, third, nil, time.Minute); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected conflict with live lease, got %v", err)
	}
	// ...and the stale holder was marked failed.
	u, _ := s.GetUpdate(ctx, st.ID, first)
	if u.Status != "failed" {
		t.Fatalf("stale update status = %s", u.Status)
	}

	u2, _ := s.GetUpdate(ctx, st.ID, second)
	if err := s.CompleteUpdate(ctx, u2, "succeeded", 0); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetStack(ctx, "o", "p", "s")
	if got.ActiveUpdate != "" || got.Version != 1 {
		t.Fatalf("after complete: active=%q version=%d", got.ActiveUpdate, got.Version)
	}
}
