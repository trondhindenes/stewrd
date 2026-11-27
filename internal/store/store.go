// Package store persists stacks, updates, checkpoints, events and access tokens in SQLite.
package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("conflict")
)

type Store struct {
	db *sql.DB
}

const schema = `
CREATE TABLE IF NOT EXISTS tokens (
	hash       TEXT PRIMARY KEY,
	user_login TEXT NOT NULL,
	name       TEXT NOT NULL,
	created    INTEGER NOT NULL,
	last_used  INTEGER
);
CREATE TABLE IF NOT EXISTS sessions (
	hash       TEXT PRIMARY KEY,
	user_login TEXT NOT NULL,
	expires    INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS stacks (
	id            TEXT PRIMARY KEY,
	org           TEXT NOT NULL,
	project       TEXT NOT NULL,
	name          TEXT NOT NULL,
	tags          TEXT NOT NULL DEFAULT '{}',
	version       INTEGER NOT NULL DEFAULT 0,
	active_update TEXT NOT NULL DEFAULT '',
	dek           BLOB NOT NULL,
	created       INTEGER NOT NULL,
	UNIQUE(org, project, name)
);
CREATE TABLE IF NOT EXISTS updates (
	id               TEXT PRIMARY KEY,
	stack_id         TEXT NOT NULL REFERENCES stacks(id) ON DELETE CASCADE,
	kind             TEXT NOT NULL,
	status           TEXT NOT NULL,
	version          INTEGER NOT NULL DEFAULT 0,
	created          INTEGER NOT NULL,
	start_time       INTEGER NOT NULL DEFAULT 0,
	end_time         INTEGER NOT NULL DEFAULT 0,
	program          TEXT NOT NULL DEFAULT '{}',
	lease_hash       TEXT NOT NULL DEFAULT '',
	lease_expires    INTEGER NOT NULL DEFAULT 0,
	resource_changes TEXT NOT NULL DEFAULT '',
	resource_count   INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS updates_stack ON updates(stack_id, version);
CREATE TABLE IF NOT EXISTS checkpoints (
	stack_id   TEXT NOT NULL REFERENCES stacks(id) ON DELETE CASCADE,
	version    INTEGER NOT NULL,
	deployment BLOB NOT NULL,
	PRIMARY KEY (stack_id, version)
);
CREATE TABLE IF NOT EXISTS events (
	update_id TEXT NOT NULL REFERENCES updates(id) ON DELETE CASCADE,
	seq       INTEGER NOT NULL,
	body      TEXT NOT NULL,
	PRIMARY KEY (update_id, seq)
);
`

func Open(path string) (*Store, error) {
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)", path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// One writer at a time keeps SQLite simple and makes our read-modify-write transactions safe.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		return nil, fmt.Errorf("migrating schema: %w", err)
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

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

// ---- tokens ----

// CreateToken stores a new access token for user and returns its plaintext (shown once).
func (s *Store) CreateToken(ctx context.Context, user, name string) (string, error) {
	tok := randomToken("stewrd_")
	return tok, s.AddToken(ctx, user, name, tok)
}

