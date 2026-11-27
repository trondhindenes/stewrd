package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// AuditEntry is one record in the audit log.
type AuditEntry struct {
	ID        int64          `json:"id"`
	Time      int64          `json:"time"`
	ActorKind string         `json:"actorKind"` // user, team, org or anonymous
	Actor     string         `json:"actor"`
	TokenID   string         `json:"tokenId,omitempty"`
	Via       string         `json:"via"` // api, console or cli
	IP        string         `json:"ip,omitempty"`
	Action    string         `json:"action"` // e.g. stack.delete, secrets.decrypt, member.role
	Target    string         `json:"target,omitempty"`
	Result    string         `json:"result"` // ok, denied or failed
	Details   map[string]any `json:"details,omitempty"`
}

// AppendAudit records an entry (ID is assigned, Time defaults to now).
func (s *Store) AppendAudit(ctx context.Context, e *AuditEntry) error {
	if e.Time == 0 {
		e.Time = time.Now().Unix()
	}
	details, err := json.Marshal(e.Details)
	if err != nil || e.Details == nil {
		details = []byte("{}")
	}
	return s.db.QueryRowContext(ctx, `INSERT INTO audit_log(time, actor_kind, actor, token_id, via, ip, action,
		target, result, details) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) RETURNING id`,
		e.Time, e.ActorKind, e.Actor, e.TokenID, e.Via, e.IP, e.Action, e.Target, e.Result, string(details)).Scan(&e.ID)
}

// AuditFilter selects audit entries. Empty fields match everything. Action matches exactly, or
// as a prefix when it ends in "." (e.g. "stack."). Results come newest first.
type AuditFilter struct {
	Actor    string
	Action   string
	Target   string
	Result   string
	Since    int64 // unix seconds, inclusive
	Until    int64 // unix seconds, exclusive
	BeforeID int64 // for paging: entries older than this ID
	Limit    int   // default 100, max 10000
}

// ListAudit returns matching entries, newest first.
func (s *Store) ListAudit(ctx context.Context, f AuditFilter) ([]AuditEntry, error) {
	var where []string
	var args []any
	add := func(cond string, v any) {
		args = append(args, v)
		where = append(where, fmt.Sprintf(cond, len(args)))
	}
	if f.Actor != "" {
		add("actor = $%d", f.Actor)
	}
	if f.Action != "" {
		if strings.HasSuffix(f.Action, ".") {
			add("starts_with(action, $%d)", f.Action)
		} else {
			add("action = $%d", f.Action)
		}
	}
	if f.Target != "" {
		add("target = $%d", f.Target)
	}
	if f.Result != "" {
		add("result = $%d", f.Result)
	}
	if f.Since > 0 {
		add("time >= $%d", f.Since)
	}
	if f.Until > 0 {
		add("time < $%d", f.Until)
	}
	if f.BeforeID > 0 {
		add("id < $%d", f.BeforeID)
	}
	if f.Limit <= 0 {
		f.Limit = 100
	}
	f.Limit = min(f.Limit, 10000)
	q := `SELECT id, time, actor_kind, actor, token_id, via, ip, action, target, result, details FROM audit_log`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	args = append(args, f.Limit)
	q += fmt.Sprintf(" ORDER BY id DESC LIMIT $%d", len(args))
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditEntry
	for rows.Next() {
		var e AuditEntry
		var details []byte
		if err := rows.Scan(&e.ID, &e.Time, &e.ActorKind, &e.Actor, &e.TokenID, &e.Via, &e.IP, &e.Action,
			&e.Target, &e.Result, &details); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(details, &e.Details)
		out = append(out, e)
	}
	return out, rows.Err()
}

// expireAudit deletes entries older than cutoff, in batches.
func (s *Store) expireAudit(ctx context.Context, cutoff time.Time) error {
	for {
		res, err := s.db.ExecContext(ctx, `DELETE FROM audit_log WHERE id IN
			(SELECT id FROM audit_log WHERE time < $1 ORDER BY id LIMIT 5000)`, cutoff.Unix())
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
	}
}

// SetOperationStarter records who started an operation (for attributing its completion).
func (s *Store) SetOperationStarter(ctx context.Context, updateID, kind, who string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE updates SET started_by_kind=$1, started_by=$2 WHERE id=$3`,
		kind, who, updateID)
	return err
}

// OperationStarter returns who started an operation.
func (s *Store) OperationStarter(ctx context.Context, updateID string) (kind, who string, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT started_by_kind, started_by FROM updates WHERE id=$1`, updateID).
		Scan(&kind, &who)
	return kind, who, err
}
