// Package store persists stacks, operations, checkpoints, events, access tokens and console
// sessions in Postgres. It is the only package that contains SQL.
package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	_ "github.com/jackc/pgx/v5/stdlib"
	"stewrd/internal/blob"
)

var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("conflict")
)

type Store struct {
	db           *sql.DB
	blobs        blob.Store
	keepVersions int
	log          *slog.Logger
	dsn          string
	hub          hub
}

// Options configures a Store.
type Options struct {
	// Blobs holds checkpoint contents. Required.
	Blobs blob.Store
	// KeepVersions is how many of each stack's newest versions keep their checkpoint; older ones
	// are deleted. 0 keeps every version.
	KeepVersions int
	// Log receives non-fatal errors, such as failing to delete an unused object. Optional.
	Log *slog.Logger
}

//go:embed migrations/*.sql
var migrationFS embed.FS

// migrationLock is the Postgres advisory lock key that serialises migrations when several app
// servers start at once.
const migrationLock = 0x5354455752440001

// Open connects to Postgres at dsn and applies any pending schema migrations.
func Open(ctx context.Context, dsn string, opts Options) (*Store, error) {
	if opts.Blobs == nil {
		return nil, errors.New("store: a blob store for checkpoints is required")
	}
	if opts.Log == nil {
		opts.Log = slog.New(slog.DiscardHandler)
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(20)
	db.SetConnMaxIdleTime(5 * time.Minute)
	pingCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		db.Close()
		return nil, fmt.Errorf("connecting to Postgres: %w", err)
	}
	s := &Store{db: db, blobs: opts.Blobs, keepVersions: opts.KeepVersions, log: opts.Log, dsn: dsn}
	if err := s.migrate(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrating schema: %w", err)
	}
	if err := s.ensurePartitions(ctx, time.Now()); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error {
	s.hub.mu.Lock()
	if s.hub.stop != nil {
		s.hub.stop()
	}
	s.hub.mu.Unlock()
	return s.db.Close()
}

// notify tells every app server that an operation changed (delivered when tx commits).
func notify(ctx context.Context, tx *sql.Tx, updateID string) error {
	_, err := tx.ExecContext(ctx, notifySQL, updateID)
	return err
}

// Ping checks that the database is reachable (used by readiness checks).
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

// migrate applies embedded migrations/NNNN_name.sql files that haven't run yet, in order, each in
// its own transaction.
func (s *Store) migrate(ctx context.Context) error {
	files, err := fs.Glob(migrationFS, "migrations/*.sql")
	if err != nil {
		return err
	}
	sort.Strings(files)

	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, migrationLock); err != nil {
		return err
	}
	defer conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock($1)`, migrationLock) //nolint:errcheck

	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY, applied BIGINT NOT NULL)`); err != nil {
		return err
	}
	for _, f := range files {
		base := strings.TrimPrefix(f, "migrations/")
		n, err := strconv.Atoi(strings.SplitN(base, "_", 2)[0])
		if err != nil {
			return fmt.Errorf("migration %s: name must start with a number", base)
		}
		var done bool
		if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE version=$1)`, n).
			Scan(&done); err != nil {
			return err
		}
		if done {
			continue
		}
		body, err := migrationFS.ReadFile(f)
		if err != nil {
			return err
		}
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, string(body)); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %s: %w", base, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied) VALUES($1,$2)`,
			n, time.Now().Unix()); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

func NewID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