// AddToken stores a caller-supplied token (used to seed a known token for tests/bootstrap).
func (s *Store) AddToken(ctx context.Context, user, name, tok string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO tokens(hash, user_login, name, created) VALUES(?,?,?,?)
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
	err = s.db.QueryRowContext(ctx, `SELECT user_login, name FROM tokens WHERE hash=?`, h).Scan(&user, &name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrNotFound
	}
	if err == nil {
		_, _ = s.db.ExecContext(ctx, `UPDATE tokens SET last_used=? WHERE hash=?`, time.Now().Unix(), h)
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
	DEK          []byte
}

const stackCols = `id, org, project, name, tags, version, active_update, dek`

func scanStack(row interface{ Scan(...any) error }) (*Stack, error) {
	var st Stack
	var tags string
	if err := row.Scan(&st.ID, &st.Org, &st.Project, &st.Name, &tags, &st.Version, &st.ActiveUpdate, &st.DEK); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	st.Tags = map[string]string{}
	_ = json.Unmarshal([]byte(tags), &st.Tags)
	return &st, nil
}

func (s *Store) GetStack(ctx context.Context, org, project, name string) (*Stack, error) {
	return scanStack(s.db.QueryRowContext(ctx,
		`SELECT `+stackCols+` FROM stacks WHERE org=? AND project=? AND name=?`, org, project, name))
}

func (s *Store) ProjectExists(ctx context.Context, org, project string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM stacks WHERE org=? AND project=?`, org, project).Scan(&n)
	return n > 0, err
}

// CreateStack inserts a stack. If initialState is non-nil it becomes checkpoint version 1.
func (s *Store) CreateStack(ctx context.Context, st *Stack, initialState []byte) error {
	tags, _ := json.Marshal(st.Tags)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx,
		`INSERT INTO stacks(id, org, project, name, tags, version, dek, created) VALUES(?,?,?,?,?,?,?,?)`,
		st.ID, st.Org, st.Project, st.Name, string(tags), st.Version, st.DEK, time.Now().Unix())
	if err != nil {
		if isUniqueViolation(err) {
			return ErrConflict
		}
		return err
	}
	if initialState != nil {
		if _, err := tx.ExecContext(ctx, `INSERT INTO checkpoints(stack_id, version, deployment) VALUES(?,?,?)`,
			st.ID, st.Version, initialState); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) DeleteStack(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM stacks WHERE id=?`, id)
	return err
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
	if _, err := tx.ExecContext(ctx, `UPDATE stacks SET project=?, name=? WHERE id=?`, newProject, newName, id); err != nil {
		if isUniqueViolation(err) {
			return ErrConflict
		}
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT version, deployment FROM checkpoints WHERE stack_id=?`, id)
	if err != nil {
		return err
	}
	type cp struct {
		v int
		b []byte
	}
	var cps []cp
	for rows.Next() {
		var c cp
		if err := rows.Scan(&c.v, &c.b); err != nil {
			rows.Close()
			return err
		}
		cps = append(cps, c)
	}
	rows.Close()
	for _, c := range cps {
		nb, err := rewrite(c.b)
		if err != nil {
			return fmt.Errorf("rewriting checkpoint v%d: %w", c.v, err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE checkpoints SET deployment=? WHERE stack_id=? AND version=?`,
			nb, id, c.v); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) SetTags(ctx context.Context, id string, tags map[string]string) error {
	if tags == nil {
		tags = map[string]string{}
	}
	b, _ := json.Marshal(tags)
	_, err := s.db.ExecContext(ctx, `UPDATE stacks SET tags=? WHERE id=?`, string(b), id)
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
	LastKind      string // kind of the most recent non-preview update, if any
	LastStatus    string // its status
}

