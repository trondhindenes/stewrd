package console

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"stewrd/internal/store"
	"stewrd/internal/tokens"
)

// Access tokens (TH-475): every user manages their own personal tokens; org admins also manage
// team and org tokens and the org's maximum token lifetime. A new token's value is shown once, in
// the response to the form that created it.

type teamTokens struct {
	Team   string
	Tokens []store.Token
}

func (c *Console) tokensPage(w http.ResponseWriter, r *http.Request, v viewer) {
	c.renderTokens(w, r, v, http.StatusOK, nil)
}

func (c *Console) renderTokens(w http.ResponseWriter, r *http.Request, v viewer, status int, extra map[string]any) {
	ctx := r.Context()
	personal, err := c.store.ListTokens(ctx, tokens.Personal, v.Login)
	if err != nil {
		c.serverError(w, err)
		return
	}
	data := map[string]any{"Viewer": v, "Title": "Tokens", "Tab": "tokens", "Personal": personal,
		"Flash": flash(r), "Pattern": tokens.Pattern}
	if v.IsAdmin() {
		org, err := c.store.ListTokens(ctx, tokens.Org, c.org)
		if err != nil {
			c.serverError(w, err)
			return
		}
		teams, err := c.store.ListTeams(ctx)
		if err != nil {
			c.serverError(w, err)
			return
		}
		var tt []teamTokens
		for _, t := range teams {
			list, err := c.store.ListTokens(ctx, tokens.Team, t.Name)
			if err != nil {
				c.serverError(w, err)
				return
			}
			tt = append(tt, teamTokens{Team: t.Name, Tokens: list})
		}
		maxLife, err := c.store.TokenMaxLifetime(ctx)
		if err != nil {
			c.serverError(w, err)
			return
		}
		data["OrgTokens"], data["TeamTokens"] = org, tt
		data["MaxLifetimeDays"] = int(maxLife.Hours() / 24)
	}
	for k, val := range extra {
		data[k] = val
	}
	c.render(w, status, "tokens", data)
}

// tokenOwner resolves who a token of kind belongs to, for this viewer, or explains why not.
func (c *Console) tokenOwner(r *http.Request, v viewer, kind tokens.Kind) (string, int, error) {
	switch kind {
	case tokens.Personal:
		return v.Login, 0, nil
	case tokens.Team, tokens.Org:
		if !v.IsAdmin() {
			return "", http.StatusForbidden, errors.New("only org admins can manage team and org tokens")
		}
		if kind == tokens.Org {
			return c.org, 0, nil
		}
		team := r.FormValue("team")
		ok, err := c.store.TeamExists(r.Context(), team)
		if err != nil {
			return "", http.StatusInternalServerError, err
		}
		if !ok {
			return "", http.StatusBadRequest, errors.New("choose an existing team")
		}
		return team, 0, nil
	}
	return "", http.StatusBadRequest, errors.New("unknown token kind")
}

func (c *Console) createToken(w http.ResponseWriter, r *http.Request, v viewer) {
	kind := tokens.Kind(r.FormValue("kind"))
	owner, status, err := c.tokenOwner(r, v, kind)
	if err != nil {
		if status == http.StatusForbidden {
			c.forbidden(w, v, err.Error())
			return
		}
		c.renderTokens(w, r, v, http.StatusBadRequest, map[string]any{"Error": err.Error()})
		return
	}
	var expires int64
	if d, _ := strconv.Atoi(r.FormValue("expires_days")); d > 0 {
		expires = time.Now().Add(time.Duration(d) * 24 * time.Hour).Unix()
	}
	var scope []string
	for _, s := range strings.Split(r.FormValue("stacks"), ",") {
		if s = strings.TrimSpace(s); s != "" {
			scope = append(scope, s)
		}
	}
	t, err := c.store.PrepareToken(r.Context(), kind, owner, v.Login, r.FormValue("name"), r.FormValue("level"),
		scope, expires)
	if err != nil {
		c.renderTokens(w, r, v, http.StatusBadRequest, map[string]any{"Error": err.Error()})
		return
	}
	value, err := c.store.CreateAccessToken(r.Context(), t)
	if err != nil {
		c.serverError(w, err)
		return
	}
	c.audit(r, v, "token.create", string(kind)+":"+owner,
		map[string]any{"kind": string(kind), "token": t.ID, "name": t.Name, "level": t.Level.String()})
	w.Header().Set("Cache-Control", "no-store") // the response contains the secret
	c.renderTokens(w, r, v, http.StatusOK, map[string]any{"NewToken": value, "NewTokenName": t.Name})
}

func (c *Console) revokeToken(w http.ResponseWriter, r *http.Request, v viewer) {
	kind := tokens.Kind(r.FormValue("kind"))
	owner, status, err := c.tokenOwner(r, v, kind)
	if err != nil {
		if status == http.StatusForbidden {
			c.forbidden(w, v, err.Error())
			return
		}
		back(w, r, "/settings/tokens", err.Error())
		return
	}
	if err := c.store.RevokeToken(r.Context(), r.PathValue("id"), kind, owner); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			back(w, r, "/settings/tokens", "That token no longer exists.")
			return
		}
		c.serverError(w, err)
		return
	}
	c.audit(r, v, "token.revoke", string(kind)+":"+owner, map[string]any{"kind": string(kind), "token": r.PathValue("id")})
	back(w, r, "/settings/tokens", "Token revoked. It stopped working immediately.")
}

func (c *Console) setTokenLifetime(w http.ResponseWriter, r *http.Request, v viewer) {
	days, err := strconv.Atoi(r.FormValue("days"))
	if err != nil || days < 0 || days > 3650 {
		back(w, r, "/settings/tokens", "Enter a number of days (0 for no limit).")
		return
	}
	if err := c.store.SetTokenMaxLifetime(r.Context(), time.Duration(days)*24*time.Hour); err != nil {
		c.serverError(w, err)
		return
	}
	c.audit(r, v, "org.token-lifetime", c.org, map[string]any{"days": days})
	msg := "New tokens may now live at most " + strconv.Itoa(days) + " days."
	if days == 0 {
		msg = "New tokens may now live forever."
	}
	back(w, r, "/settings/tokens", msg)
}