func HashToken(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

func randomToken(prefix string) string {
	b := make([]byte, 20)
	_, _ = rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

func isUniqueViolation(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505"
}

func isForeignKeyViolation(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23503"
}

// ---- tokens ----

// CreateToken stores a new access token for user and returns its plaintext (shown once).
func (s *Store) CreateToken(ctx context.Context, user, name string) (string, error) {
	tok := randomToken("stewrd_")
	return tok, s.AddToken(ctx, user, name, tok)
}

// AddToken stores a caller-supplied token (used to seed a known token for tests/bootstrap). The
// user is created as a member if they don't exist yet.
func (s *Store) AddToken(ctx context.Context, user, name, tok string) error {
	if err := s.EnsureUser(ctx, user); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO tokens(hash, user_login, name, created) VALUES($1,$2,$3,$4)
		 ON CONFLICT(hash) DO UPDATE SET user_login=excluded.user_login, name=excluded.name`,
		HashToken(tok), user, name, time.Now().Unix())
	return err
}

func (s *Store) CountTokens(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tokens`).Scan(&n)
	return n, err
}

// LookupToken returns the user login and token name for a plaintext token.
func (s *Store) LookupToken(ctx context.Context, tok string) (user, name string, err error) {
	h := HashToken(tok)
	err = s.db.QueryRowContext(ctx, `SELECT user_login, name FROM tokens WHERE hash=$1`, h).Scan(&user, &name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrNotFound
	}
	if err == nil {
		_, _ = s.db.ExecContext(ctx, `UPDATE tokens SET last_used=$1 WHERE hash=$2`, time.Now().Unix(), h)
	}
	return user, name, err
}

// ---- stacks ----

type Stack struct {
	ID           string
	Org          string
	Project      string
	Name         string
	Tags         map[string]string
	Version      int
	ActiveUpdate string
	DEK          []byte // the stack's data key, wrapped by DEKProvider
	DEKProvider  string
}

const stackCols = `id, org, project, name, tags, version, active_update, dek, dek_provider`

type scanner interface{ Scan(...any) error }

func scanStack(row scanner) (*Stack, error) {
	var st Stack
	var tags []byte
	if err := row.Scan(&st.ID, &st.Org, &st.Project, &st.Name, &tags, &st.Version, &st.ActiveUpdate, &st.DEK,
		&st.DEKProvider); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	st.Tags = map[string]string{}
	_ = json.Unmarshal(tags, &st.Tags)
	return &st, nil
}

func tagsJSON(tags map[string]string) string {
	if tags == nil {
		tags = map[string]string{}
	}
	b, _ := json.Marshal(tags)
	return string(b)
}

func (s *Store) GetStack(ctx context.Context, org, project, name string) (*Stack, error) {
	return scanStack(s.db.QueryRowContext(ctx,
		`SELECT `+stackCols+` FROM stacks WHERE org=$1 AND project=$2 AND name=$3`, org, project, name))
}

func (s *Store) ProjectExists(ctx context.Context, org, project string) (bool, error) {
	var ok bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM stacks WHERE org=$1 AND project=$2)`,
		org, project).Scan(&ok)
	return ok, err
}

// CreateStack inserts a stack. If initialState is non-nil it becomes checkpoint version 1. If
// creator is set, that user gets Admin on the stack.
func (s *Store) CreateStack(ctx context.Context, st *Stack, initialState []byte, creator string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx,
		`INSERT INTO stacks(id, org, project, name, tags, version, dek, dek_provider, created)
		 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		st.ID, st.Org, st.Project, st.Name, tagsJSON(st.Tags), st.Version, st.DEK, st.DEKProvider, time.Now().Unix())
	if err != nil {
		if isUniqueViolation(err) {
			return ErrConflict
		}
		return err
	}
	if initialState != nil {
		if err := s.putCheckpoint(ctx, tx, st.ID, st.Version, initialState); err != nil {
			return err
		}
	}
	if creator != "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO stack_access(stack_id, kind, name, level)
			VALUES($1, 'user', $2, 'admin')`, st.ID, creator); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// DeleteStack deletes a stack, its history and its checkpoint objects.
func (s *Store) DeleteStack(ctx context.Context, id string) error {
	keys, err := s.objectKeys(ctx, id)
	if err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM stacks WHERE id=$1`, id); err != nil {
		return err
	}
	s.gc(ctx, keys)
	return nil
}

