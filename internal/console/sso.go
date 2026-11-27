package console

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"stewrd/internal/access"
	"stewrd/internal/store"
)

// Single sign-on with a generic OpenID Connect provider (TH-476), and the pulumi CLI's browser
// login (`pulumi login` without a token opens <console>/cli-login).

// SSOConfig configures sign-in with an OIDC identity provider.
type SSOConfig struct {
	Issuer       string
	ClientID     string
	ClientSecret string
	// Scopes requested; default openid, email, profile (add "groups" if your provider needs it).
	Scopes []string
	// LoginClaim is the claim used as the user's login. Default preferred_username, then email.
	LoginClaim string
	// GroupsClaim lists the user's groups. Default "groups".
	GroupsClaim string
	// GroupPrefix limits which groups become teams: only groups starting with it, with it
	// removed (e.g. "stewrd-platform" becomes team "platform"). Empty: every group.
	GroupPrefix string
	// AdminGroup, if set, makes its members org admins and everyone else members, at each sign-in.
	AdminGroup string
	// KeepTeams stops sign-in from creating teams for groups that have none; such groups are
	// then ignored. Default: teams are created.
	KeepTeams bool
}

const stateTTL = 10 * time.Minute

type ssoClient struct {
	cfg      SSOConfig
	once     sync.Mutex
	provider *oidc.Provider
	verifier *oidc.IDTokenVerifier
}

// get discovers the provider on first use (and retries later if it was unreachable).
func (s *ssoClient) get(ctx context.Context) (*oidc.Provider, *oidc.IDTokenVerifier, error) {
	s.once.Lock()
	defer s.once.Unlock()
	if s.provider == nil {
		p, err := oidc.NewProvider(ctx, s.cfg.Issuer)
		if err != nil {
			return nil, nil, fmt.Errorf("discovering the identity provider: %w", err)
		}
		s.provider = p
		s.verifier = p.Verifier(&oidc.Config{ClientID: s.cfg.ClientID})
	}
	return s.provider, s.verifier, nil
}

