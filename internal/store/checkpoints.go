package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

// Checkpoints: Postgres holds one metadata row per stack version; the contents live in the blob
// store under a key that includes their hash, so an object is never rewritten once it exists.
// Several versions may share one object (e.g. a refresh that changed nothing).

func objectKey(stackID string, version int, data []byte) (key, sum string) {
	h := sha256.Sum256(data)
	sum = hex.EncodeToString(h[:])
	return fmt.Sprintf("stacks/%s/%d-%s.json", stackID, version, sum[:16]), sum
}

// putCheckpoint writes data as the checkpoint for (stackID, version): first the object, then the
// metadata row (inside tx). If the transaction later fails, the object is left unreferenced;
// `stewrd check` reports such objects.
func (s *Store) putCheckpoint(ctx context.Context, tx *sql.Tx, stackID string, version int, data []byte) error {
	key, sum := objectKey(stackID, version, data)
	if err := s.blobs.Put(ctx, key, data); err != nil {
		return fmt.Errorf("writing checkpoint object: %w", err)
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO checkpoints(stack_id, version, object_key, size, sha256)
		VALUES($1,$2,$3,$4,$5)
		ON CONFLICT(stack_id, version) DO UPDATE
		SET object_key=excluded.object_key, size=excluded.size, sha256=excluded.sha256, deployment=NULL`,
		stackID, version, key, len(data), sum)
	return err
}

// readCheckpoint loads a checkpoint row's contents.
func (s *Store) readCheckpoint(ctx context.Context, inline []byte, key sql.NullString) ([]byte, error) {
	if !key.Valid {
		return inline, nil
	}
	b, err := s.blobs.Get(ctx, key.String)
	if err != nil {
		return nil, fmt.Errorf("reading checkpoint object %s: %w", key.String, err)
	}
	return b, nil
}

// LatestCheckpoint returns the newest checkpoint at or below maxVersion (maxVersion<0 means any).
func (s *Store) LatestCheckpoint(ctx context.Context, stackID string, maxVersion int) ([]byte, int, error) {
	if maxVersion < 0 {
		maxVersion = 1<<31 - 1
	}
	var inline []byte
	var key sql.NullString
	var v int
	err := s.db.QueryRowContext(ctx, `SELECT deployment, object_key, version FROM checkpoints
		WHERE stack_id=$1 AND version<=$2 ORDER BY version DESC LIMIT 1`, stackID, maxVersion).Scan(&inline, &key, &v)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, ErrNotFound
	}
	if err != nil {
		return nil, 0, err
	}
	b, err := s.readCheckpoint(ctx, inline, key)
	return b, v, err
}

// SaveCheckpoint records the operation's latest in-progress checkpoint.
func (s *Store) SaveCheckpoint(ctx context.Context, u *Update, deployment []byte) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO checkpoint_drafts(update_id, deployment, updated) VALUES($1,$2,$3)
		ON CONFLICT(update_id) DO UPDATE SET deployment=excluded.deployment, updated=excluded.updated`,
		u.ID, deployment, time.Now().Unix())
	return err
}

