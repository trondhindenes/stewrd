package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"stewrd/internal/access"
	"stewrd/internal/tokens"
)

// Token is an access token's metadata. The token itself is never stored, only its hash.
type Token struct {
	ID    string
	Kind  tokens.Kind
	Owner string // the user (personal), team (team) or org (org) it acts as
	Name  string
	// Level caps what the token may do (personal and team tokens), or is its access level on
	// every stack (org tokens).
	Level access.Level
	// Stacks, if non-empty, limits the token to these projects ("web") or stacks ("web/dev").
	Stacks     []string
	Created    int64
	Expires    int64 // unix seconds; 0 = never
	LastUsed   int64
	LastUsedIP string
	CreatedBy  string
}

const tokenCols = `id, kind, owner, name, level, stacks, created, COALESCE(expires, 0), COALESCE(last_used, 0),
	last_used_ip, created_by`

func scanToken(row scanner) (*Token, error) {
	var t Token
	var kind, level string
	if err := row.Scan(&t.ID, &kind, &t.Owner, &t.Name, &level, &t.Stacks, &t.Created, &t.Expires, &t.LastUsed,
		&t.LastUsedIP, &t.CreatedBy); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	t.Kind = tokens.Kind(kind)
	l, err := access.ParseLevel(level)
	if err != nil {
		return nil, err
	}
	t.Level = l
	return &t, nil
}

func nullableExpiry(e int64) any {
	if e == 0 {
		return nil
	}
	return e
}

// CreateAccessToken stores a new token described by t (ID, Created and the secret are filled in)
// and returns the token value, which is shown once and never stored.
func (s *Store) CreateAccessToken(ctx context.Context, t *Token) (string, error) {
	if t.Kind == tokens.Personal {
		if err := s.EnsureUser(ctx, t.Owner); err != nil {
			return "", err
		}
	}
	value := tokens.Generate(t.Kind)
	t.ID = NewID()[:18]
	t.Created = time.Now().Unix()
	if t.Stacks == nil {
		t.Stacks = []string{}
	}
	if t.Level == access.None {
		t.Level = access.Admin
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO tokens(hash, id, kind, owner, name, level, stacks, created, expires,
		created_by) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		HashToken(value), t.ID, string(t.Kind), t.Owner, t.Name, t.Level.String(), t.Stacks, t.Created,
		nullableExpiry(t.Expires), t.CreatedBy)
	if err != nil {
		return "", err
	}
	return value, nil
}

// CreateToken creates a personal token for user without a cap or expiry and returns its value.
func (s *Store) CreateToken(ctx context.Context, user, name string) (string, error) {
	return s.CreateAccessToken(ctx, &Token{Kind: tokens.Personal, Owner: user, Name: name})
}

// AddToken stores a caller-chosen value as a personal token (to seed a known bootstrap token for
// tests or CI). The user is created as a member if they don't exist yet.
func (s *Store) AddToken(ctx context.Context, user, name, value string) error {
	if err := s.EnsureUser(ctx, user); err != nil {
		return err
	}
	h := HashToken(value)
	_, err := s.db.ExecContext(ctx, `INSERT INTO tokens(hash, id, kind, owner, name, created)
		VALUES($1, $2, 'personal', $3, $4, $5)
		ON CONFLICT(hash) DO UPDATE SET owner=excluded.owner, name=excluded.name, kind='personal'`,
		h, h[:16], user, name, time.Now().Unix())
	return err
}

