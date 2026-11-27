package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"
)

// WrappedKey is one version of a stack's data key, as stored (wrapped by Provider).
type WrappedKey struct {
	StackID  string
	Version  uint32
	Provider string
	Wrapped  []byte
	Current  bool // the stack's current version (otherwise an older one, kept for decryption)
}

// StackKeys returns every version of a stack's data key, current last.
func (s *Store) StackKeys(ctx context.Context, st *Stack) ([]WrappedKey, error) {
	var out []WrappedKey
	if st.DEKVersion > 0 {
		rows, err := s.db.QueryContext(ctx, `SELECT version, dek_provider, dek FROM stack_old_keys
			WHERE stack_id=$1 ORDER BY version`, st.ID)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			k := WrappedKey{StackID: st.ID}
			if err := rows.Scan(&k.Version, &k.Provider, &k.Wrapped); err != nil {
				return nil, err
			}
			out = append(out, k)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return append(out, WrappedKey{StackID: st.ID, Version: st.DEKVersion, Provider: st.DEKProvider,
		Wrapped: st.DEK, Current: true}), nil
}

// KeyQuery selects wrapped keys to re-wrap: those not wrapped by NotProvider, plus (if
// WrappedBefore is set) those last wrapped before that time (unix microseconds).
type KeyQuery struct {
	NotProvider   string
	WrappedBefore int64
}

// WrappedKeys lists every stack's data key versions matching q.
func (s *Store) WrappedKeys(ctx context.Context, q KeyQuery) ([]WrappedKey, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, dek_version, dek_provider, dek, true FROM stacks
		 WHERE dek_provider <> $1 OR dek_wrapped_at < $2
		UNION ALL
		SELECT stack_id, version, dek_provider, dek, false FROM stack_old_keys
		 WHERE dek_provider <> $1 OR wrapped_at < $2
		ORDER BY 1, 2`, q.NotProvider, q.WrappedBefore)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WrappedKey
	for rows.Next() {
		var k WrappedKey
		if err := rows.Scan(&k.StackID, &k.Version, &k.Provider, &k.Wrapped, &k.Current); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// ReplaceWrappedKey stores a re-wrapped data key, but only if the stack still has the old one
// (so concurrent rewraps or rotations can't lose a key). It reports whether it replaced it.
func (s *Store) ReplaceWrappedKey(ctx context.Context, old WrappedKey, provider string, wrapped []byte) (bool, error) {
	q := `UPDATE stacks SET dek=$1, dek_provider=$2, dek_wrapped_at=$3
		WHERE id=$4 AND dek_version=$5 AND dek_provider=$6 AND dek=$7`
	if !old.Current {
		q = `UPDATE stack_old_keys SET dek=$1, dek_provider=$2, wrapped_at=$3
			WHERE stack_id=$4 AND version=$5 AND dek_provider=$6 AND dek=$7`
	}
	res, err := s.db.ExecContext(ctx, q, wrapped, provider, time.Now().UnixMicro(), old.StackID, old.Version,
		old.Provider, old.Wrapped)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// RotateStackKey makes newWrapped the stack's current data key (version + 1) and keeps the
// previous one for decryption. It fails with ErrConflict if the stack's key changed meanwhile.
func (s *Store) RotateStackKey(ctx context.Context, stackID string, fromVersion uint32, newWrapped []byte,
	provider string,
) (uint32, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	st, err := lockStack(ctx, tx, stackID)
	if err != nil {
		return 0, err
	}
	if st.DEKVersion != fromVersion {
		return 0, ErrConflict
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO stack_old_keys(stack_id, version, dek, dek_provider, wrapped_at, retired)
		SELECT id, dek_version, dek, dek_provider, dek_wrapped_at, $2 FROM stacks WHERE id=$1`,
		stackID, time.Now().Unix()); err != nil {
		return 0, err
	}
	next := fromVersion + 1
	if _, err := tx.ExecContext(ctx, `UPDATE stacks SET dek=$1, dek_provider=$2, dek_version=$3, dek_wrapped_at=$4
		WHERE id=$5`, newWrapped, provider, next, time.Now().UnixMicro(), stackID); err != nil {
		return 0, err
	}
	return next, tx.Commit()
}

// KeyProviderCounts counts data key versions (current and older) by the provider that wraps them.
// An empty provider means the local key file, from before providers were recorded.
func (s *Store) KeyProviderCounts(ctx context.Context) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT p, COUNT(*) FROM (
		SELECT dek_provider AS p FROM stacks UNION ALL SELECT dek_provider FROM stack_old_keys) k GROUP BY p`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var p string
		var n int
		if err := rows.Scan(&p, &n); err != nil {
			return nil, err
		}
		out[p] = n
	}
	return out, rows.Err()
}

// RewrapCutoff is the start time (unix microseconds) of an unfinished re-wrap of every key (0 if
// none), so an
// interrupted run can resume instead of starting over.
func (s *Store) RewrapCutoff(ctx context.Context) (int64, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key='rewrap_all_cutoff'`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(v, 10, 64)
}

// SetRewrapCutoff records (or with 0, clears) the start time of a re-wrap of every key.
func (s *Store) SetRewrapCutoff(ctx context.Context, t int64) error {
	if t == 0 {
		_, err := s.db.ExecContext(ctx, `DELETE FROM settings WHERE key='rewrap_all_cutoff'`)
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO settings(key, value) VALUES('rewrap_all_cutoff', $1)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`, strconv.FormatInt(t, 10))
	return err
}