func (s *Store) objectKeys(ctx context.Context, stackID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT object_key FROM checkpoints
		WHERE stack_id=$1 AND object_key IS NOT NULL`, stackID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		keys = append(keys, k)
	}
	return keys, rows.Err()
}

// gc deletes now-unused checkpoint objects after a commit, logging (not returning) failures:
// a leftover object is garbage, not lost data.
func (s *Store) gc(ctx context.Context, keys []string) {
	if len(keys) == 0 {
		return
	}
	if err := s.collect(ctx, keys); err != nil {
		s.log.Warn("could not delete unused checkpoint objects", "err", err)
	}
}

// RenameStack renames a stack and passes every stored checkpoint through rewrite, in one
// transaction (used to update the stack identity recorded in the state's secrets provider).
func (s *Store) RenameStack(ctx context.Context, id, newProject, newName string,
	rewrite func([]byte) ([]byte, error),
) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE stacks SET project=$1, name=$2 WHERE id=$3`, newProject, newName, id); err != nil {
		if isUniqueViolation(err) {
			return ErrConflict
		}
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT version, deployment, object_key FROM checkpoints WHERE stack_id=$1`, id)
	if err != nil {
		return err
	}
	type cp struct {
		v   int
		b   []byte
		key sql.NullString
	}
	var cps []cp
	for rows.Next() {
		var c cp
		if err := rows.Scan(&c.v, &c.b, &c.key); err != nil {
			rows.Close()
			return err
		}
		cps = append(cps, c)
	}
	rows.Close()
	// Objects are immutable, so each rewritten checkpoint becomes a new object.
	var old []string
	for _, c := range cps {
		b, err := s.readCheckpoint(ctx, c.b, c.key)
		if err != nil {
			return err
		}
		nb, err := rewrite(b)
		if err != nil {
			return fmt.Errorf("rewriting checkpoint v%d: %w", c.v, err)
		}
		if err := s.putCheckpoint(ctx, tx, id, c.v, nb); err != nil {
			return err
		}
		if c.key.Valid {
			old = append(old, c.key.String)
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.gc(ctx, old)
	return nil
}

// WrappedKey is a stack's wrapped data key.
type WrappedKey struct {
	StackID  string
	Provider string
	Wrapped  []byte
}

// WrappedKeys lists every stack's wrapped data key whose provider isn't except.
func (s *Store) WrappedKeys(ctx context.Context, except string) ([]WrappedKey, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, dek_provider, dek FROM stacks WHERE dek_provider <> $1
		ORDER BY id`, except)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WrappedKey
	for rows.Next() {
		var k WrappedKey
		if err := rows.Scan(&k.StackID, &k.Provider, &k.Wrapped); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// ReplaceWrappedKey stores a re-wrapped data key, but only if the stack still has the old one
// (so two concurrent rewraps can't lose a key). It reports whether it replaced it.
func (s *Store) ReplaceWrappedKey(ctx context.Context, old WrappedKey, provider string, wrapped []byte) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE stacks SET dek=$1, dek_provider=$2
		WHERE id=$3 AND dek_provider=$4 AND dek=$5`, wrapped, provider, old.StackID, old.Provider, old.Wrapped)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (s *Store) SetTags(ctx context.Context, id string, tags map[string]string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE stacks SET tags=$1 WHERE id=$2`, tagsJSON(tags), id)
	return err
}

type StackListFilter struct {
	Orgs     []string // orgs the caller may see
	Org      string
	Project  string
	TagName  string
	TagValue string
}

type StackListItem struct {
	Stack
	LastUpdate    *int64
	ResourceCount *int
	LastKind      string // kind of the most recent non-preview operation, if any
	LastStatus    string // its status
}

