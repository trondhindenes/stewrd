package blob

import (
	"context"

	"go.opentelemetry.io/otel/attribute"

	"stewrd/internal/obs"
)

// traced adds a span and a metric to every call of a Store.
type traced struct{ s Store }

func (t traced) do(ctx context.Context, op, key string, f func(context.Context) error) error {
	ctx, span := obs.Span(ctx, "blob."+op, attribute.String("blob.key", key))
	err := f(ctx)
	obs.BlobCalls.WithLabelValues(op, span.End(err)).Inc()
	return err
}

func (t traced) Put(ctx context.Context, key string, data []byte) error {
	return t.do(ctx, "put", key, func(ctx context.Context) error { return t.s.Put(ctx, key, data) })
}

func (t traced) Get(ctx context.Context, key string) (b []byte, err error) {
	err = t.do(ctx, "get", key, func(ctx context.Context) error { b, err = t.s.Get(ctx, key); return err })
	return b, err
}

func (t traced) Delete(ctx context.Context, key string) error {
	return t.do(ctx, "delete", key, func(ctx context.Context) error { return t.s.Delete(ctx, key) })
}

func (t traced) List(ctx context.Context, prefix string) (keys []string, err error) {
	err = t.do(ctx, "list", prefix, func(ctx context.Context) error { keys, err = t.s.List(ctx, prefix); return err })
	return keys, err
}
