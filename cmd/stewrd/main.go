// Command stewrd runs a minimal self-hosted Pulumi Cloud-compatible backend.
//
//	stewrd serve                      # run the server
//	stewrd token create [-user U] [-name N]
package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"stewrd/internal/access"
	"stewrd/internal/blob"
	"stewrd/internal/console"
	"stewrd/internal/keys"
	"stewrd/internal/server"
	"stewrd/internal/store"
)

func envInt(key string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(key)); err == nil {
		return v
	}
	return def
}

func envFloat(key string, def float64) float64 {
	if v, err := strconv.ParseFloat(os.Getenv(key), 64); err == nil {
		return v
	}
	return def
}

// version is set at build time (-ldflags "-X main.version=...").
var version = "dev"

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
	case "keys":
		return keysCmd(args)
	case "users":
		return usersCmd(args)
	case "check":
		return checkCmd(args)
	case "version":
		fmt.Println(version)
		return nil
	default:
		return fmt.Errorf("unknown command %q (want serve | token create | users set | keys | check | version)", cmd)
	}
}

type storeConfig struct {
	dsn          string // Postgres URL
	checkpoints  string // blob store URL: gs:// or file:// (required)
	dataDir      string
	keepVersions int
}

func (c *storeConfig) flags(fs *flag.FlagSet) {
	fs.StringVar(&c.dsn, "database", env("STEWRD_DATABASE_URL", ""), "Postgres connection URL")
	fs.StringVar(&c.checkpoints, "checkpoints", env("STEWRD_CHECKPOINT_STORE", ""),
		"where checkpoint contents are stored (required): gs://bucket/prefix/ or file:///path (one server only)")
	fs.StringVar(&c.dataDir, "data", env("STEWRD_DATA_DIR", "./data"), "data directory (local master key file, bootstrap token)")
	keep, _ := strconv.Atoi(env("STEWRD_KEEP_VERSIONS", "0"))
	fs.IntVar(&c.keepVersions, "keep-versions", keep, "keep checkpoints for this many newest versions per stack (0 = all)")
}

