// Package testdb gives each test its own empty Postgres database.
//
// Tests need a Postgres server reachable at STEWRD_TEST_DATABASE_URL (a connection URL with
// permission to create databases). `make test` starts one with Docker Compose and sets it.
package testdb

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"net/url"
	"os"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

const envVar = "STEWRD_TEST_DATABASE_URL"

// New creates a fresh database for the test, drops it when the test ends, and returns its URL.
func New(t testing.TB) string {
	t.Helper()
	admin := os.Getenv(envVar)
	if admin == "" {
		t.Fatalf("%s is not set. Run the tests with `make test`, or start Postgres with "+
			"`docker compose up -d postgres` and set %s=postgres://stewrd:stewrd@127.0.0.1:55432/stewrd?sslmode=disable",
			envVar, envVar)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	db, err := sql.Open("pgx", admin)
	if err != nil {
		t.Fatalf("opening %s: %v", envVar, err)
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	name := "stewrd_test_" + hex.EncodeToString(b)
	if _, err := db.ExecContext(ctx, `CREATE DATABASE `+name); err != nil {
		db.Close()
		t.Fatalf("creating test database: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = db.ExecContext(ctx, `DROP DATABASE IF EXISTS `+name+` WITH (FORCE)`)
		db.Close()
	})

	u, err := url.Parse(admin)
	if err != nil {
		t.Fatalf("parsing %s: %v", envVar, err)
	}
	u.Path = "/" + name
	return u.String()
}
