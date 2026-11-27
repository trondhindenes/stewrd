package blob_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"sort"
	"testing"

	"stewrd/internal/blob"
)

// Every Store implementation must pass this contract.
func runContract(t *testing.T, s blob.Store) {
	ctx := context.Background()

	t.Run("a stored object reads back byte for byte", func(t *testing.T) {
		want := []byte(`{"version":3,"deployment":{"resources":[]}}` + "\n")
		if err := s.Put(ctx, "stacks/a/1.json", want); err != nil {
			t.Fatal(err)
		}
		got, err := s.Get(ctx, "stacks/a/1.json")
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("a missing object is ErrNotFound", func(t *testing.T) {
		if _, err := s.Get(ctx, "stacks/nope/1.json"); !errors.Is(err, blob.ErrNotFound) {
			t.Fatalf("got %v, want ErrNotFound", err)
		}
	})

	t.Run("list returns keys under a prefix", func(t *testing.T) {
		for _, k := range []string{"stacks/b/1.json", "stacks/b/2.json", "stacks/c/1.json"} {
			if err := s.Put(ctx, k, []byte("x")); err != nil {
				t.Fatal(err)
			}
		}
		keys, err := s.List(ctx, "stacks/b/")
		if err != nil {
			t.Fatal(err)
		}
		sort.Strings(keys)
		if len(keys) != 2 || keys[0] != "stacks/b/1.json" || keys[1] != "stacks/b/2.json" {
			t.Fatalf("got %v", keys)
		}
	})

	t.Run("delete removes an object and tolerates missing ones", func(t *testing.T) {
		if err := s.Put(ctx, "stacks/d/1.json", []byte("x")); err != nil {
			t.Fatal(err)
		}
		if err := s.Delete(ctx, "stacks/d/1.json"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Get(ctx, "stacks/d/1.json"); !errors.Is(err, blob.ErrNotFound) {
			t.Fatalf("after delete: got %v, want ErrNotFound", err)
		}
		if err := s.Delete(ctx, "stacks/d/1.json"); err != nil {
			t.Fatalf("deleting a missing object: %v", err)
		}
	})
}

func TestDirectoryStore(t *testing.T) {
	s, err := blob.Open(context.Background(), "file://"+t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runContract(t, s)
}

func TestGCSStore(t *testing.T) {
	if os.Getenv("STORAGE_EMULATOR_HOST") == "" {
		t.Fatal("STORAGE_EMULATOR_HOST is not set. Run the tests with `make test`, which starts the GCS stand-in.")
	}
	ctx := context.Background()
	bucket := "stewrd-test"
	if err := blob.CreateBucketForTesting(ctx, bucket); err != nil {
		t.Fatal(err)
	}
	s, err := blob.Open(ctx, "gs://"+bucket+"/"+t.Name()+"/")
	if err != nil {
		t.Fatal(err)
	}
	runContract(t, s)
}
