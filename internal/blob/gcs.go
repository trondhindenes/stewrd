package blob

import (
	"context"
	"errors"
	"io"
	"os"

	"cloud.google.com/go/storage"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
)

// gcsStore keeps objects in a Google Cloud Storage bucket under an optional prefix. It
// authenticates with Application Default Credentials (Workload Identity on GKE), or talks to an
// emulator when STORAGE_EMULATOR_HOST is set.
type gcsStore struct {
	bucket *storage.BucketHandle
	prefix string
}

func gcsClient(ctx context.Context) (*storage.Client, error) {
	if os.Getenv("STORAGE_EMULATOR_HOST") != "" {
		return storage.NewClient(ctx, option.WithoutAuthentication())
	}
	return storage.NewClient(ctx)
}

func openGCS(ctx context.Context, bucket, prefix string) (Store, error) {
	c, err := gcsClient(ctx)
	if err != nil {
		return nil, err
	}
	return &gcsStore{bucket: c.Bucket(bucket), prefix: prefix}, nil
}

func (g *gcsStore) Put(ctx context.Context, key string, data []byte) error {
	w := g.bucket.Object(g.prefix + key).NewWriter(ctx)
	w.ContentType = "application/json"
	if _, err := w.Write(data); err != nil {
		w.Close()
		return err
	}
	return w.Close()
}

func (g *gcsStore) Get(ctx context.Context, key string) ([]byte, error) {
	r, err := g.bucket.Object(g.prefix + key).NewReader(ctx)
	if errors.Is(err, storage.ErrObjectNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}

func (g *gcsStore) Delete(ctx context.Context, key string) error {
	err := g.bucket.Object(g.prefix + key).Delete(ctx)
	if errors.Is(err, storage.ErrObjectNotExist) {
		return nil
	}
	return err
}

func (g *gcsStore) List(ctx context.Context, prefix string) ([]string, error) {
	it := g.bucket.Objects(ctx, &storage.Query{Prefix: g.prefix + prefix})
	var keys []string
	for {
		a, err := it.Next()
		if errors.Is(err, iterator.Done) {
			return keys, nil
		}
		if err != nil {
			return nil, err
		}
		keys = append(keys, a.Name[len(g.prefix):])
	}
}

// CreateBucketForTesting creates a bucket in the GCS emulator, ignoring "already exists". It
// refuses to run against real GCS.
func CreateBucketForTesting(ctx context.Context, bucket string) error {
	if os.Getenv("STORAGE_EMULATOR_HOST") == "" {
		return errors.New("CreateBucketForTesting only runs against the emulator (STORAGE_EMULATOR_HOST)")
	}
	c, err := gcsClient(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	err = c.Bucket(bucket).Create(ctx, "test-project", nil)
	if err != nil && !isConflict(err) {
		return err
	}
	return nil
}

func isConflict(err error) bool {
	var ge *googleapi.Error
	return errors.As(err, &ge) && ge.Code == 409
}