func (s *Store) ListStacks(ctx context.Context, f StackListFilter) ([]StackListItem, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT s.id, s.org, s.project, s.name, s.tags, s.version, s.active_update, s.dek,
		       (SELECT MAX(end_time) FROM updates u WHERE u.stack_id=s.id AND u.kind<>'preview' AND u.end_time>0),
		       (SELECT resource_count FROM updates u WHERE u.stack_id=s.id AND u.kind<>'preview' AND u.end_time>0
		          ORDER BY u.version DESC LIMIT 1),
		       COALESCE((SELECT kind || ':' || status FROM updates u WHERE u.stack_id=s.id AND u.kind<>'preview'
		          AND u.status<>'not started' ORDER BY u.version DESC, u.created DESC LIMIT 1), '')
		FROM stacks s ORDER BY s.org, s.project, s.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	allowed := map[string]bool{}
	for _, o := range f.Orgs {
		allowed[o] = true
	}
	var out []StackListItem
	for rows.Next() {
		var it StackListItem
		var tags string
		var last sql.NullInt64
		var count sql.NullInt64
		var lastOp string
		if err := rows.Scan(&it.ID, &it.Org, &it.Project, &it.Name, &tags, &it.Version, &it.ActiveUpdate, &it.DEK,
			&last, &count, &lastOp); err != nil {
			return nil, err
		}
		it.LastKind, it.LastStatus, _ = strings.Cut(lastOp, ":")
		it.Tags = map[string]string{}
		_ = json.Unmarshal([]byte(tags), &it.Tags)
		if !allowed[it.Org] || (f.Org != "" && it.Org != f.Org) || (f.Project != "" && it.Project != f.Project) {
			continue
		}
		if f.TagName != "" {
			v, ok := it.Tags[f.TagName]
			if !ok || (f.TagValue != "" && v != f.TagValue) {
				continue
			}
		}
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

// ---- checkpoints ----

// LatestCheckpoint returns the newest checkpoint at or below maxVersion (maxVersion<0 means any).
func (s *Store) LatestCheckpoint(ctx context.Context, stackID string, maxVersion int) ([]byte, int, error) {
	var b []byte
	var v int
	q := `SELECT deployment, version FROM checkpoints WHERE stack_id=? ORDER BY version DESC LIMIT 1`
	args := []any{stackID}
	if maxVersion >= 0 {
		q = `SELECT deployment, version FROM checkpoints WHERE stack_id=? AND version<=? ORDER BY version DESC LIMIT 1`
		args = append(args, maxVersion)
	}
	err := s.db.QueryRowContext(ctx, q, args...).Scan(&b, &v)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, ErrNotFound
	}
	return b, v, err
}

// ---- updates ----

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
}

const updateCols = `id, stack_id, kind, status, version, created, start_time, end_time, program, lease_hash,
	lease_expires, resource_changes, resource_count`

func scanUpdate(row interface{ Scan(...any) error }) (*Update, error) {
	var u Update
	var program, changes string
	if err := row.Scan(&u.ID, &u.StackID, &u.Kind, &u.Status, &u.Version, &u.Created, &u.StartTime, &u.EndTime,
		&program, &u.LeaseHash, &u.LeaseExpires, &changes, &u.ResourceCount); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	u.Program = json.RawMessage(program)
	if changes != "" {
		u.ResourceChanges = json.RawMessage(changes)
	}
	return &u, nil
}

func (s *Store) CreateUpdate(ctx context.Context, u *Update) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO updates(id, stack_id, kind, status, created, program) VALUES(?,?,?,?,?,?)`,
		u.ID, u.StackID, u.Kind, u.Status, time.Now().Unix(), string(u.Program))
	return err
}

func (s *Store) GetUpdate(ctx context.Context, stackID, id string) (*Update, error) {
	return scanUpdate(s.db.QueryRowContext(ctx,
		`SELECT `+updateCols+` FROM updates WHERE stack_id=? AND id=?`, stackID, id))
}

// History lists completed/running non-preview updates, newest first.
func (s *Store) History(ctx context.Context, stackID string, limit, offset int) ([]*Update, error) {
	if limit <= 0 {
		limit = -1
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+updateCols+` FROM updates
		WHERE stack_id=? AND kind<>'preview' AND status<>'not started'
		ORDER BY version DESC, created DESC LIMIT ? OFFSET ?`, stackID, limit, offset)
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
		WHERE stack_id=? AND version=? AND kind<>'preview' AND status<>'not started'
		ORDER BY created DESC LIMIT 1`, stackID, version))
}

