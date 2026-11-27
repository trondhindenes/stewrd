package console

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"stewrd/internal/access"
	"stewrd/internal/oidctest"
	"stewrd/internal/tokens"
)

func ssoFixture(t *testing.T, extra func(*Options)) (*fixture, *oidctest.Provider) {
	t.Helper()
	idp := oidctest.New(t)
	opts := Options{SSO: &SSOConfig{
		Issuer: idp.URL, ClientID: idp.ClientID, ClientSecret: idp.ClientSecret,
		GroupPrefix: "stewrd-", AdminGroup: "stewrd-admins",
	}}
	if extra != nil {
		extra(&opts)
	}
	return setupFixture(t, opts), idp
}

// follow makes a request and follows redirects (across hosts) until a non-redirect response, or
// a redirect to stopAt (a URL prefix). It returns the final status and Location (for stopAt).
func follow(t *testing.T, c *http.Client, method, u string, form url.Values, stopAt string) (int, string, string) {
	t.Helper()
	var resp *http.Response
	var err error
	if method == "POST" {
		resp, err = c.PostForm(u, form)
	} else {
		resp, err = c.Get(u)
	}
	for i := 0; i < 10; i++ {
		if err != nil {
			t.Fatal(err)
		}
		loc := resp.Header.Get("Location")
		resp.Body.Close()
		if resp.StatusCode < 300 || resp.StatusCode >= 400 || loc == "" {
			b := make([]byte, 0)
			return resp.StatusCode, "", string(b)
		}
		next, _ := resp.Request.URL.Parse(loc)
		if stopAt != "" && strings.HasPrefix(next.String(), stopAt) {
			return resp.StatusCode, next.String(), ""
		}
		resp, err = c.Get(next.String())
	}
	t.Fatal("too many redirects")
	return 0, "", ""
}

func ssoSignIn(t *testing.T, f *fixture, idp *oidctest.Provider, claims map[string]any) *http.Client {
	t.Helper()
	idp.SignInAs(claims)
	c := client(t)
	if code, _, _ := follow(t, c, "GET", f.srv.URL+"/auth/login?next=/acme", nil, ""); code != 200 {
		t.Fatalf("SSO sign-in ended with %d", code)
	}
	return c
}

func TestSSOSignInCreatesTheUserAndFollowsTheirGroups(t *testing.T) {
	f, idp := ssoFixture(t, nil)
	ctx := context.Background()
	dana := map[string]any{"sub": "u-1", "preferred_username": "dana", "email": "dana@example.com",
		"name": "Dana Doe", "groups": []string{"stewrd-platform", "unrelated"}}
	c := ssoSignIn(t, f, idp, dana)
	if code, _ := get(t, c, f.srv.URL+"/acme"); code != 200 {
		t.Fatalf("signed-in user opens stacks: %d", code)
	}
	u, err := f.st.GetUser(ctx, "dana")
	if err != nil {
		t.Fatalf("user not created: %v", err)
	}
	if u.Email != "dana@example.com" || u.Name != "Dana Doe" || u.Role != access.RoleMember {
		t.Fatalf("user: %+v", u)
	}
	if strings.Join(u.Teams, ",") != "platform" {
		t.Fatalf("teams after first sign-in: %v, want [platform]", u.Teams)
	}

	// An admin adds dana to a team by hand; SSO must leave that alone.
	_ = f.st.CreateTeam(ctx, "oncall")
	_ = f.st.AddTeamMember(ctx, "oncall", "dana")
	// The IdP drops her from platform and makes her an admin.
	dana["groups"] = []string{"stewrd-admins"}
	ssoSignIn(t, f, idp, dana)
	u, _ = f.st.GetUser(ctx, "dana")
	if strings.Join(u.Teams, ",") != "admins,oncall" && strings.Join(u.Teams, ",") != "oncall" {
		t.Fatalf("teams after groups changed: %v", u.Teams)
	}
	for _, team := range u.Teams {
		if team == "platform" {
			t.Fatal("still in platform after leaving the group")
		}
	}
	if u.Role != access.RoleAdmin {
		t.Fatalf("role with the admin group: %s", u.Role)
	}
	dana["groups"] = []string{}
	ssoSignIn(t, f, idp, dana)
	if u, _ = f.st.GetUser(ctx, "dana"); u.Role != access.RoleMember {
		t.Fatalf("role after leaving the admin group: %s", u.Role)
	}
}

