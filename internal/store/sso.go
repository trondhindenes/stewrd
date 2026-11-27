package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// SyncSSOTeams makes login's identity-provider-managed team memberships exactly teams: it adds
// missing ones (creating teams if create is set; otherwise unknown teams are skipped) and removes
// SSO memberships of teams no longer listed. Memberships an admin set by hand are never touched.
func (s *Store) SyncSSOTeams(ctx context.Context, login string, teams []string, create bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM team_members WHERE login=$1 AND source='sso' AND NOT (team = ANY($2))`,
		login, teams); err != nil {
		return err
	}
	now := time.Now().Unix()
	for _, t := range teams {
		if !ValidName(t) {
			continue
		}
		if create {
			if _, err := tx.ExecContext(ctx, `INSERT INTO teams(name, created) VALUES($1,$2) ON CONFLICT DO NOTHING`,
				t, now); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO team_members(team, login, source)
			SELECT $1, $2, 'sso' WHERE EXISTS (SELECT 1 FROM teams WHERE name=$1)
			ON CONFLICT DO NOTHING`, t, login); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// SetUserProfile updates a user's display name and email.
func (s *Store) SetUserProfile(ctx context.Context, login, name, email string) error {
	return s.updateOne(ctx, `UPDATE users SET name=$1, email=$2 WHERE login=$3`, name, email, login)
}

// DeleteUserSessions signs a user out of the console everywhere.
func (s *Store) DeleteUserSessions(ctx context.Context, login string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE user_login=$1`, login)
	return err
}

// OIDCState is an in-flight sign-in.
type OIDCState struct {
	Nonce, Verifier, Next string
}

// SaveOIDCState stores an in-flight sign-in under state for ttl.
func (s *Store) SaveOIDCState(ctx context.Context, state string, st OIDCState, ttl time.Duration) error {
	now := time.Now()
	_, _ = s.db.ExecContext(ctx, `DELETE FROM oidc_states WHERE expires <= $1`, now.Unix())
	_, err := s.db.ExecContext(ctx, `INSERT INTO oidc_states(state_hash, nonce, verifier, next, expires)
		VALUES($1,$2,$3,$4,$5)`, HashToken(state), st.Nonce, st.Verifier, st.Next, now.Add(ttl).Unix())
	return err
}

// TakeOIDCState returns and deletes an unexpired in-flight sign-in (each state works once).
func (s *Store) TakeOIDCState(ctx context.Context, state string) (*OIDCState, error) {
	var st OIDCState
	err := s.db.QueryRowContext(ctx, `DELETE FROM oidc_states WHERE state_hash=$1 AND expires > $2
		RETURNING nonce, verifier, next`, HashToken(state), time.Now().Unix()).Scan(&st.Nonce, &st.Verifier, &st.Next)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &st, err
}
