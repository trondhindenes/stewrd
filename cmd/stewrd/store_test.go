package main

import (
	"io"
	"log/slog"
	"strings"
	"testing"
)

func TestServerRefusesToStartWithoutACheckpointStore(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	_, err := openStore(storeConfig{dsn: "postgres://stewrd@127.0.0.1:1/none", dataDir: t.TempDir()}, log)
	if err == nil || !strings.Contains(err.Error(), "STEWRD_CHECKPOINT_STORE") {
		t.Fatalf("openStore without a checkpoint store: %v, want an error naming STEWRD_CHECKPOINT_STORE", err)
	}
}
