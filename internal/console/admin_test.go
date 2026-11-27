package console

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"stewrd/internal/access"
	"stewrd/internal/store"
	"stewrd/internal/tokens"
)

// signIn returns a client with a console session for token.
func signIn(t *testing.T, f *fixture, token string) *http.Client {
	t.Helper()
	c := client(t)
	resp, err := c.PostForm(f.srv.URL+"/login", url.Values{"token": {token}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("sign-in with %s: %d", token, resp.StatusCode)
	}
	return c
}

func post(t *testing.T, c *http.Client, u string, form url.Values) int {
	t.Helper()
	resp, err := c.PostForm(u, form)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func (f *fixture) addUser(t *testing.T, login string, role access.Role) string {
	t.Helper()
	ctx := context.Background()
	if err := f.st.CreateUser(ctx, login, role); err != nil {
		t.Fatal(err)
	}
	tok := "tok-" + login
	if err := f.st.AddToken(ctx, login, "test", tok); err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestMembersCannotUseAdminPages(t *testing.T) {
	f := setupFixture(t, Options{})
	alice := signIn(t, f, "tok-alice") // a member
	for _, p := range []string{"/settings/members", "/settings/teams"} {
		if code, _ := get(t, alice, f.srv.URL+p); code != http.StatusForbidden {
			t.Errorf("GET %s as member: %d, want 403", p, code)
		}
	}
	if code := post(t, alice, f.srv.URL+"/settings/members/alice", url.Values{"role": {"admin"}}); code != http.StatusForbidden {
		t.Errorf("member promoting themselves: %d, want 403", code)
	}
	if code := post(t, alice, f.srv.URL+"/acme/web/dev/access", url.Values{"kind": {"user"}, "name": {"alice"}, "level": {"admin"}}); code != http.StatusForbidden {
		t.Errorf("reader granting themselves admin: %d, want 403", code)
	}
}

func TestAdminsManageMembersTeamsAndStackAccess(t *testing.T) {
	f := setupFixture(t, Options{})
	admin := signIn(t, f, f.addUser(t, "root", access.RoleAdmin))
	bobTok := f.addUser(t, "bob", access.RoleMember)
	bob := signIn(t, f, bobTok)

	// Nobody but admins and explicit grants can see stacks.
	if code := post(t, admin, f.srv.URL+"/settings/default-access", url.Values{"level": {"none"}}); code != http.StatusSeeOther {
		t.Fatalf("set default access: %d", code)
	}
	if _, body := get(t, bob, f.srv.URL+"/acme"); strings.Contains(body, "/acme/web/dev") {
		t.Fatal("bob sees dev with default access none")
	}
	if code, _ := get(t, bob, f.srv.URL+"/acme/web/dev"); code != http.StatusNotFound {
		t.Fatalf("bob opens dev without access: %d, want 404", code)
	}

	// A team with write access to dev, with bob in it.
	if code := post(t, admin, f.srv.URL+"/settings/teams", url.Values{"name": {"platform"}}); code != http.StatusSeeOther {
		t.Fatalf("create team: %d", code)
	}
	if code := post(t, admin, f.srv.URL+"/settings/teams/platform/members", url.Values{"login": {"bob"}}); code != http.StatusSeeOther {
		t.Fatalf("add member: %d", code)
	}
	if code := post(t, admin, f.srv.URL+"/acme/web/dev/access", url.Values{"kind": {"team"}, "name": {"platform"}, "level": {"write"}}); code != http.StatusSeeOther {
		t.Fatalf("grant team access: %d", code)
	}
	if _, body := get(t, bob, f.srv.URL+"/acme"); !strings.Contains(body, "/acme/web/dev") {
		t.Fatal("team member doesn't see dev after the grant")
	}
	if code, body := get(t, admin, f.srv.URL+"/acme/web/dev/access"); code != 200 || !strings.Contains(body, "platform") {
		t.Fatalf("access page (%d) doesn't list the team", code)
	}
	_, teams := get(t, admin, f.srv.URL+"/settings/teams")
	if !strings.Contains(teams, "bob") {
		t.Fatal("teams page doesn't list bob in platform")
	}

	// Promote bob; he can then open the admin pages.
	if code := post(t, admin, f.srv.URL+"/settings/members/bob", url.Values{"role": {"admin"}}); code != http.StatusSeeOther {
		t.Fatalf("promote bob: %d", code)
	}
	if code, _ := get(t, bob, f.srv.URL+"/settings/members"); code != 200 {
		t.Fatalf("bob as admin opens members: %d", code)
	}
}

func TestStackAdminsManageAccessToTheirStack(t *testing.T) {
	f := setupFixture(t, Options{})
	ctx := context.Background()
	carolTok := f.addUser(t, "carol", access.RoleMember)
	dev, _ := f.st.GetStack(ctx, "acme", "web", "dev")
	if err := f.st.SetStackAccess(ctx, dev.ID, access.UserGrant, "carol", access.Admin); err != nil {
		t.Fatal(err)
	}
	carol := signIn(t, f, carolTok)
	if code := post(t, carol, f.srv.URL+"/acme/web/dev/access", url.Values{"kind": {"user"}, "name": {"alice"}, "level": {"write"}}); code != http.StatusSeeOther {
		t.Fatalf("stack admin grants access: %d", code)
	}
	if code, _ := get(t, carol, f.srv.URL+"/settings/members"); code != http.StatusForbidden {
		t.Fatalf("stack admin opens org members page: %d, want 403", code)
	}
}

func TestCrossSiteFormPostsAreRejected(t *testing.T) {
	f := setupFixture(t, Options{})
	admin := signIn(t, f, f.addUser(t, "root", access.RoleAdmin))
	req, _ := http.NewRequest("POST", f.srv.URL+"/settings/default-access", strings.NewReader("level=write"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://evil.example")
	resp, err := admin.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-site post: %d, want 403", resp.StatusCode)
	}
}

func TestDisabledUsersAreSignedOut(t *testing.T) {
	f := setupFixture(t, Options{})
	alice := signIn(t, f, "tok-alice")
	if err := f.st.SetUserDisabled(context.Background(), "alice", true); err != nil {
		t.Fatal(err)
	}
	if code, _ := get(t, alice, f.srv.URL+"/acme"); code != http.StatusSeeOther {
		t.Fatalf("disabled user's session: %d, want redirect to sign-in", code)
	}
	if code := post(t, client(t), f.srv.URL+"/login", url.Values{"token": {"tok-alice"}}); code != http.StatusUnauthorized {
		t.Fatalf("disabled user signing in: %d, want 401", code)
	}
}

var tokenRe = regexp.MustCompile(tokens.Pattern)

func TestMembersCreateAndRevokeTheirOwnTokens(t *testing.T) {
	f := setupFixture(t, Options{})
	alice := signIn(t, f, "tok-alice")
	resp, err := alice.PostForm(f.srv.URL+"/settings/tokens", url.Values{"kind": {"personal"}, "name": {"laptop"}, "level": {"read"}})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	value := tokenRe.FindString(string(body))
	if resp.StatusCode != 200 || value == "" {
		t.Fatalf("create token: %d, token shown: %q", resp.StatusCode, value)
	}
	// Shown once: not on the next page load.
	if _, page := get(t, alice, f.srv.URL+"/settings/tokens"); strings.Contains(page, value) || !strings.Contains(page, "laptop") {
		t.Fatal("token list should name the token but never show its value again")
	}
	signIn(t, f, value) // the new token works

	toks, _ := f.st.ListTokens(context.Background(), tokens.Personal, "alice")
	var id string
	for _, tk := range toks {
		if tk.Name == "laptop" {
			id = tk.ID
		}
	}
	if code := post(t, alice, f.srv.URL+"/settings/tokens/"+id+"/revoke", url.Values{"kind": {"personal"}}); code != http.StatusSeeOther {
		t.Fatalf("revoke: %d", code)
	}
	if code := post(t, client(t), f.srv.URL+"/login", url.Values{"token": {value}}); code != http.StatusUnauthorized {
		t.Fatalf("revoked token signs in: %d", code)
	}
}

func TestOnlyAdminsManageOrgAndTeamTokens(t *testing.T) {
	f := setupFixture(t, Options{})
	alice := signIn(t, f, "tok-alice")
	if _, page := get(t, alice, f.srv.URL+"/settings/tokens"); strings.Contains(page, "Org tokens") {
		t.Error("members see the org tokens section")
	}
	if code := post(t, alice, f.srv.URL+"/settings/tokens", url.Values{"kind": {"org"}, "name": {"ci"}, "level": {"write"}}); code != http.StatusForbidden {
		t.Errorf("member creates org token: %d, want 403", code)
	}

	admin := signIn(t, f, f.addUser(t, "root", access.RoleAdmin))
	resp, err := admin.PostForm(f.srv.URL+"/settings/tokens", url.Values{"kind": {"org"}, "name": {"ci"}, "level": {"write"}})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !tokenRe.MatchString(string(body)) || !strings.Contains(string(body), "stewrd_o_") {
		t.Fatalf("admin creates org token: %d", resp.StatusCode)
	}
	if code := post(t, admin, f.srv.URL+"/settings/token-lifetime", url.Values{"days": {"90"}}); code != http.StatusSeeOther {
		t.Fatalf("set max lifetime: %d", code)
	}
	if d, _ := f.st.TokenMaxLifetime(context.Background()); d.Hours() != 90*24 {
		t.Fatalf("max lifetime %v, want 90 days", d)
	}
}

func auditEntries(t *testing.T, f *fixture, action string) []store.AuditEntry {
	t.Helper()
	e, err := f.st.ListAudit(context.Background(), store.AuditFilter{Action: action})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestConsoleChangesAreAudited(t *testing.T) {
	f := setupFixture(t, Options{})
	f.addUser(t, "bob", access.RoleMember)
	admin := signIn(t, f, f.addUser(t, "root", access.RoleAdmin))
	post(t, admin, f.srv.URL+"/settings/members/bob", url.Values{"role": {"admin"}})
	post(t, admin, f.srv.URL+"/settings/teams", url.Values{"name": {"platform"}})
	post(t, admin, f.srv.URL+"/acme/web/dev/access", url.Values{"kind": {"team"}, "name": {"platform"}, "level": {"write"}})
	post(t, admin, f.srv.URL+"/settings/tokens", url.Values{"kind": {"personal"}, "name": {"laptop"}})
	post(t, client(t), f.srv.URL+"/login", url.Values{"token": {"wrong"}})

	checks := []struct{ action, target string }{
		{"member.role", "bob"}, {"team.create", "platform"}, {"stack.access", "acme/web/dev"}, {"token.create", "personal:root"},
	}
	for _, c := range checks {
		es := auditEntries(t, f, c.action)
		if len(es) == 0 || es[0].Actor != "root" || es[0].Via != "console" || es[0].Target != c.target || es[0].Result != "ok" {
			t.Errorf("%s: %+v", c.action, es)
		}
	}
	signins := auditEntries(t, f, "console.sign-in")
	var ok, failed bool
	for _, s := range signins {
		ok = ok || (s.Actor == "root" && s.Result == "ok")
		failed = failed || s.Result == "failed"
	}
	if !ok || !failed {
		t.Errorf("sign-ins not audited: %+v", signins)
	}
}

func TestAdminsCanBrowseAndExportTheAuditLog(t *testing.T) {
	f := setupFixture(t, Options{})
	alice := signIn(t, f, "tok-alice")
	if code, _ := get(t, alice, f.srv.URL+"/settings/audit"); code != http.StatusForbidden {
		t.Fatalf("member opens audit log: %d", code)
	}
	admin := signIn(t, f, f.addUser(t, "root", access.RoleAdmin))
	post(t, admin, f.srv.URL+"/settings/teams", url.Values{"name": {"platform"}})

	code, page := get(t, admin, f.srv.URL+"/settings/audit?action=team.")
	if code != 200 || !strings.Contains(page, "team.create") || strings.Contains(page, "console.sign-in") {
		t.Fatalf("filtered audit page (%d) should list team.create only", code)
	}
	code, export := get(t, admin, f.srv.URL+"/settings/audit/export?action=team.create")
	if code != 200 {
		t.Fatalf("export: %d", code)
	}
	lines := strings.Split(strings.TrimSpace(export), "\n")
	var e store.AuditEntry
	if err := json.Unmarshal([]byte(lines[0]), &e); err != nil || e.Action != "team.create" || e.Target != "platform" {
		t.Fatalf("export line %q: %v", lines[0], err)
	}
}
