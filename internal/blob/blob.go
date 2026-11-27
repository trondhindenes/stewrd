// Package blob stores checkpoint contents in object storage.
//
// Implementations are chosen by URL:
//
//	gs://bucket/optional/prefix/   Google Cloud Storage (honours STORAGE_EMULATOR_HOST)
//	file:///absolute/path          a local directory (single machine only)
package blob

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// ErrNotFound is returned by Get for a key that doesn't exist.
var ErrNotFound = errors.New("blob not found")

// Store is a flat key/value object store. Keys use "/" as a separator.
type Store interface {
	Put(ctx context.Context, key string, data []byte) error
	Get(ctx context.Context, key string) ([]byte, error)
	Delete(ctx context.Context, key string) error
	List(ctx context.Context, prefix string) ([]string, error)
}

// Open returns the Store for rawURL.
// Every call is traced and counted (see package obs).
func Open(ctx context.Context, rawURL string) (Store, error) {
	s, err := open(ctx, rawURL)
	if err != nil {
		return nil, err
	}
	return traced{s}, nil
}

func open(ctx context.Context, rawURL string) (Store, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("parsing blob store URL: %w", err)
	}
	switch u.Scheme {
	case "gs":
		if u.Host == "" {
			return nil, errors.New("gs:// URL needs a bucket, e.g. gs://my-bucket/stewrd/")
		}
		return openGCS(ctx, u.Host, strings.TrimPrefix(u.Path, "/"))
	case "file":
		if u.Path == "" {
			return nil, errors.New("file:// URL needs an absolute path, e.g. file:///var/lib/stewrd/checkpoints")
		}
		return openDir(u.Path)
	default:
		return nil, fmt.Errorf("unsupported blob store URL %q (want gs:// or file://)", rawURL)
	}
}
