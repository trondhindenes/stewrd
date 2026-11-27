package console

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"stewrd/internal/access"
	"stewrd/internal/store"
)

// Org administration (members, roles, teams, the default access level) is for org admins.
// Access to a single stack can also be managed by anyone with Admin on that stack.

func back(w http.ResponseWriter, r *http.Request, path, flash string) {
	if flash != "" {
		path += "?msg=" + url.QueryEscape(flash)
	}
	http.Redirect(w, r, path, http.StatusSeeOther)
}

func flash(r *http.Request) string { return r.URL.Query().Get("msg") }

// ---- members ----

func (c *Console) membersPage(w http.ResponseWriter, r *http.Request, v viewer) {
	users, err := c.store.ListUsers(r.Context())
	if err != nil {
		c.serverError(w, err)
		return
	}
	def, err := c.store.DefaultAccessLevel(r.Context())
	if err != nil {
		c.serverError(w, err)
		return
	}
	c.render(w, http.StatusOK, "members", map[string]any{
		"Viewer": v, "Title": "Members", "Tab": "members", "Users": users,
		"DefaultAccess": def.String(), "Flash": flash(r),
	})
}

// addMember pre-creates a user (useful before they first sign in, or for token-only setups).
func (c *Console) addMember(w http.ResponseWriter, r *http.Request, v viewer) {
	login := strings.TrimSpace(r.FormValue("login"))
	role, err := access.ParseRole(r.FormValue("role"))
	if err != nil || !store.ValidName(login) {
		back(w, r, "/settings/members", "Enter a valid login and role.")
		return
	}
	if _, err := c.store.GetUser(r.Context(), login); err == nil {
		back(w, r, "/settings/members", login+" is already a member.")
		return
	}
	if err := c.store.CreateUser(r.Context(), login, role); err != nil {
		c.serverError(w, err)
		return
	}
	c.audit(r, v, "member.add", login, map[string]any{"role": string(role)})
	back(w, r, "/settings/members", "Added "+login+".")
}

func (c *Console) updateMember(w http.ResponseWriter, r *http.Request, v viewer) {
	login := r.PathValue("login")
	if r.FormValue("sessions") == "end" {
		if err := c.store.DeleteUserSessions(r.Context(), login); err != nil {
			c.serverError(w, err)
			return
		}
		c.audit(r, v, "member.sessions-end", login, nil)
		back(w, r, "/settings/members", "Signed "+login+" out of the console everywhere.")
		return
	}
	if roleVal := r.FormValue("role"); roleVal != "" {
		role, err := access.ParseRole(roleVal)
		if err != nil {
			back(w, r, "/settings/members", "Unknown role.")
			return
		}
		if login == v.Login && role != access.RoleAdmin {
			back(w, r, "/settings/members", "You can't remove your own admin role.")
			return
		}
		if err := c.store.SetUserRole(r.Context(), login, role); err != nil {
			c.notFoundOrError(w, r, err)
			return
		}
		c.audit(r, v, "member.role", login, map[string]any{"role": string(role)})
	}
	if dis := r.FormValue("disabled"); dis != "" {
		if login == v.Login {
			back(w, r, "/settings/members", "You can't disable yourself.")
			return
		}
		if err := c.store.SetUserDisabled(r.Context(), login, dis == "true"); err != nil {
			c.notFoundOrError(w, r, err)
			return
		}
		action := "member.enable"
		if dis == "true" {
			action = "member.disable"
		}
		c.audit(r, v, action, login, nil)
	}
	back(w, r, "/settings/members", "Updated "+login+".")
}

func (c *Console) setDefaultAccess(w http.ResponseWriter, r *http.Request, v viewer) {
	l, err := access.ParseLevel(r.FormValue("level"))
	if err != nil || l > access.Write {
		back(w, r, "/settings/members", "The default access level can be none, read or write.")
		return
	}
	if err := c.store.SetDefaultAccessLevel(r.Context(), l); err != nil {
		c.serverError(w, err)
		return
	}
	c.audit(r, v, "org.default-access", c.org, map[string]any{"level": l.String()})
	back(w, r, "/settings/members", "Default access level is now "+l.String()+".")
}

func (c *Console) notFoundOrError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, store.ErrNotFound) {
		c.notFound(w, r, "Not found")
		return
	}
	c.serverError(w, err)
}

// ---- teams ----