func (s *Store) ListStacks(ctx context.Context, f StackListFilter) ([]StackListItem, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT s.id, s.org, s.project, s.name, s.tags, s.version, s.active_update, s.dek, s.dek_provider,
		       (SELECT MAX(end_time) FROM updates u WHERE u.stack_id=s.id AND u.kind<>'preview' AND u.end_time>0),
		       (SELECT resource_count FROM updates u WHERE u.stack_id=s.id AND u.kind<>'preview' AND u.end_time>0
		          ORDER BY u.version DESC LIMIT 1),
		       COALESCE((SELECT kind || ':' || status FROM updates u WHERE u.stack_id=s.id AND u.kind<>'preview'
		          AND u.status<>'not started' ORDER BY u.version DESC, u.created DESC LIMIT 1), '')
		FROM stacks s
		WHERE s.org = ANY($1) AND ($2 = '' OR s.org = $2) AND ($3 = '' OR s.project = $3)
		  AND ($4 = '' OR (s.tags ? $4 AND ($5 = '' OR s.tags->>$4 = $5)))
		ORDER BY s.org, s.project, s.name`, f.Orgs, f.Org, f.Project, f.TagName, f.TagValue)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StackListItem
	for rows.Next() {
		var it StackListItem
		var tags []byte
		var last, count sql.NullInt64
		var lastOp string
		if err := rows.Scan(&it.ID, &it.Org, &it.Project, &it.Name, &tags, &it.Version, &it.ActiveUpdate, &it.DEK,
			&it.DEKProvider, &last, &count, &lastOp); err != nil {
			return nil, err
		}
		it.LastKind, it.LastStatus, _ = strings.Cut(lastOp, ":")
		it.Tags = map[string]string{}
		_ = json.Unmarshal(tags, &it.Tags)
		if last.Valid {
			v := last.Int64
			it.LastUpdate = &v
		}
		if count.Valid {
			v := int(count.Int64)
			it.ResourceCount = &v
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// ---- operations ("updates" in the CLI's API) ----

type Update struct {
	ID              string
	StackID         string
	Kind            string
	Status          string
	Version         int
	Created         int64
	StartTime       int64
	EndTime         int64
	Program         json.RawMessage
	LeaseHash       string
	LeaseExpires    int64
	ResourceChanges json.RawMessage
	ResourceCount   int
	// EventsExpired is set once retention has deleted the operation's engine events.
	EventsExpired bool
}

const updateCols = `id, stack_id, kind, status, version, created, start_time, end_time, program, lease_hash,
	lease_expires, resource_changes, resource_count, events_expired`

func scanUpdate(row scanner) (*Update, error) {
	var u Update
	var program, changes []byte
	if err := row.Scan(&u.ID, &u.StackID, &u.Kind, &u.Status, &u.Version, &u.Created, &u.StartTime, &u.EndTime,
		&program, &u.LeaseHash, &u.LeaseExpires, &changes, &u.ResourceCount, &u.EventsExpired); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	u.Program = json.RawMessage(program)
	if len(changes) > 0 {
		u.ResourceChanges = json.RawMessage(changes)
	}
	return &u, nil
}

func (s *Store) CreateUpdate(ctx context.Context, u *Update) error {
	program := string(u.Program)
	if program == "" {
		program = "{}"
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO updates(id, stack_id, kind, status, created, program) VALUES($1,$2,$3,$4,$5,$6)`,
		u.ID, u.StackID, u.Kind, u.Status, time.Now().Unix(), program)
	return err
}

func (s *Store) GetUpdate(ctx context.Context, stackID, id string) (*Update, error) {
	return scanUpdate(s.db.QueryRowContext(ctx,
		`SELECT `+updateCols+` FROM updates WHERE stack_id=$1 AND id=$2`, stackID, id))
}