// openStore connects to Postgres and the checkpoint blob store.
func openStore(c storeConfig, log *slog.Logger) (*store.Store, error) {
	if c.dsn == "" {
		return nil, errors.New("no database configured: set STEWRD_DATABASE_URL (or -database) to a Postgres URL")
	}
	if c.checkpoints == "" {
		return nil, errors.New("no checkpoint store configured: set STEWRD_CHECKPOINT_STORE (or -checkpoints) " +
			"to gs://bucket/prefix/, or to file:///path for a single server")
	}
	if strings.HasPrefix(c.checkpoints, "file://") {
		log.Warn("checkpoints are stored in a local directory; only one stewrd server can use it",
			"store", c.checkpoints)
	}
	ctx := context.Background()
	blobs, err := blob.Open(ctx, c.checkpoints)
	if err != nil {
		return nil, err
	}
	return store.Open(ctx, c.dsn, store.Options{Blobs: blobs, KeepVersions: c.keepVersions, Log: log})
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := fs.String("addr", env("STEWRD_ADDR", ":"+env("PORT", "8080")), "listen address")
	var sc storeConfig
	sc.flags(fs)
	dataDir := &sc.dataDir
	user := fs.String("user", env("STEWRD_USER", "admin"), "login of the first admin (gets the bootstrap token)")
	org := fs.String("org", env("STEWRD_ORG", "default"), "the installation's org: the first part of every stack name")
	noConsole := fs.Bool("no-console", os.Getenv("STEWRD_NO_CONSOLE") != "", "disable the web console")
	drainDelay := fs.Duration("drain-delay", envDuration("STEWRD_DRAIN_DELAY", 5*time.Second),
		"on shutdown, how long /readyz fails before the server stops accepting connections")
	shutdownTimeout := fs.Duration("shutdown-timeout", envDuration("STEWRD_SHUTDOWN_TIMEOUT", 30*time.Second),
		"on shutdown, after the drain delay, how long in-flight requests may take to finish")
	previewRetention := fs.String("preview-event-retention", env("STEWRD_PREVIEW_EVENT_RETENTION", "30d"),
		"how long previews' step-by-step events are kept (e.g. 30d, 72h; 0 = forever)")
	operationRetention := fs.String("operation-event-retention", env("STEWRD_OPERATION_EVENT_RETENTION", "0"),
		"how long the step-by-step events of every other operation are kept (0 = forever)")
	auditRetention := fs.String("audit-retention", env("STEWRD_AUDIT_RETENTION", "0"),
		"how long audit log entries are kept (e.g. 400d; 0 = forever)")
	publicURL := fs.String("public-url", env("STEWRD_PUBLIC_URL", ""),
		"the console's external URL, e.g. https://pulumi.example.com (SSO callback, secure cookies)")
	sessionTTL := fs.Duration("session-ttl", envDuration("STEWRD_SESSION_TTL", 8*time.Hour), "console session lifetime")
	tokenLogin := fs.Bool("console-token-login", env("STEWRD_CONSOLE_TOKEN_LOGIN", "true") != "false",
		"allow signing in to the console with an access token (turn off when SSO is set up)")
	noCaps := fs.Bool("disable-capabilities", os.Getenv("STEWRD_DISABLE_CAPABILITIES") == "true",
		"don't offer delta checkpoints or batch encryption to the CLI")
	deltaCutoff := fs.Int("delta-cutoff-bytes", envInt("STEWRD_DELTA_CUTOFF_BYTES", 65536),
		"the CLI sends checkpoint deltas only for states at least this large")
	auditStdout := fs.Bool("audit-stdout", os.Getenv("STEWRD_AUDIT_STDOUT") == "true",
		"also write every audit entry to stdout as a JSON line (for a log collector or SIEM)")
	keyCacheTTL := fs.Duration("key-cache-ttl", envDuration("STEWRD_KEY_CACHE_TTL", time.Hour),
		"how long an unwrapped data key is used before the key provider is asked again")
	keyCacheMaxStale := fs.Duration("key-cache-max-stale", envDuration("STEWRD_KEY_CACHE_MAX_STALE", 24*time.Hour),
		"while the key provider is unreachable, how much longer an expired data key may still be used")
	logFormat := fs.String("log-format", env("STEWRD_LOG_FORMAT", "json"), "log format: json or text")
	logLevel := fs.String("log-level", env("STEWRD_LOG_LEVEL", "info"), "log level: debug, info, warn or error")
	metricsAddr := fs.String("metrics-addr", env("STEWRD_METRICS_ADDR", ""),
		"serve Prometheus metrics at /metrics on this address, e.g. :9090 (empty: off)")
	tlsCert := fs.String("tls-cert", env("STEWRD_TLS_CERT", ""), "serve HTTPS with this certificate file (PEM)")
	tlsKey := fs.String("tls-key", env("STEWRD_TLS_KEY", ""), "the certificate's private key file (PEM)")
	trustedProxies := fs.String("trusted-proxies", env("STEWRD_TRUSTED_PROXIES", ""),
		"comma-separated CIDRs of reverse proxies whose X-Forwarded-For/-Proto headers are trusted")
	tokenRate := fs.Float64("rate-limit-token", envFloat("STEWRD_RATE_LIMIT_TOKEN", 100),
		"requests per second per access token (0: no limit)")
	tokenBurst := fs.Int("rate-limit-token-burst", envInt("STEWRD_RATE_LIMIT_TOKEN_BURST", 300), "burst for the per-token limit")
	ipRate := fs.Float64("rate-limit-ip", envFloat("STEWRD_RATE_LIMIT_IP", 200), "requests per second per client IP (0: no limit)")
	ipBurst := fs.Int("rate-limit-ip-burst", envInt("STEWRD_RATE_LIMIT_IP_BURST", 400), "burst for the per-IP limit")
	signInRate := fs.Int("rate-limit-sign-in", envInt("STEWRD_RATE_LIMIT_SIGN_IN", 10),
		"console sign-in attempts per minute per client IP (0: no limit)")
	_ = fs.Parse(args)

	log, err := newLogger(os.Stderr, *logFormat, *logLevel)
	if err != nil {
		return err
	}
	// Refused even without the console: the org is part of every stack name, so it can't be
	// changed later, when the console is turned on.
	if err := console.CheckOrgName(*org); err != nil {
		return err
	}
	proxies, err := parsePrefixes(*trustedProxies)
	if err != nil {
		return err
	}
	if (*tlsCert == "") != (*tlsKey == "") {
		return errors.New("set both STEWRD_TLS_CERT and STEWRD_TLS_KEY, or neither")
	}
	stopTracing, err := setupTracing(context.Background(), log)
	if err != nil {
		return err
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = stopTracing(ctx)
	}()

	st, err := openStore(sc, log)
	if err != nil {
		return err
	}
	defer st.Close()

	if err := os.MkdirAll(*dataDir, 0o700); err != nil {
		return err
	}
	kr, err := loadKeyring(context.Background(), *dataDir)
	if err != nil {
		return err
	}
	if kr.IsLocal() {
		log.Warn("SECURITY: the master key that protects every stack's secrets is in a local file (" +
			filepath.Join(*dataDir, "master.key") + "). Back it up separately from the database, or set " +
			"STEWRD_KEY_PROVIDER=gcpkms://… to keep it in Cloud KMS.")
	} else {
		log.Info("key provider", "active", kr.Active().ID())
	}

	// Bootstrap: the first admin. With STEWRD_BOOTSTRAP_TOKEN they get that token (every start);
	// otherwise a token is generated once, when there are no tokens at all.
	ctx := context.Background()
	if tok := os.Getenv("STEWRD_BOOTSTRAP_TOKEN"); tok != "" {
		if err := st.AddToken(ctx, *user, "bootstrap", tok); err != nil {
			return err
		}
		if err := st.CreateUser(ctx, *user, access.RoleAdmin); err != nil {
			return err
		}
	} else if n, err := st.CountTokens(ctx); err != nil {
		return err
	} else if n == 0 {
		tok, err := st.CreateToken(ctx, *user, "bootstrap")
		if err != nil {
			return err
		}
		if err := st.CreateUser(ctx, *user, access.RoleAdmin); err != nil {
			return err
		}
		// Not logged: logs are often collected and kept. The file is readable only by stewrd.
		path := filepath.Join(*dataDir, "bootstrap-token")
		if err := os.WriteFile(path, []byte(tok+"\n"), 0o600); err != nil {
			return fmt.Errorf("writing the bootstrap token: %w", err)
		}
		log.Info("created the first admin; their access token is in a file (delete it once you've stored it)",
			"user", *user, "file", path)
	}
	var retention store.Retention
	if retention.Previews, err = parseDays(*previewRetention); err != nil {
		return fmt.Errorf("preview event retention: %w", err)
	}
	if retention.Operations, err = parseDays(*operationRetention); err != nil {
		return fmt.Errorf("update event retention: %w", err)
	}
	if retention.Audit, err = parseDays(*auditRetention); err != nil {
		return fmt.Errorf("audit retention: %w", err)
	}
	go maintain(st, retention, log)

	off := func(v float64) float64 { // the flags use 0 for "no limit"; server.Limits uses negative
		if v <= 0 {
			return -1
		}
		return v
	}
	cfg := server.Config{Org: *org, DisableCapabilities: *noCaps, DeltaCutoffBytes: *deltaCutoff,
		KeyCacheTTL: *keyCacheTTL, KeyCacheMaxStale: *keyCacheMaxStale,
		TrustedProxies: proxies, Limits: server.Limits{
			TokenRate: off(*tokenRate), TokenBurst: *tokenBurst, IPRate: off(*ipRate), IPBurst: *ipBurst,
			SignInPerMinute: int(off(float64(*signInRate))),
		}}
	if *auditStdout {
		cfg.AuditStream = os.Stdout // request logs go to stderr, so stdout is only audit entries
	}
	srv := server.New(cfg, st, kr, log)
	var consoleHandler http.Handler
	var con *console.Console
	if !*noConsole {
		copts := console.Options{Audit: srv.WriteAudit, SessionTTL: *sessionTTL, PublicURL: *publicURL,
			DisableTokenLogin: !*tokenLogin, SSO: ssoFromEnv()}
		if copts.SSO != nil {
			log.Info("single sign-on enabled", "issuer", copts.SSO.Issuer)
		} else if copts.DisableTokenLogin {
			return errors.New("STEWRD_CONSOLE_TOKEN_LOGIN=false needs single sign-on (STEWRD_OIDC_ISSUER)")
		}
		if kr.IsLocal() {
			copts.Warning = "The master key protecting every secret is stored in a local file on the server. " +
				"Back it up, or move it to a key service (see the README)."
		}
		con, err = console.New(st, *org, log, copts)
		if err != nil {
			return err
		}
		consoleHandler = con.Handler()
	}

	hs := &http.Server{Addr: *addr, Handler: srv.Handler(consoleHandler), ReadHeaderTimeout: 10 * time.Second}
	if con != nil {
		hs.RegisterOnShutdown(con.Shutdown) // end live streams so browsers reconnect elsewhere
	}
	errCh := make(chan error, 2)
	if *tlsCert != "" {
		cr, err := newCertReloader(*tlsCert, *tlsKey, log)
		if err != nil {
			return err
		}
		hs.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: cr.GetCertificate}
		go func() { errCh <- hs.ListenAndServeTLS("", "") }()
	} else {
		go func() { errCh <- hs.ListenAndServe() }()
	}
	log.Info("listening", "version", version, "addr", *addr, "tls", *tlsCert != "", "data", *dataDir)
	if *metricsAddr != "" {
		mux := http.NewServeMux()
		mux.Handle("GET /metrics", srv.MetricsHandler())
		ms := &http.Server{Addr: *metricsAddr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
		go func() { errCh <- ms.ListenAndServe() }()
		defer ms.Close()
		log.Info("serving metrics", "addr", *metricsAddr, "path", "/metrics")
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	select {
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-sig:
		// Fail readiness first and give the load balancer time to notice, then stop accepting
		// connections and let in-flight requests finish.
		srv.Drain()
		log.Info("draining", "delay", *drainDelay)
		time.Sleep(*drainDelay)
		log.Info("shutting down")
		sctx, cancel := context.WithTimeout(ctx, *shutdownTimeout)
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
	var sc storeConfig
	sc.flags(fs)
	user := fs.String("user", env("STEWRD_USER", "admin"), "user login the token belongs to")
	name := fs.String("name", "cli", "token name")
	_ = fs.Parse(args[1:])

	st, err := openStore(sc, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	if err != nil {
		return err
	}
	defer st.Close()
	tok, err := st.CreateToken(context.Background(), *user, *name)
	if err != nil {
		return err
	}
	auditCLI(st, "token.create", "personal:"+*user, "ok", map[string]any{"kind": "personal", "name": *name})
	fmt.Println(tok)
	return nil
}

// parseDays parses a Go duration, also accepting whole days ("30d"). "0" means forever.
func parseDays(v string) (time.Duration, error) {
	if n, ok := strings.CutSuffix(v, "d"); ok {
		d, err := strconv.Atoi(n)
		if err != nil || d < 0 {
			return 0, fmt.Errorf("invalid duration %q", v)
		}
		return time.Duration(d) * 24 * time.Hour, nil
	}
	if v == "0" {
		return 0, nil
	}
	return time.ParseDuration(v)
}

// maintain creates upcoming event partitions and applies event retention, now and every hour.
// With several servers, Postgres makes sure only one does it at a time.
func maintain(st *store.Store, r store.Retention, log *slog.Logger) {
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		if err := st.Maintain(ctx, time.Now(), r); err != nil {
			log.Error("maintenance failed", "err", err)
		}
		cancel()
		time.Sleep(time.Hour)
	}
}

func envDuration(key string, def time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}

// loadKeyring builds the keyring from STEWRD_KEY_PROVIDER (the active provider, default "local")
// and STEWRD_PREVIOUS_KEY_PROVIDERS (comma-separated providers kept for unwrapping older keys).
// A local master key file that already exists is always kept available for unwrapping.
func loadKeyring(ctx context.Context, dataDir string) (*keys.Keyring, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, err
	}
	envKey := os.Getenv("STEWRD_MASTER_KEY")
	activeSpec := env("STEWRD_KEY_PROVIDER", "local")
	active, err := keys.Open(ctx, activeSpec, envKey, dataDir)
	if err != nil {
		return nil, fmt.Errorf("key provider %s: %w", activeSpec, err)
	}
	var others []keys.Provider
	for _, spec := range strings.Split(os.Getenv("STEWRD_PREVIOUS_KEY_PROVIDERS"), ",") {
		if spec = strings.TrimSpace(spec); spec != "" {
			p, err := keys.Open(ctx, spec, envKey, dataDir)
			if err != nil {
				return nil, fmt.Errorf("previous key provider %s: %w", spec, err)
			}
			others = append(others, p)
		}
	}
	if activeSpec != "local" && keys.LocalKeyExists(envKey, dataDir) {
		p, err := keys.LoadLocal(envKey, dataDir)
		if err != nil {
			return nil, err
		}
		others = append(others, p)
	}
	// Retired local key files (from `stewrd keys new-local-key`) stay readable.
	retired, _ := filepath.Glob(filepath.Join(dataDir, "master.key.retired-*"))
	for _, f := range retired {
		p, err := keys.LoadLocalFile(f)
		if err != nil {
			return nil, fmt.Errorf("retired master key %s: %w", f, err)
		}
		others = append(others, p)
	}
	return keys.NewKeyring(active, others...), nil
}

const keysUsage = `usage:
  stewrd keys status                         which key providers wrap how many data keys
  stewrd keys rewrap [-all]                  re-wrap data keys with STEWRD_KEY_PROVIDER
                                             (-all: every key, e.g. after rotating the key in KMS)
  stewrd keys rotate-stack org/project/stack give a stack a new data key version
  stewrd keys new-local-key                  retire the local master.key and generate a new one`

func keysCmd(args []string) error {
	if len(args) == 0 {
		return errors.New(keysUsage)
	}
	sub := args[0]
	fs := flag.NewFlagSet("keys "+sub, flag.ExitOnError)
	var sc storeConfig
	sc.flags(fs)
	all := fs.Bool("all", false, "rewrap: re-wrap every data key, resuming an interrupted run")
	_ = fs.Parse(args[1:])
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx := context.Background()

	if sub == "new-local-key" {
		return newLocalKey(sc.dataDir)
	}
	kr, err := loadKeyring(ctx, sc.dataDir)
	if err != nil {
		return err
	}
	st, err := openStore(sc, log)
	if err != nil {
		return err
	}
	defer st.Close()

	switch sub {
	case "status":
		counts, err := st.KeyProviderCounts(ctx)
		if err != nil {
			return err
		}
		fmt.Printf("active provider: %s\n", kr.Active().ID())
		for p, n := range counts {
			if p == "" {
				p = "(local key file, unrecorded)"
			}
			fmt.Printf("  %-60s %d data key versions\n", p, n)
		}
		return nil
	case "rewrap":
		moved, err := server.RewrapDataKeys(ctx, st, kr, log, server.RewrapOptions{All: *all})
		result := "ok"
		if err != nil {
			result = "failed"
		}
		auditCLI(st, "keys.rewrap", kr.Active().ID(), result, map[string]any{"moved": moved, "all": *all})
		if err != nil {
			return fmt.Errorf("after moving %d keys (run again to resume): %w", moved, err)
		}
		fmt.Printf("moved %d data keys to %s\n", moved, kr.Active().ID())
		return nil
	case "rotate-stack":
		parts := strings.Split(fs.Arg(0), "/")
		if len(parts) != 3 {
			return errors.New("usage: stewrd keys rotate-stack org/project/stack")
		}
		stack, err := st.GetStack(ctx, parts[0], parts[1], parts[2])
		if err != nil {
			return fmt.Errorf("stack %s: %w", fs.Arg(0), err)
		}
		wrapped, provider, err := kr.NewWrappedDEK(ctx, stack.ID)
		if err != nil {
			return err
		}
		v, err := st.RotateStackKey(ctx, stack.ID, stack.DEKVersion, wrapped, provider)
		if err != nil {
			return err
		}
		auditCLI(st, "keys.rotate-stack", fs.Arg(0), "ok", map[string]any{"version": v})
		fmt.Printf("%s now uses data key version %d. Re-encrypt its existing secrets with:\n"+
			"  pulumi stack change-secrets-provider default   (run in the stack's project)\n", fs.Arg(0), v)
		return nil
	default:
		return errors.New(keysUsage)
	}
}

// newLocalKey retires <data>/master.key (renamed to master.key.retired-<time>, still loaded to
// read keys it wrapped) and generates a new one.
func newLocalKey(dataDir string) error {
	cur := filepath.Join(dataDir, "master.key")
	if _, err := os.Stat(cur); err != nil {
		return fmt.Errorf("no local master key at %s", cur)
	}
	retired := cur + ".retired-" + time.Now().UTC().Format("20060102T150405Z")
	if err := os.Rename(cur, retired); err != nil {
		return err
	}
	p, err := keys.LoadLocal("", dataDir)
	if err != nil {
		return err
	}
	fmt.Printf("New master key %s generated; the old one is kept at %s.\n"+
		"1. Restart every stewrd server (they load the new key, and keep reading with the old one).\n"+
		"2. Run: stewrd keys rewrap\n"+
		"3. When `stewrd keys status` shows nothing left on the old key, back it up and delete it.\n",
		p.ID(), retired)
	return nil
}

// usersCmd creates or updates a user from the command line, e.g. to make someone an admin when
// no admin can sign in: stewrd users set -login alice -role admin
func usersCmd(args []string) error {
	if len(args) == 0 || args[0] != "set" {
		return errors.New("usage: stewrd users set -login L [-role member|admin] [-disabled=true|false]")
	}
	fs := flag.NewFlagSet("users set", flag.ExitOnError)
	var sc storeConfig
	sc.flags(fs)
	login := fs.String("login", "", "user login")
	role := fs.String("role", "member", "member or admin")
	disabled := fs.String("disabled", "", "true or false (unchanged if empty)")
	_ = fs.Parse(args[1:])
	r, err := access.ParseRole(*role)
	if err != nil {
		return err
	}
	st, err := openStore(sc, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()
	if err := st.CreateUser(ctx, *login, r); err != nil {
		return err
	}
	if *disabled != "" {
		if err := st.SetUserDisabled(ctx, *login, *disabled == "true"); err != nil {
			return err
		}
	}
	auditCLI(st, "member.set", *login, "ok", map[string]any{"role": string(r), "disabled": *disabled})
	fmt.Printf("%s is now %s\n", *login, r)
	return nil
}

// auditCLI records something done with a command-line tool. The actor is the operating-system
// user running it, since these tools work directly against the database.
func auditCLI(st *store.Store, action, target, result string, details map[string]any) {
	actor := os.Getenv("USER")
	if actor == "" {
		actor = "unknown"
	}
	e := &store.AuditEntry{ActorKind: "operator", Actor: actor, Via: "cli", Action: action, Target: target,
		Result: result, Details: details}
	if err := st.AppendAudit(context.Background(), e); err != nil {
		fmt.Fprintln(os.Stderr, "warning: could not record audit entry:", err)
	}
}

// ssoFromEnv reads the OIDC settings; nil if STEWRD_OIDC_ISSUER isn't set.
func ssoFromEnv() *console.SSOConfig {
	issuer := os.Getenv("STEWRD_OIDC_ISSUER")
	if issuer == "" {
		return nil
	}
	return &console.SSOConfig{
		Issuer:       issuer,
		ClientID:     os.Getenv("STEWRD_OIDC_CLIENT_ID"),
		ClientSecret: os.Getenv("STEWRD_OIDC_CLIENT_SECRET"),
		Scopes:       strings.Fields(strings.ReplaceAll(os.Getenv("STEWRD_OIDC_SCOPES"), ",", " ")),
		LoginClaim:   os.Getenv("STEWRD_OIDC_LOGIN_CLAIM"),
		GroupsClaim:  os.Getenv("STEWRD_OIDC_GROUPS_CLAIM"),
		GroupPrefix:  os.Getenv("STEWRD_OIDC_GROUP_PREFIX"),
		AdminGroup:   os.Getenv("STEWRD_OIDC_ADMIN_GROUP"),
		KeepTeams:    os.Getenv("STEWRD_OIDC_KEEP_TEAMS") == "true",
	}
}

// checkCmd compares checkpoint metadata in Postgres with the objects in the checkpoint store, e.g.
// after a restore. It fails when versions point at missing or corrupt objects.
func checkCmd(args []string) error {
	fs := flag.NewFlagSet("check", flag.ExitOnError)
	var sc storeConfig
	sc.flags(fs)
	verify := fs.Bool("verify", false, "also read every object and compare its SHA-256 (slow)")
	asJSON := fs.Bool("json", false, "print the report as JSON")
	_ = fs.Parse(args)
	st, err := openStore(sc, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	if err != nil {
		return err
	}
	defer st.Close()
	rep, err := st.Check(context.Background(), store.CheckOptions{Verify: *verify})
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rep); err != nil {
			return err
		}
	} else {
		fmt.Printf("checked %d checkpoint versions\n", rep.Checked)
		for _, m := range rep.Missing {
			fmt.Printf("MISSING  %s version %d: object %s doesn't exist\n", m.Stack, m.Version, m.Key)
		}
		for _, c := range rep.Corrupt {
			fmt.Printf("CORRUPT  %s version %d: object %s doesn't match its recorded hash\n", c.Stack, c.Version, c.Key)
		}
		for _, o := range rep.Orphaned {
			fmt.Printf("orphaned %s (no version refers to it; safe to delete once no operation is running)\n", o)
		}
		if !rep.Problems() {
			fmt.Println("ok: every version's checkpoint is present")
		}
	}
	if rep.Problems() {
		return fmt.Errorf("%d missing and %d corrupt checkpoint objects; restore them from the checkpoint "+
			"bucket's object versions (see docs/backup-restore.md)", len(rep.Missing), len(rep.Corrupt))
	}
	return nil
}