// StartUpdate takes the stack lock for update u and issues a lease token. Previews don't bump the
// version, but they still take the lock (as Pulumi Cloud does) so they see a consistent state.
// An existing lock is honoured until its lease expires.
func (s *Store) StartUpdate(ctx context.Context, stackID, updateID string, tags map[string]string,
	lease time.Duration,
) (version int, token string, expires int64, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, "", 0, err
	}
	defer tx.Rollback()

	st, err := scanStack(tx.QueryRowContext(ctx, `SELECT `+stackCols+` FROM stacks WHERE id=?`, stackID))
	if err != nil {
		return 0, "", 0, err
	}
	u, err := scanUpdate(tx.QueryRowContext(ctx, `SELECT `+updateCols+` FROM updates WHERE id=? AND stack_id=?`,
		updateID, stackID))
	if err != nil {
		return 0, "", 0, err
	}
	if u.Status != "not started" {
		return 0, "", 0, fmt.Errorf("%w: update %s already %s", ErrConflict, updateID, u.Status)
	}
	now := time.Now()
	if st.ActiveUpdate != "" && st.ActiveUpdate != updateID {
		var leaseExp int64
		var status string
		e := tx.QueryRowContext(ctx, `SELECT lease_expires, status FROM updates WHERE id=?`, st.ActiveUpdate).
			Scan(&leaseExp, &status)
		if e == nil && status == "running" && leaseExp > now.Unix() {
			return 0, "", 0, fmt.Errorf("%w: another update is currently in progress", ErrConflict)
		}
		// Stale lock: the previous holder's lease ran out.
		if _, e := tx.ExecContext(ctx, `UPDATE updates SET status='failed', end_time=? WHERE id=? AND status='running'`,
			now.Unix(), st.ActiveUpdate); e != nil {
			return 0, "", 0, e
		}
	}

	version = st.Version
	if u.Kind != "preview" {
		version = st.Version + 1
	}
	token = randomToken("lease-")
	expires = now.Add(lease).Unix()
	if _, err := tx.ExecContext(ctx, `UPDATE updates SET status='running', version=?, start_time=?, lease_hash=?,
		lease_expires=? WHERE id=?`, version, now.Unix(), HashToken(token), expires, updateID); err != nil {
		return 0, "", 0, err
	}
	setTags := ""
	args := []any{updateID}
	if tags != nil {
		b, _ := json.Marshal(tags)
		setTags = ", tags=?"
		args = []any{updateID, string(b)}
	}
	args = append(args, stackID)
	if _, err := tx.ExecContext(ctx, `UPDATE stacks SET active_update=?`+setTags+` WHERE id=?`, args...); err != nil {
		return 0, "", 0, err
	}
	return version, token, expires, tx.Commit()
}

// RenewLease extends the update's lease; the token stays the same.
func (s *Store) RenewLease(ctx context.Context, updateID string, d time.Duration) (int64, error) {
	exp := time.Now().Add(d).Unix()
	res, err := s.db.ExecContext(ctx, `UPDATE updates SET lease_expires=? WHERE id=? AND status='running'`, exp, updateID)
	if err != nil {
		return 0, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return 0, ErrConflict
	}
	return exp, nil
}

// SaveCheckpoint stores the full deployment as the state for the update's target version.
func (s *Store) SaveCheckpoint(ctx context.Context, u *Update, deployment []byte) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO checkpoints(stack_id, version, deployment) VALUES(?,?,?)
		ON CONFLICT(stack_id, version) DO UPDATE SET deployment=excluded.deployment`, u.StackID, u.Version, deployment)
	return err
}

func (s *Store) SaveEvents(ctx context.Context, updateID string, events []json.RawMessage, seqs []int) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for i, e := range events {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO events(update_id, seq, body) VALUES(?,?,?)`,
			updateID, seqs[i], string(e)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) SetResourceChanges(ctx context.Context, updateID string, changes json.RawMessage) error {
	_, err := s.db.ExecContext(ctx, `UPDATE updates SET resource_changes=? WHERE id=?`, string(changes), updateID)
	return err
}

// CompleteUpdate finishes an update: records its status, releases the stack lock and, for
// non-preview updates, advances the stack version (failed updates still change state).
func (s *Store) CompleteUpdate(ctx context.Context, u *Update, status string, resourceCount int) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE updates SET status=?, end_time=?, lease_hash='', lease_expires=0,
		resource_count=? WHERE id=?`, status, time.Now().Unix(), resourceCount, u.ID); err != nil {
		return err
	}
	if u.Kind != "preview" {
		// Make sure the new version has a checkpoint even if the update never wrote one.
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO checkpoints(stack_id, version, deployment)
			SELECT stack_id, ?, deployment FROM checkpoints WHERE stack_id=? AND version<? ORDER BY version DESC LIMIT 1`,
			u.Version, u.StackID, u.Version); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE stacks SET version=MAX(version, ?) WHERE id=?`,
			u.Version, u.StackID); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE stacks SET active_update='' WHERE id=? AND active_update=?`,
		u.StackID, u.ID); err != nil {
		return err
	}
	return tx.Commit()
}