func TestDisabledUsersCannotSignInWithSSO(t *testing.T) {
	f, idp := ssoFixture(t, nil)
	_ = f.st.CreateUser(context.Background(), "eve", access.RoleMember)
	_ = f.st.SetUserDisabled(context.Background(), "eve", true)
	idp.SignInAs(map[string]any{"sub": "u-2", "preferred_username": "eve"})
	c := client(t)
	if code, _, _ := follow(t, c, "GET", f.srv.URL+"/auth/login", nil, ""); code != http.StatusForbidden {
		t.Fatalf("disabled user SSO: %d, want 403", code)
	}
	if code, _ := get(t, c, f.srv.URL+"/acme"); code != http.StatusSeeOther {
		t.Fatal("disabled user got a session")
	}
}

func TestSSOCallbackRejectsForgedState(t *testing.T) {
	f, _ := ssoFixture(t, nil)
	if code, _ := get(t, client(t), f.srv.URL+"/auth/callback?code=x&state=forged"); code != http.StatusBadRequest {
		t.Fatalf("forged state: %d, want 400", code)
	}
}

func TestTokenSignInCanBeTurnedOff(t *testing.T) {
	f, _ := ssoFixture(t, func(o *Options) { o.DisableTokenLogin = true })
	if _, page := get(t, client(t), f.srv.URL+"/login"); strings.Contains(page, `name="token"`) || !strings.Contains(page, "/auth/login") {
		t.Fatal("login page should offer only SSO")
	}
	if code := post(t, client(t), f.srv.URL+"/login", url.Values{"token": {"tok-alice"}}); code != http.StatusForbidden {
		t.Fatalf("token sign-in when disabled: %d, want 403", code)
	}
}

func TestCLIBrowserLogin(t *testing.T) {
	f, idp := ssoFixture(t, nil)
	cliURL := f.srv.URL + "/cli-login?" + url.Values{"cliSessionPort": {"54321"}, "cliSessionNonce": {"n0nce"},
		"cliSessionDescription": {"Generated by pulumi login on laptop"}}.Encode()

	// Not signed in yet: the CLI's link goes through sign-in and back.
	idp.SignInAs(map[string]any{"sub": "u-3", "preferred_username": "frank"})
	c := client(t)
	code, _, _ := follow(t, c, "GET", f.srv.URL+"/auth/login?next="+url.QueryEscape(strings.TrimPrefix(cliURL, f.srv.URL)), nil, "")
	if code != 200 {
		t.Fatalf("sign-in on the way to cli-login: %d", code)
	}
	code, page := get(t, c, cliURL)
	if code != 200 || !strings.Contains(page, "Authorize") {
		t.Fatalf("cli-login confirmation page: %d", code)
	}

	form := url.Values{"cliSessionPort": {"54321"}, "cliSessionNonce": {"n0nce"},
		"cliSessionDescription": {"Generated by pulumi login on laptop"}}
	_, loc, _ := follow(t, c, "POST", f.srv.URL+"/cli-login", form, "http://127.0.0.1:54321")
	u, err := url.Parse(loc)
	if err != nil || u.Host != "127.0.0.1:54321" || u.Query().Get("nonce") != "n0nce" {
		t.Fatalf("redirect to the CLI: %q", loc)
	}
	tok := u.Query().Get("accessToken")
	if !regexp.MustCompile(`^` + tokens.Pattern + `$`).MatchString(tok) {
		t.Fatalf("access token %q", tok)
	}
	got, err := f.st.LookupAccessToken(context.Background(), tok, "")
	if err != nil || got.Owner != "frank" || !strings.Contains(got.Name, "laptop") {
		t.Fatalf("token: %+v %v", got, err)
	}
	if code, _ := get(t, c, f.srv.URL+"/welcome/cli"); code != 200 {
		t.Fatalf("welcome page: %d", code)
	}
}

func TestCLILoginRejectsBadPorts(t *testing.T) {
	f, idp := ssoFixture(t, nil)
	c := ssoSignIn(t, f, idp, map[string]any{"sub": "u-4", "preferred_username": "gina"})
	for _, port := range []string{"0", "70000", "80@evil.example", ""} {
		form := url.Values{"cliSessionPort": {port}, "cliSessionNonce": {"n"}}
		if code := post(t, c, f.srv.URL+"/cli-login", form); code != http.StatusBadRequest {
			t.Errorf("port %q: %d, want 400", port, code)
		}
	}
}

func TestAdminsCanEndAUsersSessions(t *testing.T) {
	f := setupFixture(t, Options{})
	alice := signIn(t, f, "tok-alice")
	admin := signIn(t, f, f.addUser(t, "root", access.RoleAdmin))
	if code := post(t, admin, f.srv.URL+"/settings/members/alice", url.Values{"sessions": {"end"}}); code != http.StatusSeeOther {
		t.Fatalf("end sessions: %d", code)
	}
	if code, _ := get(t, alice, f.srv.URL+"/acme"); code != http.StatusSeeOther {
		t.Fatalf("alice's session after it was ended: %d, want redirect to sign-in", code)
	}
}
