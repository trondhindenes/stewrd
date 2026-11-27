package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sort"

	"stewrd/internal/blob"
)

// CheckOptions controls Check.
type CheckOptions struct {
	// Verify reads every checkpoint object and compares its SHA-256 with the metadata (slow on a
	// big installation). Without it only the objects' presence is checked.
	Verify bool
}

// CheckpointRef is one checkpoint row: a stack version and its object.
type CheckpointRef struct {
	Stack   string `json:"stack"` // org/project/stack
	Version int    `json:"version"`
	Key     string `json:"key"`
}

// CheckReport is the result of Check.
type CheckReport struct {
	Checked  int             `json:"checked"`  // checkpoint rows that point at an object
	Missing  []CheckpointRef `json:"missing"`  // rows whose object doesn't exist: that version is lost
	Corrupt  []CheckpointRef `json:"corrupt"`  // objects whose contents don't match the recorded hash (Verify only)
	Orphaned []string        `json:"orphaned"` // objects no row refers to: harmless garbage
}

// Problems reports whether metadata points at missing or corrupt objects. Orphaned objects alone
// aren't a problem (e.g. an operation that failed after writing its object, or one finishing
// while the check runs).
func (r CheckReport) Problems() bool { return len(r.Missing) > 0 || len(r.Corrupt) > 0 }

// Check compares the checkpoint metadata in Postgres with the objects in the checkpoint store,
// e.g. after restoring both from backups taken at slightly different times.
func (s *Store) Check(ctx context.Context, opts CheckOptions) (CheckReport, error) {
	var rep CheckReport
	listed, err := s.blobs.List(ctx, "stacks/")
	if err != nil {
		return rep, err
	}
	exists := make(map[string]bool, len(listed))
	for _, k := range listed {
		exists[k] = true
	}
	rows, err := s.db.QueryContext(ctx, `SELECT s.org || '/' || s.project || '/' || s.name, c.version, c.object_key, c.sha256
		FROM checkpoints c JOIN stacks s ON s.id = c.stack_id
		WHERE c.object_key IS NOT NULL ORDER BY 1, 2`)
	if err != nil {
		return rep, err
	}
	defer rows.Close()
	referenced := map[string]bool{}
	type row struct {
		ref CheckpointRef
		sum string
	}
	var all []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.ref.Stack, &r.ref.Version, &r.ref.Key, &r.sum); err != nil {
			return rep, err
		}
		all = append(all, r)
	}
	if err := rows.Err(); err != nil {
		return rep, err
	}
	verified := map[string]bool{} // objects shared by several versions are read once
	for _, r := range all {
		rep.Checked++
		referenced[r.ref.Key] = true
		if !exists[r.ref.Key] {
			rep.Missing = append(rep.Missing, r.ref)
			continue
		}
		if !opts.Verify || r.sum == "" {
			continue
		}
		ok, seen := verified[r.ref.Key]
		if !seen {
			b, err := s.blobs.Get(ctx, r.ref.Key)
			switch {
			case errors.Is(err, blob.ErrNotFound): // deleted since the listing
				rep.Missing = append(rep.Missing, r.ref)
				continue
			case err != nil:
				return rep, err
			}
			h := sha256.Sum256(b)
			ok = hex.EncodeToString(h[:]) == r.sum
			verified[r.ref.Key] = ok
		}
		if !ok {
			rep.Corrupt = append(rep.Corrupt, r.ref)
		}
	}
	for _, k := range listed {
		if !referenced[k] {
			rep.Orphaned = append(rep.Orphaned, k)
		}
	}
	sort.Strings(rep.Orphaned)
	return rep, nil
}
