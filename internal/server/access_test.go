package server_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/pulumi/pulumi/sdk/v3/go/common/apitype"

	"stewrd/internal/access"
)

// user creates a user with a role and returns an Authorization header for them.
func (e *env) user(login string, role access.Role, teams ...string) string {
	e.t.Helper()
	ctx := context.Background()
	st := e.openStore()
	if err := st.CreateUser(ctx, login, role); err != nil {
		e.t.Fatal(err)
	}
	for _, team := range teams {
		if err := st.CreateTeam(ctx, team); err != nil {
			e.t.Fatal(err)
		}
		if err := st.AddTeamMember(ctx, team, login); err != nil {
			e.t.Fatal(err)
		}
	}
	tk := "tok-" + login
	if err := st.AddToken(ctx, login, "test", tk); err != nil {
		e.t.Fatal(err)
	}
	return tok(tk)
}

func (e *env) grant(stack, kind, name string, level access.Level) {
	e.t.Helper()
	st := e.openStore()
	s, err := st.GetStack(context.Background(), "acme", "web", stack)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := st.SetStackAccess(context.Background(), s.ID, access.GrantKind(kind), name, level); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) setDefault(l access.Level) {
	e.t.Helper()
	if err := e.openStore().SetDefaultAccessLevel(context.Background(), l); err != nil {
		e.t.Fatal(err)
	}
}

// route is one API call and the access level it needs.
type route struct {
	name   string
	method string
	path   string // relative to the stack path; "" is the stack itself
	body   any
	need   access.Level
}

func stackRoutes() []route {
	return []route{
		{"get stack", "GET", "", nil, access.Read},
		{"export", "GET", "/export", nil, access.Read},
		{"history", "GET", "/updates", nil, access.Read},
		{"outputs", "GET", "/outputs", nil, access.Read},
		{"encrypt", "POST", "/encrypt", apitype.EncryptValueRequest{Plaintext: []byte("x")}, access.Read},
		{"batch-encrypt", "POST", "/batch-encrypt", apitype.BatchEncryptRequest{Plaintexts: [][]byte{[]byte("x")}}, access.Read},
		{"preview", "POST", "/preview", apitype.UpdateProgramRequest{Name: "web", Runtime: "yaml"}, access.Read},
		{"update", "POST", "/update", apitype.UpdateProgramRequest{Name: "web", Runtime: "yaml"}, access.Write},
		{"refresh", "POST", "/refresh", apitype.UpdateProgramRequest{Name: "web", Runtime: "yaml"}, access.Write},
		{"destroy", "POST", "/destroy", apitype.UpdateProgramRequest{Name: "web", Runtime: "yaml"}, access.Write},
		{"import", "POST", "/import", json.RawMessage(`{"version":3,"deployment":{}}`), access.Write},
		{"tags", "PATCH", "/tags", map[string]string{"a": "b"}, access.Write},
		{"rename", "POST", "/rename", apitype.StackRenameRequest{NewName: "renamed"}, access.Admin},
		{"delete", "DELETE", "", nil, access.Admin},
	}
}

func TestEveryStackRouteChecksAccess(t *testing.T) {
	for _, r := range stackRoutes() {
		t.Run(r.name, func(t *testing.T) {
			e := newEnv(t)
			admin := e.user("root", access.RoleAdmin)
			if code := e.call(0, "POST", "/api/stacks/acme/web", admin, apitype.CreateStackRequest{StackName: "dev"}, nil); code != 200 {
				t.Fatalf("create stack: %d", code)
			}
			e.setDefault(access.None)
			stack := "/api/stacks/acme/web/dev"

			// No access at all: the stack doesn't exist as far as this user can tell.
			outsider := e.user("outsider", access.RoleMember)
			if code := e.call(0, r.method, stack+r.path, outsider, r.body, nil); code != 404 {
				t.Errorf("no access: got %d, want 404", code)
			}
			// One level too low: forbidden.
			if r.need > access.Read {
				lower := e.user("lower", access.RoleMember)
				e.grant("dev", "user", "lower", r.need-1)
				if code := e.call(0, r.method, stack+r.path, lower, r.body, nil); code != 403 {
					t.Errorf("level %v: got %d, want 403", r.need-1, code)
				}
			}
			// Exactly the level needed: allowed.
			enough := e.user("enough", access.RoleMember)
			e.grant("dev", "user", "enough", r.need)
			if code := e.call(0, r.method, stack+r.path, enough, r.body, nil); code >= 400 {
				t.Errorf("level %v: got %d, want success", r.need, code)
			}
		})
	}
}

