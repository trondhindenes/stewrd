package server_test

import (
	"context"
	"testing"
	"time"

	"github.com/pulumi/pulumi/sdk/v3/go/common/apitype"

	"stewrd/internal/access"
	"stewrd/internal/server"
)

func (e *env) newToken(i int, path, auth string, req server.CreateTokenRequest) (server.CreateTokenResponse, int) {
	e.t.Helper()
	var resp server.CreateTokenResponse
	code := e.call(i, "POST", path, auth, req, &resp)
	return resp, code
}

func (e *env) stackIn(name string) string {
	e.t.Helper()
	if code := e.call(0, "POST", "/api/stacks/acme/web", tok(testToken), apitype.CreateStackRequest{StackName: name}, nil); code != 200 {
		e.t.Fatalf("create stack %s: %d", name, code)
	}
	return "/api/stacks/acme/web/" + name
}

func TestPersonalTokensCanBeCreatedUsedListedAndRevoked(t *testing.T) {
	e := newEnv(t)
	e.addServer(envOpts{})
	created, code := e.newToken(0, "/api/user/tokens", tok(testToken), server.CreateTokenRequest{Name: "laptop"})
	if code != 200 || created.TokenValue == "" {
		t.Fatalf("create: %d", code)
	}
	if code := e.call(1, "GET", "/api/user", tok(created.TokenValue), nil, nil); code != 200 {
		t.Fatalf("new token on the other server: %d", code)
	}

	var list server.ListTokensResponse
	e.call(0, "GET", "/api/user/tokens", tok(testToken), nil, &list)
	var found *server.TokenInfo
	for i := range list.Tokens {
		if list.Tokens[i].ID == created.ID {
			found = &list.Tokens[i]
		}
	}
	if found == nil || found.Name != "laptop" || found.Kind != "personal" || found.LastUsed == 0 {
		t.Fatalf("listed token: %+v", found)
	}

	if code := e.call(0, "DELETE", "/api/user/tokens/"+created.ID, tok(testToken), nil, nil); code != 204 {
		t.Fatalf("revoke: %d", code)
	}
	if code := e.call(1, "GET", "/api/user", tok(created.TokenValue), nil, nil); code != 401 {
		t.Fatalf("revoked token on the other server: got %d, want 401", code)
	}
}

func TestUsersCanOnlyRevokeTheirOwnPersonalTokens(t *testing.T) {
	e := newEnv(t)
	bob := e.user("bob", access.RoleMember)
	mine, _ := e.newToken(0, "/api/user/tokens", tok(testToken), server.CreateTokenRequest{Name: "alice's"})
	if code := e.call(0, "DELETE", "/api/user/tokens/"+mine.ID, bob, nil, nil); code != 404 {
		t.Fatalf("bob revoking alice's token: got %d, want 404", code)
	}
}

func TestTokenScopes(t *testing.T) {
	e := newEnv(t)
	dev, prod := e.stackIn("dev"), e.stackIn("prod")

	ro, _ := e.newToken(0, "/api/user/tokens", tok(testToken), server.CreateTokenRequest{Name: "ro", Level: "read"})
	if code := e.call(0, "GET", dev+"/export", tok(ro.TokenValue), nil, nil); code != 200 {
		t.Fatalf("read-only token export: %d", code)
	}
	if code := e.call(0, "POST", dev+"/update", tok(ro.TokenValue), apitype.UpdateProgramRequest{Name: "web"}, nil); code != 403 {
		t.Fatalf("read-only token update: got %d, want 403", code)
	}

	scoped, _ := e.newToken(0, "/api/user/tokens", tok(testToken), server.CreateTokenRequest{Name: "dev only", Stacks: []string{"web/dev"}})
	if code := e.call(0, "POST", dev+"/update", tok(scoped.TokenValue), apitype.UpdateProgramRequest{Name: "web"}, nil); code != 200 {
		t.Fatalf("stack-scoped token on its stack: %d", code)
	}
	if code := e.call(0, "GET", prod, tok(scoped.TokenValue), nil, nil); code != 404 {
		t.Fatalf("stack-scoped token on another stack: got %d, want 404", code)
	}

	project, _ := e.newToken(0, "/api/user/tokens", tok(testToken), server.CreateTokenRequest{Name: "web project", Stacks: []string{"web"}})
	if code := e.call(0, "GET", prod, tok(project.TokenValue), nil, nil); code != 200 {
		t.Fatalf("project-scoped token on a stack in the project: %d", code)
	}
	if _, code := e.newToken(0, "/api/user/tokens", tok(testToken), server.CreateTokenRequest{Name: "bad", Level: "owner"}); code != 400 {
		t.Fatalf("unknown level: got %d, want 400", code)
	}
}