// publicURL is the console's external base URL, from configuration or the request.
func (c *Console) publicURL(r *http.Request) string {
	if c.opts.PublicURL != "" {
		return strings.TrimRight(c.opts.PublicURL, "/")
	}
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

func (c *Console) oauthConfig(r *http.Request, p *oidc.Provider) *oauth2.Config {
	scopes := c.opts.SSO.Scopes
	if len(scopes) == 0 {
		scopes = []string{oidc.ScopeOpenID, "email", "profile"}
	}
	return &oauth2.Config{ClientID: c.opts.SSO.ClientID, ClientSecret: c.opts.SSO.ClientSecret,
		Endpoint: p.Endpoint(), RedirectURL: c.publicURL(r) + "/auth/callback", Scopes: scopes}
}

func randomString() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// ssoLogin starts a sign-in: GET /auth/login?next=/path
func (c *Console) ssoLogin(w http.ResponseWriter, r *http.Request) {
	p, _, err := c.sso.get(r.Context())
	if err != nil {
		c.log.Error("SSO", "err", err)
		c.render(w, http.StatusServiceUnavailable, "login", map[string]any{"SSO": true,
			"Error": "The identity provider can't be reached right now."})
		return
	}
	state, nonce, verifier := randomString(), randomString(), oauth2.GenerateVerifier()
	if err := c.store.SaveOIDCState(r.Context(), state, store.OIDCState{Nonce: nonce, Verifier: verifier,
		Next: safeNext(r.URL.Query().Get("next"))}, stateTTL); err != nil {
		c.serverError(w, err)
		return
	}
	u := c.oauthConfig(r, p).AuthCodeURL(state, oidc.Nonce(nonce), oauth2.S256ChallengeOption(verifier))
	http.Redirect(w, r, u, http.StatusFound)
}

// ssoCallback finishes a sign-in: verifies the ID token, creates or updates the user, syncs
// their teams (and role, if an admin group is configured) and starts a session.
func (c *Console) ssoCallback(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	fail := func(status int, msg string, err error) {
		if err != nil {
			c.log.Warn("SSO sign-in failed", "err", err)
		}
		c.record(r, &store.AuditEntry{ActorKind: "anonymous", Action: "console.sign-in", Result: "failed",
			Details: map[string]any{"method": "sso", "reason": msg}})
		c.render(w, status, "login", map[string]any{"SSO": true, "TokenLogin": !c.opts.DisableTokenLogin, "Error": msg})
	}
	if e := r.URL.Query().Get("error"); e != "" {
		fail(http.StatusBadRequest, "The identity provider refused the sign-in: "+e, nil)
		return
	}
	st, err := c.store.TakeOIDCState(ctx, r.URL.Query().Get("state"))
	if err != nil {
		fail(http.StatusBadRequest, "This sign-in link has expired or was already used. Try again.", nil)
		return
	}
	p, verifier, err := c.sso.get(ctx)
	if err != nil {
		fail(http.StatusServiceUnavailable, "The identity provider can't be reached right now.", err)
		return
	}
	tok, err := c.oauthConfig(r, p).Exchange(ctx, r.URL.Query().Get("code"), oauth2.VerifierOption(st.Verifier))
	if err != nil {
		fail(http.StatusBadGateway, "Couldn't complete the sign-in with the identity provider.", err)
		return
	}
	raw, _ := tok.Extra("id_token").(string)
	idt, err := verifier.Verify(ctx, raw)
	if err != nil || idt.Nonce != st.Nonce {
		fail(http.StatusBadRequest, "The identity provider's answer didn't check out.", err)
		return
	}
	var claims map[string]any
	if err := idt.Claims(&claims); err != nil {
		fail(http.StatusBadRequest, "The identity provider's answer didn't check out.", err)
		return
	}
	login := c.loginFromClaims(claims)
	if !store.ValidName(login) {
		fail(http.StatusForbidden, "Your account has no usable login name. Ask an admin to check the SSO settings.", nil)
		return
	}
	if err := c.store.EnsureUser(ctx, login); err != nil {
		c.serverError(w, err)
		return
	}
	u, err := c.store.GetUser(ctx, login)
	if err != nil {
		c.serverError(w, err)
		return
	}
	if u.Disabled {
		fail(http.StatusForbidden, "Your account is disabled.", nil)
		return
	}
	name, _ := claims["name"].(string)
	email, _ := claims["email"].(string)
	if err := c.store.SetUserProfile(ctx, login, name, email); err != nil {
		c.serverError(w, err)
		return
	}
	teams, isAdmin := c.teamsFromClaims(claims)
	if err := c.store.SyncSSOTeams(ctx, login, teams, !c.opts.SSO.KeepTeams); err != nil {
		c.serverError(w, err)
		return
	}
	if c.opts.SSO.AdminGroup != "" {
		role := access.RoleMember
		if isAdmin {
			role = access.RoleAdmin
		}
		if role != u.Role {
			if err := c.store.SetUserRole(ctx, login, role); err != nil {
				c.serverError(w, err)
				return
			}
			c.record(r, &store.AuditEntry{ActorKind: "user", Actor: login, Action: "member.role", Target: login,
				Result: "ok", Details: map[string]any{"role": string(role), "source": "sso"}})
		}
	}
	if err := c.startSession(w, r, login); err != nil {
		c.serverError(w, err)
		return
	}
	c.record(r, &store.AuditEntry{ActorKind: "user", Actor: login, Action: "console.sign-in", Result: "ok",
		Details: map[string]any{"method": "sso", "teams": teams}})
	http.Redirect(w, r, st.Next, http.StatusSeeOther)
}

func (c *Console) loginFromClaims(claims map[string]any) string {
	claim := c.opts.SSO.LoginClaim
	if claim == "" {
		if v, _ := claims["preferred_username"].(string); v != "" {
			return v
		}
		claim = "email"
	}
	v, _ := claims[claim].(string)
	return v
}

// teamsFromClaims maps the groups claim to team names, and says whether the admin group is
// among the groups. The admin group itself doesn't become a team.
func (c *Console) teamsFromClaims(claims map[string]any) (teams []string, admin bool) {
	claim := c.opts.SSO.GroupsClaim
	if claim == "" {
		claim = "groups"
	}
	var groups []string
	switch v := claims[claim].(type) {
	case []any:
		for _, g := range v {
			if s, ok := g.(string); ok {
				groups = append(groups, s)
			}
		}
	case string:
		groups = strings.Fields(v)
	}
	teams = []string{}
	for _, g := range groups {
		if c.opts.SSO.AdminGroup != "" && g == c.opts.SSO.AdminGroup {
			admin = true
			continue
		}
		if !strings.HasPrefix(g, c.opts.SSO.GroupPrefix) {
			continue
		}
		if t := strings.TrimPrefix(g, c.opts.SSO.GroupPrefix); store.ValidName(t) {
			teams = append(teams, t)
		}
	}
	return teams, admin
}

// ---- pulumi CLI browser login ----

// cliSession is the CLI's request: a port it listens on locally, and a nonce to check.
type cliSession struct {
	Port, Nonce, Description string
}

func parseCLISession(get func(string) string) (cliSession, error) {
	s := cliSession{Port: get("cliSessionPort"), Nonce: get("cliSessionNonce"), Description: get("cliSessionDescription")}
	if n, err := strconv.Atoi(s.Port); err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != s.Port {
		return s, errors.New("invalid CLI port")
	}
	if s.Nonce == "" || len(s.Nonce) > 200 {
		return s, errors.New("invalid CLI nonce")
	}
	if s.Description == "" {
		s.Description = "pulumi login"
	}
	if len(s.Description) > 100 {
		s.Description = s.Description[:100]
	}
	return s, nil
}

// cliLoginPage asks the signed-in user to confirm before a token is handed to the CLI.
func (c *Console) cliLoginPage(w http.ResponseWriter, r *http.Request, v viewer) {
	s, err := parseCLISession(r.URL.Query().Get)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	c.render(w, http.StatusOK, "clilogin", map[string]any{"Viewer": v, "Title": "Log in the pulumi CLI", "CLI": s})
}

// cliLogin creates a personal token for the CLI and sends it to the CLI's local listener.
func (c *Console) cliLogin(w http.ResponseWriter, r *http.Request, v viewer) {
	s, err := parseCLISession(r.FormValue)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	t, err := c.store.PrepareToken(r.Context(), "personal", v.Login, v.Login, s.Description, "", nil, 0)
	if err != nil {
		c.serverError(w, err)
		return
	}
	value, err := c.store.CreateAccessToken(r.Context(), t)
	if err != nil {
		c.serverError(w, err)
		return
	}
	c.audit(r, v, "token.create", "personal:"+v.Login,
		map[string]any{"kind": "personal", "token": t.ID, "name": t.Name, "via": "cli-login"})
	// The CLI listens on 127.0.0.1 only (see serveBrowserLoginServer in the pulumi CLI).
	dest := url.URL{Scheme: "http", Host: "127.0.0.1:" + s.Port, Path: "/",
		RawQuery: url.Values{"accessToken": {value}, "nonce": {s.Nonce}}.Encode()}
	http.Redirect(w, r, dest.String(), http.StatusFound)
}

func (c *Console) cliWelcome(w http.ResponseWriter, r *http.Request, v viewer) {
	c.render(w, http.StatusOK, "clilogin", map[string]any{"Viewer": v, "Title": "Logged in", "Welcome": true})
}