func TestDecryptNeedsOnlyReadAccess(t *testing.T) {
	e := newEnv(t)
	admin := e.user("root", access.RoleAdmin)
	e.call(0, "POST", "/api/stacks/acme/web", admin, apitype.CreateStackRequest{StackName: "dev"}, nil)
	stack := "/api/stacks/acme/web/dev"
	var enc apitype.EncryptValueResponse
	e.call(0, "POST", stack+"/encrypt", admin, apitype.EncryptValueRequest{Plaintext: []byte("hunter2")}, &enc)

	e.setDefault(access.Read)
	reader := e.user("reader", access.RoleMember)
	var dec apitype.DecryptValueResponse
	if code := e.call(0, "POST", stack+"/decrypt", reader, apitype.DecryptValueRequest{Ciphertext: enc.Ciphertext}, &dec); code != 200 || string(dec.Plaintext) != "hunter2" {
		t.Fatalf("reader decrypt (%d): %q", code, dec.Plaintext)
	}
	e.setDefault(access.None)
	if code := e.call(0, "POST", stack+"/decrypt", reader, apitype.DecryptValueRequest{Ciphertext: enc.Ciphertext}, nil); code != 404 {
		t.Fatalf("decrypt without access: got %d, want 404", code)
	}
}

func TestTheStacksCreatorGetsAdmin(t *testing.T) {
	e := newEnv(t)
	e.setDefault(access.Read)
	carol := e.user("carol", access.RoleMember)
	if code := e.call(0, "POST", "/api/stacks/acme/web", carol, apitype.CreateStackRequest{StackName: "mine"}, nil); code != 200 {
		t.Fatalf("member creates stack: %d", code)
	}
	if code := e.call(0, "DELETE", "/api/stacks/acme/web/mine", carol, nil, nil); code != 204 {
		t.Fatalf("creator deletes own stack: got %d, want 204", code)
	}
}

func TestTeamGrantsApplyToTeamMembers(t *testing.T) {
	e := newEnv(t)
	admin := e.user("root", access.RoleAdmin)
	e.call(0, "POST", "/api/stacks/acme/web", admin, apitype.CreateStackRequest{StackName: "dev"}, nil)
	e.setDefault(access.None)
	dave := e.user("dave", access.RoleMember, "platform")
	erin := e.user("erin", access.RoleMember)
	e.grant("dev", "team", "platform", access.Write)

	if code := e.call(0, "POST", "/api/stacks/acme/web/dev/update", dave, apitype.UpdateProgramRequest{Name: "web"}, nil); code != 200 {
		t.Fatalf("team member creates update: %d", code)
	}
	var list apitype.ListStacksResponse
	e.call(0, "GET", "/api/user/stacks", erin, nil, &list)
	if len(list.Stacks) != 0 {
		t.Fatalf("user without access sees %d stacks", len(list.Stacks))
	}
	e.call(0, "GET", "/api/user/stacks", dave, nil, &list)
	if len(list.Stacks) != 1 {
		t.Fatalf("team member sees %d stacks, want 1", len(list.Stacks))
	}
}

func TestOnlyTheInstallationsOrgExists(t *testing.T) {
	e := newEnv(t)
	alice := e.user("alice", access.RoleMember)
	var u struct {
		GitHubLogin   string `json:"githubLogin"`
		Organizations []struct {
			GitHubLogin string `json:"githubLogin"`
		} `json:"organizations"`
	}
	e.call(0, "GET", "/api/user", alice, nil, &u)
	if u.GitHubLogin != "alice" || len(u.Organizations) != 1 || u.Organizations[0].GitHubLogin != "acme" {
		t.Fatalf("/api/user: %+v", u)
	}
	var def apitype.GetDefaultOrganizationResponse
	e.call(0, "GET", "/api/user/organizations/default", alice, nil, &def)
	if def.GitHubLogin != "acme" {
		t.Fatalf("default org %q, want acme", def.GitHubLogin)
	}
	for _, org := range []string{"alice", "other"} {
		if code := e.call(0, "POST", "/api/stacks/"+org+"/web", alice, apitype.CreateStackRequest{StackName: "dev"}, nil); code != 404 {
			t.Errorf("create stack in org %q: got %d, want 404", org, code)
		}
	}
}

func TestDisabledUsersAreRejected(t *testing.T) {
	e := newEnv(t)
	bob := e.user("bob", access.RoleMember)
	if code := e.call(0, "GET", "/api/user", bob, nil, nil); code != 200 {
		t.Fatalf("before disabling: %d", code)
	}
	if err := e.openStore().SetUserDisabled(context.Background(), "bob", true); err != nil {
		t.Fatal(err)
	}
	if code := e.call(0, "GET", "/api/user", bob, nil, nil); code != 401 {
		t.Fatalf("disabled user: got %d, want 401", code)
	}
}