func (c *Console) teamsPage(w http.ResponseWriter, r *http.Request, v viewer) {
	teams, err := c.store.ListTeams(r.Context())
	if err != nil {
		c.serverError(w, err)
		return
	}
	users, err := c.store.ListUsers(r.Context())
	if err != nil {
		c.serverError(w, err)
		return
	}
	c.render(w, http.StatusOK, "teams", map[string]any{
		"Viewer": v, "Title": "Teams", "Tab": "teams", "Teams": teams, "Users": users, "Flash": flash(r),
	})
}

func (c *Console) createTeam(w http.ResponseWriter, r *http.Request, v viewer) {
	name := strings.TrimSpace(r.FormValue("name"))
	if !store.ValidName(name) {
		back(w, r, "/settings/teams", "Team names use letters, digits, '.', '_', '-' and '@'.")
		return
	}
	if err := c.store.CreateTeam(r.Context(), name); err != nil {
		c.serverError(w, err)
		return
	}
	c.audit(r, v, "team.create", name, nil)
	back(w, r, "/settings/teams", "Created team "+name+".")
}

func (c *Console) addTeamMember(w http.ResponseWriter, r *http.Request, v viewer) {
	team, login := r.PathValue("team"), strings.TrimSpace(r.FormValue("login"))
	if err := c.store.AddTeamMember(r.Context(), team, login); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			back(w, r, "/settings/teams", fmt.Sprintf("No user %q (add them under Members first).", login))
			return
		}
		c.serverError(w, err)
		return
	}
	c.audit(r, v, "team.member-add", team, map[string]any{"login": login})
	back(w, r, "/settings/teams", "")
}

func (c *Console) removeTeamMember(w http.ResponseWriter, r *http.Request, v viewer) {
	if err := c.store.RemoveTeamMember(r.Context(), r.PathValue("team"), r.PathValue("login")); err != nil {
		c.serverError(w, err)
		return
	}
	c.audit(r, v, "team.member-remove", r.PathValue("team"), map[string]any{"login": r.PathValue("login")})
	back(w, r, "/settings/teams", "")
}

func (c *Console) deleteTeam(w http.ResponseWriter, r *http.Request, v viewer) {
	if err := c.store.DeleteTeam(r.Context(), r.PathValue("team")); err != nil {
		c.serverError(w, err)
		return
	}
	c.audit(r, v, "team.delete", r.PathValue("team"), nil)
	back(w, r, "/settings/teams", "Deleted team "+r.PathValue("team")+".")
}

// ---- stack access ----

type grantRow struct {
	Kind, Name, Level string
}

func (c *Console) accessPage(w http.ResponseWriter, r *http.Request, v viewer, st stackCtx) {
	grants, err := c.store.StackGrants(r.Context(), st.ID)
	if err != nil {
		c.serverError(w, err)
		return
	}
	def, err := c.store.DefaultAccessLevel(r.Context())
	if err != nil {
		c.serverError(w, err)
		return
	}
	var rows []grantRow
	for _, g := range grants {
		rows = append(rows, grantRow{Kind: string(g.Kind), Name: g.Name, Level: g.Level.String()})
	}
	data := c.basePage(v, st, "access")
	data["Grants"] = rows
	data["DefaultAccess"] = def.String()
	data["Flash"] = flash(r)
	c.render(w, http.StatusOK, "access", data)
}

func (c *Console) setAccess(w http.ResponseWriter, r *http.Request, v viewer, st stackCtx) {
	if !st.CanManageAccess() {
		c.forbidden(w, v, "You need admin access to this stack to change who can use it.")
		return
	}
	kind := access.GrantKind(r.FormValue("kind"))
	name := strings.TrimSpace(r.FormValue("name"))
	level, err := access.ParseLevel(r.FormValue("level"))
	page := st.Path + "/access"
	if err != nil || (kind != access.UserGrant && kind != access.TeamGrant) || !store.ValidName(name) {
		back(w, r, page, "Choose a user or team and an access level.")
		return
	}
	if kind == access.UserGrant && name == v.Login && level < access.Admin && !v.IsAdmin() {
		back(w, r, page, "You can't lower your own access; ask another admin.")
		return
	}
	if err := c.store.SetStackAccess(r.Context(), st.ID, kind, name, level); err != nil {
		c.serverError(w, err)
		return
	}
	c.audit(r, v, "stack.access", strings.TrimPrefix(st.Path, "/"),
		map[string]any{"kind": string(kind), "name": name, "level": level.String()})
	back(w, r, page, "")
}