// History lists started non-preview operations, newest first. limit<=0 means no limit.
func (s *Store) History(ctx context.Context, stackID string, limit, offset int) ([]*Update, error) {
	var lim any
	if limit > 0 {
		lim = limit
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+updateCols+` FROM updates
		WHERE stack_id=$1 AND kind<>'preview' AND status<>'not started'
		ORDER BY version DESC, created DESC LIMIT $2 OFFSET $3`, stackID, lim, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Update
	for rows.Next() {
		u, err := scanUpdate(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *Store) UpdateByVersion(ctx context.Context, stackID string, version int) (*Update, error) {
	return scanUpdate(s.db.QueryRowContext(ctx, `SELECT `+updateCols+` FROM updates
		WHERE stack_id=$1 AND version=$2 AND kind<>'preview' AND status<>'not started'
		ORDER BY created DESC LIMIT 1`, stackID, version))
}

// lockStack reads a stack inside tx and holds its row lock until the transaction ends. Every
// change to a stack's lease or version goes through this, which is what makes locking safe when
// several app servers share the database.
func lockStack(ctx context.Context, tx *sql.Tx, stackID string) (*Stack, error) {
	return scanStack(tx.QueryRowContext(ctx, `SELECT `+stackCols+` FROM stacks WHERE id=$1 FOR UPDATE`, stackID))
}

// leaseHeld reports whether another operation holds a live lease on st.
func leaseHeld(ctx context.Context, tx *sql.Tx, st *Stack, now int64) (bool, error) {
	if st.ActiveUpdate == "" {
		return false, nil
	}
	var exp int64
	var status string
	err := tx.QueryRowContext(ctx, `SELECT lease_expires, status FROM updates WHERE id=$1`, st.ActiveUpdate).
		Scan(&exp, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return status == "running" && exp > now, nil
}

// StartUpdate takes the stack's lease for an operation and issues a lease token. Previews don't
// bump the version, but they still take the lease (as Pulumi Cloud does) so they see a
// consistent state. An existing lease is honoured until it expires.
func (s *Store) StartUpdate(ctx context.Context, stackID, updateID string, tags map[string]string,
	lease time.Duration,
) (version int, token string, expires int64, err error) {
	var garbage []string
	defer func() {
		if err == nil {
			s.gc(ctx, garbage)
		}
	}()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, "", 0, err
	}
	defer tx.Rollback()

	st, err := lockStack(ctx, tx, stackID)
	if err != nil {
		return 0, "", 0, err
	}
	u, err := scanUpdate(tx.QueryRowContext(ctx, `SELECT `+updateCols+` FROM updates WHERE id=$1 AND stack_id=$2`,
		updateID, stackID))
	if err != nil {
		return 0, "", 0, err
	}
	if u.Status != "not started" {
		return 0, "", 0, fmt.Errorf("%w: update %s already %s", ErrConflict, updateID, u.Status)
	}
	now := time.Now()
	if st.ActiveUpdate != "" && st.ActiveUpdate != updateID {
		held, err := leaseHeld(ctx, tx, st, now.Unix())
		if err != nil {
			return 0, "", 0, err
		}
		if held {
			return 0, "", 0, fmt.Errorf("%w: another update is currently in progress", ErrConflict)
		}
		// Stale lease: the previous holder stopped renewing it. Its last checkpoint is what the CLI
		// believed was saved, so it becomes that operation's version before we move on.
		garbage, err = s.abandon(ctx, tx, st, now.Unix())
		if err != nil {
			return 0, "", 0, err
		}
		if st, err = lockStack(ctx, tx, stackID); err != nil {
			return 0, "", 0, err
		}
	}

	version = st.Version
	if u.Kind != "preview" {
		version = st.Version + 1
	}
	token = randomToken("lease-")
	expires = now.Add(lease).Unix()
	if _, err := tx.ExecContext(ctx, `UPDATE updates SET status='running', version=$1, start_time=$2, lease_hash=$3,
		lease_expires=$4 WHERE id=$5`, version, now.Unix(), HashToken(token), expires, updateID); err != nil {
		return 0, "", 0, err
	}
	if tags != nil {
		_, err = tx.ExecContext(ctx, `UPDATE stacks SET active_update=$1, tags=$2 WHERE id=$3`,
			updateID, tagsJSON(tags), stackID)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE stacks SET active_update=$1 WHERE id=$2`, updateID, stackID)
	}
	if err != nil {
		return 0, "", 0, err
	}
	if err := notify(ctx, tx, updateID); err != nil {
		return 0, "", 0, err
	}
	return version, token, expires, tx.Commit()
}

// abandon marks the stack's running operation, whose lease has expired, as failed. For a
// non-preview operation its last checkpoint becomes its version, as if it had completed.
func (s *Store) abandon(ctx context.Context, tx *sql.Tx, st *Stack, now int64) ([]string, error) {
	var kind string
	var version int
	err := tx.QueryRowContext(ctx, `UPDATE updates SET status='failed', end_time=$1, lease_hash='', lease_expires=0
		WHERE id=$2 AND status='running' RETURNING kind, version`, now, st.ActiveUpdate).Scan(&kind, &version)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := notify(ctx, tx, st.ActiveUpdate); err != nil {
		return nil, err
	}
	if kind == "preview" {
		return nil, nil
	}
	garbage, err := s.finalize(ctx, tx, st.ActiveUpdate, st.ID, version)
	if err != nil {
		return nil, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE stacks SET version=GREATEST(version, $1), active_update='' WHERE id=$2`,
		version, st.ID)
	return garbage, err
}

// RenewLease extends the operation's lease; the token stays the same.
func (s *Store) RenewLease(ctx context.Context, updateID string, d time.Duration) (int64, error) {
	exp := time.Now().Add(d).Unix()
	res, err := s.db.ExecContext(ctx, `UPDATE updates SET lease_expires=$1
		WHERE id=$2 AND status='running' AND lease_expires>$3`, exp, updateID, time.Now().Unix())
	if err != nil {
		return 0, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return 0, ErrConflict
	}
	return exp, nil
}

// SaveEvents stores engine events. Events already stored (same sequence number, e.g. a retried
// batch) are ignored. Each new event gets the next position for its operation, assigned under the
// operation's row lock, so positions are gap-free and commit in order.
func (s *Store) SaveEvents(ctx context.Context, updateID string, events []json.RawMessage, seqs []int) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var pos, created int64
	if err := tx.QueryRowContext(ctx, `SELECT event_pos, created FROM updates WHERE id=$1 FOR UPDATE`, updateID).
		Scan(&pos, &created); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	for i, e := range events {
		res, err := tx.ExecContext(ctx, `INSERT INTO events(update_id, update_created, pos, seq, body)
			VALUES($1,$2,$3,$4,$5) ON CONFLICT (update_id, seq, update_created) DO NOTHING`,
			updateID, created, pos+1, seqs[i], string(e))
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			pos++
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE updates SET event_pos=$1 WHERE id=$2`, pos, updateID); err != nil {
		return err
	}
	if err := notify(ctx, tx, updateID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) SetResourceChanges(ctx context.Context, updateID string, changes json.RawMessage) error {
	_, err := s.db.ExecContext(ctx, `UPDATE updates SET resource_changes=$1 WHERE id=$2`, string(changes), updateID)
	return err
}

// CompleteUpdate finishes an operation: records its status, releases the stack's lease and, for
// non-preview operations, advances the stack version (failed operations still change state).
func (s *Store) CompleteUpdate(ctx context.Context, u *Update, status string, resourceCount int) error {
	var garbage []string
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := lockStack(ctx, tx, u.StackID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE updates SET status=$1, end_time=$2, lease_hash='', lease_expires=0,
		resource_count=$3 WHERE id=$4`, status, time.Now().Unix(), resourceCount, u.ID); err != nil {
		return err
	}
	if u.Kind != "preview" {
		if garbage, err = s.finalize(ctx, tx, u.ID, u.StackID, u.Version); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE stacks SET version=GREATEST(version, $1) WHERE id=$2`,
			u.Version, u.StackID); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE stacks SET active_update='' WHERE id=$1 AND active_update=$2`,
		u.StackID, u.ID); err != nil {
		return err
	}
	if err := notify(ctx, tx, u.ID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.gc(ctx, garbage)
	return nil
}

// ImportDeployment writes a new stack version from an imported deployment and records it as a
// completed "import" operation. Fails if another operation holds the lease.
func (s *Store) ImportDeployment(ctx context.Context, stackID string, deployment []byte, resourceCount int) (string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	st, err := lockStack(ctx, tx, stackID)
	if err != nil {
		return "", err
	}
	now := time.Now().Unix()
	held, err := leaseHeld(ctx, tx, st, now)
	if err != nil {
		return "", err
	}
	if held {
		return "", fmt.Errorf("%w: another update is currently in progress", ErrConflict)
	}
	id := NewID()
	v := st.Version + 1
	if _, err := tx.ExecContext(ctx, `INSERT INTO updates(id, stack_id, kind, status, version, created, start_time,
		end_time, resource_count) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		id, stackID, "import", "succeeded", v, now, now, now, resourceCount); err != nil {
		return "", err
	}
	if err := s.putCheckpoint(ctx, tx, stackID, v, deployment); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE stacks SET version=$1 WHERE id=$2`, v, stackID); err != nil {
		return "", err
	}
	garbage, err := s.prune(ctx, tx, stackID)
	if err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	s.gc(ctx, garbage)
	return id, nil
}

// CancelUpdate marks a running operation cancelled and frees the lease.
func (s *Store) CancelUpdate(ctx context.Context, u *Update) error {
	return s.CompleteUpdate(ctx, u, "cancelled", u.ResourceCount)
}

// ---- events ----

// Events returns an operation's stored engine events in sequence order.
func (s *Store) Events(ctx context.Context, updateID string) ([]json.RawMessage, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT body FROM events WHERE update_id=$1 ORDER BY seq`, updateID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []json.RawMessage
	for rows.Next() {
		var b []byte
		if err := rows.Scan(&b); err != nil {
			return nil, err
		}
		out = append(out, json.RawMessage(b))
	}
	return out, rows.Err()
}

// StoredEvent is an engine event with its position, used to stream events live.
type StoredEvent struct {
	Pos  int64 // increases in storage order, even if batches arrive out of sequence order
	Body json.RawMessage
}

// EventsSince returns an operation's events stored after position after, in storage order.
func (s *Store) EventsSince(ctx context.Context, updateID string, after int64) ([]StoredEvent, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT pos, body FROM events WHERE update_id=$1 AND pos>$2 ORDER BY pos`, updateID, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StoredEvent
	for rows.Next() {
		var e StoredEvent
		var b []byte
		if err := rows.Scan(&e.Pos, &b); err != nil {
			return nil, err
		}
		e.Body = json.RawMessage(b)
		out = append(out, e)
	}
	return out, rows.Err()
}

// ---- console sessions ----

// CreateSession starts a console session for user and returns the cookie value.
func (s *Store) CreateSession(ctx context.Context, user string, ttl time.Duration) (string, error) {
	id := randomToken("sess-")
	_, err := s.db.ExecContext(ctx, `INSERT INTO sessions(hash, user_login, expires) VALUES($1,$2,$3)`,
		HashToken(id), user, time.Now().Add(ttl).Unix())
	return id, err
}

func (s *Store) LookupSession(ctx context.Context, id string) (string, error) {
	var user string
	err := s.db.QueryRowContext(ctx, `SELECT user_login FROM sessions WHERE hash=$1 AND expires>$2`,
		HashToken(id), time.Now().Unix()).Scan(&user)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return user, err
}

func (s *Store) DeleteSession(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE hash=$1 OR expires<=$2`, HashToken(id), time.Now().Unix())
	return err
}
