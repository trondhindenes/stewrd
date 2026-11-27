package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"time"

	"stewrd/internal/access"
)

// ---- users ----

// User is a person who signs in to the installation.
type User struct {
	Login    string
	Name     string
	Email    string
	Role     access.Role
	Disabled bool
	Teams    []string
}

// Subject is who the user is for access decisions.
func (u *User) Subject() access.Subject {
	return access.Subject{Login: u.Login, Role: u.Role, Teams: u.Teams}
}

var nameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@-]{0,99}$`)

// ValidName reports whether s is acceptable as a user login or team name.
func ValidName(s string) bool { return nameRe.MatchString(s) }

// CreateUser creates a user with role, or sets the role of an existing one.
func (s *Store) CreateUser(ctx context.Context, login string, role access.Role) error {
	if !ValidName(login) {
		return fmt.Errorf("invalid login %q", login)
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO users(login, role, created) VALUES($1,$2,$3)
		ON CONFLICT(login) DO UPDATE SET role=excluded.role`, login, string(role), time.Now().Unix())
	return err
}

// EnsureUser creates login as a member if it doesn't exist yet, leaving existing users alone.
func (s *Store) EnsureUser(ctx context.Context, login string) error {
	if !ValidName(login) {
		return fmt.Errorf("invalid login %q", login)
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO users(login, created) VALUES($1,$2) ON CONFLICT DO NOTHING`,
		login, time.Now().Unix())
	return err
}

// GetUser returns a user with their teams.
func (s *Store) GetUser(ctx context.Context, login string) (*User, error) {
	var u User
	var role string
	err := s.db.QueryRowContext(ctx, `SELECT login, name, email, role, disabled FROM users WHERE login=$1`, login).
		Scan(&u.Login, &u.Name, &u.Email, &role, &u.Disabled)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	u.Role = access.Role(role)
	rows, err := s.db.QueryContext(ctx, `SELECT team FROM team_members WHERE login=$1 ORDER BY team`, login)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		u.Teams = append(u.Teams, t)
	}
	return &u, rows.Err()
}

// ListUsers returns every user, with their teams.
func (s *Store) ListUsers(ctx context.Context) ([]User, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT u.login, u.name, u.email, u.role, u.disabled,
		COALESCE(array_agg(m.team ORDER BY m.team) FILTER (WHERE m.team IS NOT NULL), '{}')
		FROM users u LEFT JOIN team_members m ON m.login = u.login
		GROUP BY u.login ORDER BY u.login`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		var u User
		var role string
		var teams []string
		if err := rows.Scan(&u.Login, &u.Name, &u.Email, &role, &u.Disabled, &teams); err != nil {
			return nil, err
		}
		u.Role, u.Teams = access.Role(role), teams
		out = append(out, u)
	}
	return out, rows.Err()
}

// SetUserRole changes a user's role.
func (s *Store) SetUserRole(ctx context.Context, login string, role access.Role) error {
	return s.updateOne(ctx, `UPDATE users SET role=$1 WHERE login=$2`, string(role), login)
}

// SetUserDisabled disables or re-enables a user. A disabled user can't sign in or use any token,
// and disabling ends their console sessions.
func (s *Store) SetUserDisabled(ctx context.Context, login string, disabled bool) error {
	if err := s.updateOne(ctx, `UPDATE users SET disabled=$1 WHERE login=$2`, disabled, login); err != nil {
		return err
	}
	if disabled {
		return s.DeleteUserSessions(ctx, login)
	}
	return nil
}

func (s *Store) updateOne(ctx context.Context, q string, args ...any) error {
	res, err := s.db.ExecContext(ctx, q, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ---- teams ----

// Team is a named group of users.
type Team struct {
	Name    string
	Members []string
}

// CreateTeam creates a team (no-op if it exists).
func (s *Store) CreateTeam(ctx context.Context, name string) error {
	if !ValidName(name) {
		return fmt.Errorf("invalid team name %q", name)
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO teams(name, created) VALUES($1,$2) ON CONFLICT DO NOTHING`,
		name, time.Now().Unix())
	return err
}

// DeleteTeam deletes a team and its stack access.
func (s *Store) DeleteTeam(ctx context.Context, name string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM stack_access WHERE kind='team' AND name=$1`, name); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM teams WHERE name=$1`, name); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) AddTeamMember(ctx context.Context, team, login string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO team_members(team, login) VALUES($1,$2) ON CONFLICT DO NOTHING`,
		team, login)
	if err != nil && isForeignKeyViolation(err) {
		return ErrNotFound
	}
	return err
}

func (s *Store) RemoveTeamMember(ctx context.Context, team, login string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM team_members WHERE team=$1 AND login=$2`, team, login)
	return err
}

// ListTeams returns every team with its members.
func (s *Store) ListTeams(ctx context.Context) ([]Team, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT t.name,
		COALESCE(array_agg(m.login ORDER BY m.login) FILTER (WHERE m.login IS NOT NULL), '{}')
		FROM teams t LEFT JOIN team_members m ON m.team = t.name GROUP BY t.name ORDER BY t.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Team
	for rows.Next() {
		var t Team
		if err := rows.Scan(&t.Name, &t.Members); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ---- stack access ----

// SetStackAccess gives a user or team an access level on a stack; access.None removes it.
func (s *Store) SetStackAccess(ctx context.Context, stackID string, kind access.GrantKind, name string, level access.Level) error {
	if level == access.None {
		_, err := s.db.ExecContext(ctx, `DELETE FROM stack_access WHERE stack_id=$1 AND kind=$2 AND name=$3`,
			stackID, string(kind), name)
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO stack_access(stack_id, kind, name, level) VALUES($1,$2,$3,$4)
		ON CONFLICT(stack_id, kind, name) DO UPDATE SET level=excluded.level`,
		stackID, string(kind), name, level.String())
	return err
}

// StackGrants returns the access grants on one stack.
func (s *Store) StackGrants(ctx context.Context, stackID string) ([]access.Grant, error) {
	all, err := s.grants(ctx, `WHERE stack_id=$1`, stackID)
	return all[stackID], err
}

// AllGrants returns every stack's access grants, keyed by stack ID.
func (s *Store) AllGrants(ctx context.Context) (map[string][]access.Grant, error) {
	return s.grants(ctx, ``)
}

func (s *Store) grants(ctx context.Context, where string, args ...any) (map[string][]access.Grant, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT stack_id, kind, name, level FROM stack_access `+where+
		` ORDER BY kind, name`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]access.Grant{}
	for rows.Next() {
		var id, kind, name, lvl string
		if err := rows.Scan(&id, &kind, &name, &lvl); err != nil {
			return nil, err
		}
		l, err := access.ParseLevel(lvl)
		if err != nil {
			return nil, err
		}
		out[id] = append(out[id], access.Grant{Kind: access.GrantKind(kind), Name: name, Level: l})
	}
	return out, rows.Err()
}

// ---- org settings ----

// DefaultAccessLevel is the access level every member has on stacks they have no grant for.
func (s *Store) DefaultAccessLevel(ctx context.Context) (access.Level, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key='default_access_level'`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return access.Read, nil
	}
	if err != nil {
		return access.None, err
	}
	return access.ParseLevel(v)
}

// SetDefaultAccessLevel sets the default access level (None, Read or Write; Admin isn't allowed).
func (s *Store) SetDefaultAccessLevel(ctx context.Context, l access.Level) error {
	if l > access.Write {
		return errors.New("the default access level can be none, read or write")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO settings(key, value) VALUES('default_access_level', $1)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`, l.String())
	return err
}
