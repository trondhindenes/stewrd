// Command stewrd runs a minimal self-hosted Pulumi Cloud-compatible backend.
//
//	stewrd serve                      # run the server
//	stewrd token create [-user U] [-name N]
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"stewrd/internal/console"
	"stewrd/internal/keys"
	"stewrd/internal/server"
	"stewrd/internal/store"
)

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	cmd := "serve"
	if len(args) > 0 {
		cmd, args = args[0], args[1:]
	}
	switch cmd {
	case "serve":
		return serve(args)
	case "token":
		return token(args)
	default:
		return fmt.Errorf("unknown command %q (want serve | token create)", cmd)
	}
}

// openStore connects to Postgres. The URL comes from -database / STEWRD_DATABASE_URL.
func openStore(dsn string) (*store.Store, error) {
	if dsn == "" {
		return nil, errors.New("no database configured: set STEWRD_DATABASE_URL (or -database) to a Postgres URL")
	}
	return store.Open(context.Background(), dsn)
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := fs.String("addr", env("STEWRD_ADDR", ":"+env("PORT", "8080")), "listen address")
	dataDir := fs.String("data", env("STEWRD_DATA_DIR", "./data"), "data directory (master key file)")
	dbURL := fs.String("database", env("STEWRD_DATABASE_URL", ""), "Postgres connection URL")
	user := fs.String("user", env("STEWRD_USER", "admin"), "login for the bootstrap token")
	orgs := fs.String("orgs", env("STEWRD_ORGS", ""), "comma-separated orgs every user belongs to")
	defaultOrg := fs.String("default-org", env("STEWRD_DEFAULT_ORG", ""), "default org (defaults to user login)")
	noConsole := fs.Bool("no-console", os.Getenv("STEWRD_NO_CONSOLE") != "", "disable the web console")
	_ = fs.Parse(args)

	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	st, err := openStore(*dbURL)
	if err != nil {
		return err
	}
	defer st.Close()

	if err := os.MkdirAll(*dataDir, 0o700); err != nil {
		return err
	}
	kr, err := keys.LoadMaster(os.Getenv("STEWRD_MASTER_KEY"), *dataDir)
	if err != nil {
		return err
	}

	ctx := context.Background()
	if tok := os.Getenv("STEWRD_BOOTSTRAP_TOKEN"); tok != "" {
		if err := st.AddToken(ctx, *user, "bootstrap", tok); err != nil {
			return err
		}
	} else if n, err := st.CountTokens(ctx); err != nil {
		return err
	} else if n == 0 {
		tok, err := st.CreateToken(ctx, *user, "bootstrap")
		if err != nil {
			return err
		}
		log.Info("created bootstrap access token (shown once)", "user", *user, "token", tok)
	}

	var orgList []string
	for _, o := range strings.Split(*orgs, ",") {
		if o = strings.TrimSpace(o); o != "" {
			orgList = append(orgList, o)
		}
	}
	srv := server.New(server.Config{Orgs: orgList, DefaultOrg: *defaultOrg}, st, kr, log)
	var consoleHandler http.Handler
	if !*noConsole {
		con, err := console.New(st, srv.OrgsFor, log)
		if err != nil {
			return err
		}
		consoleHandler = con.Handler()
	}

	hs := &http.Server{Addr: *addr, Handler: srv.Handler(consoleHandler), ReadHeaderTimeout: 10 * time.Second}
	errCh := make(chan error, 1)
	go func() { errCh <- hs.ListenAndServe() }()
	log.Info("listening", "addr", *addr, "data", *dataDir)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	select {
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-sig:
		log.Info("shutting down")
		sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		return hs.Shutdown(sctx)
	}
	return nil
}

func token(args []string) error {
	if len(args) == 0 || args[0] != "create" {
		return errors.New("usage: stewrd token create [-user U] [-name N]")
	}
	fs := flag.NewFlagSet("token create", flag.ExitOnError)
	dbURL := fs.String("database", env("STEWRD_DATABASE_URL", ""), "Postgres connection URL")
	user := fs.String("user", env("STEWRD_USER", "admin"), "user login the token belongs to")
	name := fs.String("name", "cli", "token name")
	_ = fs.Parse(args[1:])

	st, err := openStore(*dbURL)
	if err != nil {
		return err
	}
	defer st.Close()
	tok, err := st.CreateToken(context.Background(), *user, *name)
	if err != nil {
		return err
	}
	fmt.Println(tok)
	return nil
}