// ImportDeployment writes a new stack version from an imported deployment and records it as a
// completed "import" update. Fails if an update holds the lock.
func (s *Store) ImportDeployment(ctx context.Context, stackID string, deployment []byte, resourceCount int) (string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	st, err := scanStack(tx.QueryRowContext(ctx, `SELECT `+stackCols+` FROM stacks WHERE id=?`, stackID))
	if err != nil {
		return "", err
	}
	now := time.Now().Unix()
	if st.ActiveUpdate != "" {
		var exp int64
		if e := tx.QueryRowContext(ctx, `SELECT lease_expires FROM updates WHERE id=? AND status='running'`,
			st.ActiveUpdate).Scan(&exp); e == nil && exp > now {
			return "", fmt.Errorf("%w: another update is currently in progress", ErrConflict)
		}
	}
	id := NewID()
	v := st.Version + 1
	if _, err := tx.ExecContext(ctx, `INSERT INTO updates(id, stack_id, kind, status, version, created, start_time,
		end_time, resource_count) VALUES(?,?,?,?,?,?,?,?,?)`,
		id, stackID, "import", "succeeded", v, now, now, now, resourceCount); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO checkpoints(stack_id, version, deployment) VALUES(?,?,?)`,
		stackID, v, deployment); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE stacks SET version=? WHERE id=?`, v, stackID); err != nil {
		return "", err
	}
	return id, tx.Commit()
}

// CancelUpdate marks a running update cancelled and frees the lock.
func (s *Store) CancelUpdate(ctx context.Context, u *Update) error {
	return s.CompleteUpdate(ctx, u, "cancelled", u.ResourceCount)
}

func isUniqueViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

// ---- events ----

// Events returns an update's stored engine events in sequence order.
func (s *Store) Events(ctx context.Context, updateID string) ([]json.RawMessage, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT body FROM events WHERE update_id=? ORDER BY seq`, updateID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []json.RawMessage
	for rows.Next() {
		var b string
		if err := rows.Scan(&b); err != nil {
			return nil, err
		}
		out = append(out, json.RawMessage(b))
	}
	return out, rows.Err()
}

// ---- console sessions ----

// CreateSession starts a console session for user and returns the cookie value.
func (s *Store) CreateSession(ctx context.Context, user string, ttl time.Duration) (string, error) {
	id := randomToken("sess-")
	_, err := s.db.ExecContext(ctx, `INSERT INTO sessions(hash, user_login, expires) VALUES(?,?,?)`,
		HashToken(id), user, time.Now().Add(ttl).Unix())
	return id, err
}

func (s *Store) LookupSession(ctx context.Context, id string) (string, error) {
	var user string
	err := s.db.QueryRowContext(ctx, `SELECT user_login FROM sessions WHERE hash=? AND expires>?`,
		HashToken(id), time.Now().Unix()).Scan(&user)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return user, err
}

func (s *Store) DeleteSession(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE hash=? OR expires<=?`, HashToken(id), time.Now().Unix())
	return err
}

// StoredEvent is an engine event with its insertion position, used to stream events live.
type StoredEvent struct {
	Pos  int64 // SQLite rowid: increases in insertion order, even if batches arrive out of sequence order
	Body json.RawMessage
}

// EventsSince returns an update's events inserted after position after, in insertion order.
func (s *Store) EventsSince(ctx context.Context, updateID string, after int64) ([]StoredEvent, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT rowid, body FROM events WHERE update_id=? AND rowid>? ORDER BY rowid`, updateID, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StoredEvent
	for rows.Next() {
		var e StoredEvent
		var b string
		if err := rows.Scan(&e.Pos, &b); err != nil {
			return nil, err
		}
		e.Body = json.RawMessage(b)
		out = append(out, e)
	}
	return out, rows.Err()
}