// finalize turns an operation's draft into the checkpoint for its version. Without a draft the
// version inherits the previous version's checkpoint. Called with the stack row locked. It
// returns object keys that may have become unused; pass them to collect after the transaction
// commits (deleting earlier would lose data if the transaction rolled back).
func (s *Store) finalize(ctx context.Context, tx *sql.Tx, updateID, stackID string, version int) ([]string, error) {
	var draft []byte
	err := tx.QueryRowContext(ctx, `SELECT deployment FROM checkpoint_drafts WHERE update_id=$1`, updateID).Scan(&draft)
	switch {
	case err == nil:
		if err := s.putCheckpoint(ctx, tx, stackID, version, draft); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM checkpoint_drafts WHERE update_id=$1`, updateID); err != nil {
			return nil, err
		}
	case errors.Is(err, sql.ErrNoRows):
		if _, err := tx.ExecContext(ctx, `INSERT INTO checkpoints(stack_id, version, deployment, object_key, size, sha256)
			SELECT stack_id, $1, deployment, object_key, size, sha256 FROM checkpoints
			WHERE stack_id=$2 AND version<$1 ORDER BY version DESC LIMIT 1
			ON CONFLICT DO NOTHING`, version, stackID); err != nil {
			return nil, err
		}
	default:
		return nil, err
	}
	return s.prune(ctx, tx, stackID)
}

// prune drops checkpoint rows beyond the newest KeepVersions versions (0 keeps everything) and
// returns their object keys.
func (s *Store) prune(ctx context.Context, tx *sql.Tx, stackID string) ([]string, error) {
	if s.keepVersions <= 0 {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx, `DELETE FROM checkpoints WHERE stack_id=$1 AND version <=
		(SELECT MAX(version) FROM checkpoints WHERE stack_id=$1) - $2
		RETURNING object_key`, stackID, s.keepVersions)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var k sql.NullString
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		if k.Valid {
			keys = append(keys, k.String)
		}
	}
	return keys, rows.Err()
}

// collect deletes the objects in keys that no checkpoint row refers to. It runs after commit, and
// failures are only logged by callers: an undeleted object is garbage, not lost data.
func (s *Store) collect(ctx context.Context, keys []string) error {
	seen := map[string]bool{}
	var firstErr error
	for _, k := range keys {
		if seen[k] {
			continue
		}
		seen[k] = true
		var used bool
		if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM checkpoints WHERE object_key=$1)`, k).
			Scan(&used); err != nil {
			return err
		}
		if !used {
			if err := s.blobs.Delete(ctx, k); err != nil && firstErr == nil {
				firstErr = fmt.Errorf("deleting checkpoint object %s: %w", k, err)
			}
		}
	}
	return firstErr
}

// ErrHashMismatch means applying a checkpoint delta didn't produce the text the CLI expected.
var ErrHashMismatch = errors.New("checkpoint hash mismatch")

// SaveCheckpointVerbatim records the operation's latest checkpoint exactly as the CLI sent it,
// with the CLI's sequence number (the base for later deltas).
func (s *Store) SaveCheckpointVerbatim(ctx context.Context, u *Update, raw []byte, seq int) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO checkpoint_drafts(update_id, deployment, updated, seq)
		VALUES($1,$2,$3,$4)
		ON CONFLICT(update_id) DO UPDATE SET deployment=excluded.deployment, updated=excluded.updated, seq=excluded.seq`,
		u.ID, raw, time.Now().Unix(), seq)
	return err
}

// ApplyCheckpointDelta applies a delta to the operation's last saved checkpoint text. apply
// computes the new text from the base; the result must hash (SHA-256, hex) to hash. A request
// whose sequence number was already applied is accepted if the saved text already has that hash
// (a retry), and rejected otherwise. Errors: ErrNotFound (no base yet), ErrHashMismatch, and
// ErrConflict (out of sequence).
func (s *Store) ApplyCheckpointDelta(ctx context.Context, u *Update, seq int, hash string,
	apply func(base []byte) ([]byte, error),
) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var base []byte
	var baseSeq int
	err = tx.QueryRowContext(ctx, `SELECT deployment, seq FROM checkpoint_drafts WHERE update_id=$1 FOR UPDATE`, u.ID).
		Scan(&base, &baseSeq)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	sumHex := func(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
	if seq <= baseSeq {
		if sumHex(base) == hash {
			return nil // already applied
		}
		return ErrConflict
	}
	next, err := apply(base)
	if err != nil {
		return err
	}
	if sumHex(next) != hash {
		return ErrHashMismatch
	}
	if _, err := tx.ExecContext(ctx, `UPDATE checkpoint_drafts SET deployment=$1, seq=$2, updated=$3 WHERE update_id=$4`,
		next, seq, time.Now().Unix(), u.ID); err != nil {
		return err
	}
	return tx.Commit()
}