func TestTokensExpire(t *testing.T) {
	e := newEnv(t)
	soon, code := e.newToken(0, "/api/user/tokens", tok(testToken),
		server.CreateTokenRequest{Name: "short", Expires: time.Now().Add(time.Second).Unix()})
	if code != 200 {
		t.Fatalf("create: %d", code)
	}
	if code := e.call(0, "GET", "/api/user", tok(soon.TokenValue), nil, nil); code != 200 {
		t.Fatalf("before expiry: %d", code)
	}
	time.Sleep(2100 * time.Millisecond)
	if code := e.call(0, "GET", "/api/user", tok(soon.TokenValue), nil, nil); code != 401 {
		t.Fatalf("after expiry: got %d, want 401", code)
	}
	if _, code := e.newToken(0, "/api/user/tokens", tok(testToken),
		server.CreateTokenRequest{Name: "past", Expires: time.Now().Add(-time.Hour).Unix()}); code != 400 {
		t.Fatalf("expiry in the past: got %d, want 400", code)
	}
}

func TestAdminsCanCapTokenLifetime(t *testing.T) {
	e := newEnv(t)
	if err := e.openStore().SetTokenMaxLifetime(context.Background(), 30*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, code := e.newToken(0, "/api/user/tokens", tok(testToken),
		server.CreateTokenRequest{Name: "long", Expires: time.Now().Add(60 * 24 * time.Hour).Unix()}); code != 400 {
		t.Fatalf("beyond the maximum lifetime: got %d, want 400", code)
	}
	capped, code := e.newToken(0, "/api/user/tokens", tok(testToken), server.CreateTokenRequest{Name: "default"})
	if code != 200 {
		t.Fatalf("no expiry requested: %d", code)
	}
	want := time.Now().Add(30 * 24 * time.Hour).Unix()
	if capped.Expires < want-60 || capped.Expires > want+60 {
		t.Fatalf("expiry %d, want about %d (the maximum)", capped.Expires, want)
	}
}

func TestTeamTokensActAsTheTeam(t *testing.T) {
	e := newEnv(t)
	dev, other := e.stackIn("dev"), e.stackIn("other")
	e.setDefault(access.None)
	e.user("dave", access.RoleMember, "platform")
	e.grant("dev", "team", "platform", access.Write)

	tt, code := e.newToken(0, "/api/orgs/acme/teams/platform/tokens", tok(testToken), server.CreateTokenRequest{Name: "ci"})
	if code != 200 {
		t.Fatalf("admin creates team token: %d", code)
	}
	if code := e.call(0, "POST", dev+"/update", tok(tt.TokenValue), apitype.UpdateProgramRequest{Name: "web"}, nil); code != 200 {
		t.Fatalf("team token on the team's stack: %d", code)
	}
	if code := e.call(0, "GET", other, tok(tt.TokenValue), nil, nil); code != 404 {
		t.Fatalf("team token on a stack the team can't see: got %d, want 404", code)
	}
	// It belongs to the team, not to the admin who created it.
	if err := e.openStore().SetUserDisabled(context.Background(), "alice", true); err != nil {
		t.Fatal(err)
	}
	if code := e.call(0, "GET", dev, tok(tt.TokenValue), nil, nil); code != 200 {
		t.Fatalf("team token after its creator was disabled: %d", code)
	}
	var who struct {
		GitHubLogin string `json:"githubLogin"`
	}
	e.call(0, "GET", "/api/user", tok(tt.TokenValue), nil, &who)
	if who.GitHubLogin == "" {
		t.Fatal("team token: /api/user has no login (the CLI rejects that)")
	}
}

func TestOrgTokensHaveTheirOwnAccessLevel(t *testing.T) {
	e := newEnv(t)
	dev := e.stackIn("dev")
	e.setDefault(access.None)
	ot, code := e.newToken(0, "/api/orgs/acme/tokens", tok(testToken), server.CreateTokenRequest{Name: "deployer", Level: "write"})
	if code != 200 {
		t.Fatalf("admin creates org token: %d", code)
	}
	if code := e.call(0, "POST", dev+"/update", tok(ot.TokenValue), apitype.UpdateProgramRequest{Name: "web"}, nil); code != 200 {
		t.Fatalf("org token (write) updates: %d", code)
	}
	if code := e.call(0, "DELETE", dev, tok(ot.TokenValue), nil, nil); code != 403 {
		t.Fatalf("org token (write) deletes: got %d, want 403", code)
	}
}

func TestOnlyAdminsCreateTeamAndOrgTokens(t *testing.T) {
	e := newEnv(t)
	bob := e.user("bob", access.RoleMember, "platform")
	for _, p := range []string{"/api/orgs/acme/tokens", "/api/orgs/acme/teams/platform/tokens"} {
		if _, code := e.newToken(0, p, bob, server.CreateTokenRequest{Name: "x"}); code != 403 {
			t.Errorf("member creating %s: got %d, want 403", p, code)
		}
	}
	if _, code := e.newToken(0, "/api/orgs/acme/teams/nope/tokens", tok(testToken), server.CreateTokenRequest{Name: "x"}); code != 404 {
		t.Errorf("token for a team that doesn't exist: got %d, want 404", code)
	}
}