func (s *Store) CountTokens(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tokens`).Scan(&n)
	return n, err
}

// LookupAccessToken finds an unexpired token by its value and records its use. Tokens in
// stewrd's format with a bad checksum are rejected without a database lookup; other values are
// looked up as they are (bootstrap tokens may be any string).
func (s *Store) LookupAccessToken(ctx context.Context, value, ip string) (*Token, error) {
	if _, err := tokens.Parse(value); err != nil && looksLikeStewrdToken(value) {
		return nil, ErrNotFound
	}
	h := HashToken(value)
	now := time.Now().Unix()
	t, err := scanToken(s.db.QueryRowContext(ctx, `SELECT `+tokenCols+` FROM tokens
		WHERE hash=$1 AND (expires IS NULL OR expires > $2)`, h, now))
	if err != nil {
		return nil, err
	}
	// Record use at most once a minute, so busy CI tokens don't cause a write per request.
	if now-t.LastUsed >= 60 || t.LastUsedIP != ip {
		_, _ = s.db.ExecContext(ctx, `UPDATE tokens SET last_used=$1, last_used_ip=$2 WHERE hash=$3`, now, ip, h)
	}
	return t, nil
}

func looksLikeStewrdToken(v string) bool {
	return len(v) > 9 && v[:7] == "stewrd_" && v[8] == '_'
}

// ListTokens returns the tokens of one kind and owner, newest first.
func (s *Store) ListTokens(ctx context.Context, kind tokens.Kind, owner string) ([]Token, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+tokenCols+` FROM tokens WHERE kind=$1 AND owner=$2
		ORDER BY created DESC`, string(kind), owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Token
	for rows.Next() {
		t, err := scanToken(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

// RevokeToken deletes a token, if it has the given kind and owner. Every server checks tokens
// against the database on each request, so revocation takes effect everywhere at once.
func (s *Store) RevokeToken(ctx context.Context, id string, kind tokens.Kind, owner string) error {
	return s.updateOne(ctx, `DELETE FROM tokens WHERE id=$1 AND kind=$2 AND owner=$3`, id, string(kind), owner)
}

// TokenMaxLifetime is the longest lifetime a new token may have (0 = unlimited).
func (s *Store) TokenMaxLifetime(ctx context.Context) (time.Duration, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key='token_max_lifetime_seconds'`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	n, err := strconv.ParseInt(v, 10, 64)
	return time.Duration(n) * time.Second, err
}

// SetTokenMaxLifetime sets the maximum lifetime of new tokens (0 = unlimited).
func (s *Store) SetTokenMaxLifetime(ctx context.Context, d time.Duration) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO settings(key, value) VALUES('token_max_lifetime_seconds', $1)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`, strconv.FormatInt(int64(d/time.Second), 10))
	return err
}

// TeamExists reports whether a team exists.
func (s *Store) TeamExists(ctx context.Context, name string) (bool, error) {
	var ok bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM teams WHERE name=$1)`, name).Scan(&ok)
	return ok, err
}

// PrepareToken validates a request for a new token and applies the org's maximum lifetime. level
// is "read", "write", "admin" or "" (no cap; not allowed for org tokens). stacks limits the token
// to projects ("web") or stacks ("web/dev"). expires is a unix time, 0 for none.
func (s *Store) PrepareToken(ctx context.Context, kind tokens.Kind, owner, createdBy, name, level string,
	stacks []string, expires int64,
) (*Token, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 100 {
		return nil, errors.New("give the token a name (up to 100 characters)")
	}
	lvl := access.Admin
	if level != "" {
		l, err := access.ParseLevel(level)
		if err != nil || l == access.None {
			return nil, errors.New("level must be read, write or admin")
		}
		lvl = l
	} else if kind == tokens.Org {
		return nil, errors.New("org tokens need an explicit level: read, write or admin")
	}
	scope := []string{}
	for _, sc := range stacks {
		sc = strings.TrimSpace(sc)
		if sc == "" {
			continue
		}
		if strings.Count(sc, "/") > 1 {
			return nil, fmt.Errorf("stack scope %q must be a project or project/stack", sc)
		}
		scope = append(scope, sc)
	}
	now := time.Now()
	if expires != 0 && expires <= now.Unix() {
		return nil, errors.New("the expiry must be in the future")
	}
	maxLife, err := s.TokenMaxLifetime(ctx)
	if err != nil {
		return nil, err
	}
	if maxLife > 0 {
		limit := now.Add(maxLife).Unix()
		if expires == 0 {
			expires = limit
		} else if expires > limit {
			return nil, fmt.Errorf("tokens may live at most %d days", int(maxLife.Hours()/24))
		}
	}
	return &Token{Kind: kind, Owner: owner, Name: name, Level: lvl, Stacks: scope, Expires: expires,
		CreatedBy: createdBy}, nil
}
