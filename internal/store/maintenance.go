package store

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"time"
)

// Retention says how long engine events are kept, by operation kind. Zero keeps them forever.
// Operation history, change counts and resource counts are kept regardless; only the step-by-step
// timeline is deleted.
type Retention struct {
	Previews   time.Duration
	Operations time.Duration // every operation except previews: update, refresh, destroy, import
	// Audit is how long audit log entries are kept. Zero keeps them forever.
	Audit time.Duration
}

// maintenanceLock is the advisory lock key that keeps maintenance to one app server at a time.
const maintenanceLock = 0x5354455752440002

// Maintain creates upcoming event partitions and applies retention as of now. When several app
// servers share the database, only one runs it at a time; the others return immediately.
func (s *Store) Maintain(ctx context.Context, now time.Time, r Retention) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	var got bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1)`, maintenanceLock).Scan(&got); err != nil {
		return err
	}
	if !got {
		return nil
	}
	defer conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock($1)`, maintenanceLock) //nolint:errcheck

	if err := s.ensurePartitions(ctx, now); err != nil {
		return err
	}
	if r.Previews > 0 {
		if err := s.expireEvents(ctx, `kind = 'preview'`, now.Add(-r.Previews)); err != nil {
			return err
		}
	}
	if r.Operations > 0 {
		if err := s.expireEvents(ctx, `kind <> 'preview'`, now.Add(-r.Operations)); err != nil {
			return err
		}
	}
	if r.Audit > 0 {
		if err := s.expireAudit(ctx, now.Add(-r.Audit)); err != nil {
			return err
		}
	}
	// A month older than both retention periods only holds expired events: drop it whole.
	if r.Previews > 0 && r.Operations > 0 {
		return s.dropPartitionsBefore(ctx, now.Add(-max(r.Previews, r.Operations)))
	}
	return nil
}

func monthStart(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// ensurePartitions creates the partitions for the month of now and the two after it, so events
// never fall into the default partition (which would block creating that month's partition).
func (s *Store) ensurePartitions(ctx context.Context, now time.Time) error {
	m := monthStart(now)
	for i := 0; i < 3; i++ {
		from, to := m.AddDate(0, i, 0), m.AddDate(0, i+1, 0)
		name := fmt.Sprintf("events_%04d_%02d", from.Year(), int(from.Month()))
		q := fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s PARTITION OF events FOR VALUES FROM (%d) TO (%d)`,
			name, from.Unix(), to.Unix())
		if _, err := s.db.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("creating event partition %s: %w", name, err)
		}
	}
	return nil
}

// expireEvents deletes the events of operations matching kindCond that were created before
// cutoff, in batches, marking each operation as expired first.
func (s *Store) expireEvents(ctx context.Context, kindCond string, cutoff time.Time) error {
	for {
		rows, err := s.db.QueryContext(ctx, `UPDATE updates SET events_expired = true
			WHERE id IN (SELECT id FROM updates WHERE `+kindCond+` AND created < $1
			             AND event_pos > 0 AND NOT events_expired LIMIT 200)
			RETURNING id`, cutoff.Unix())
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		rows.Close()
		if len(ids) == 0 {
			return nil
		}
		if _, err := s.db.ExecContext(ctx, `DELETE FROM events WHERE update_id = ANY($1)`, ids); err != nil {
			return err
		}
	}
}

var partitionName = regexp.MustCompile(`^events_(\d{4})_(\d{2})$`)

// dropPartitionsBefore drops monthly partitions that end at or before cutoff.
func (s *Store) dropPartitionsBefore(ctx context.Context, cutoff time.Time) error {
	rows, err := s.db.QueryContext(ctx, `SELECT c.relname FROM pg_inherits i
		JOIN pg_class c ON c.oid = i.inhrelid JOIN pg_class p ON p.oid = i.inhparent
		WHERE p.relname = 'events'`)
	if err != nil {
		return err
	}
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return err
		}
		names = append(names, n)
	}
	rows.Close()
	for _, n := range names {
		m := partitionName.FindStringSubmatch(n)
		if m == nil {
			continue // events_default and anything unexpected
		}
		y, _ := strconv.Atoi(m[1])
		mo, _ := strconv.Atoi(m[2])
		from := time.Date(y, time.Month(mo), 1, 0, 0, 0, 0, time.UTC)
		to := from.AddDate(0, 1, 0)
		if to.After(cutoff) {
			continue
		}
		if err := s.dropPartition(ctx, n, from, to); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) dropPartition(ctx context.Context, name string, from, to time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE updates SET events_expired = true
		WHERE created >= $1 AND created < $2 AND event_pos > 0`, from.Unix(), to.Unix()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE `+name); err != nil {
		return fmt.Errorf("dropping event partition %s: %w", name, err)
	}
	return tx.Commit()
}
