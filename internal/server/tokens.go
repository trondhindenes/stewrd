package server

import (
	"fmt"
	"net/http"

	"stewrd/internal/access"
	"stewrd/internal/store"
	"stewrd/internal/tokens"
)

// Access token management (TH-475). Personal tokens are managed by their user; team and org
// tokens by org admins. Requests must use a personal token: team and org tokens can't create
// more tokens.

// CreateTokenRequest creates a token.
type CreateTokenRequest struct {
	Name string `json:"name"`
	// Level caps what a personal or team token may do, and is an org token's access level on
	// every stack: "read", "write" or "admin". Personal and team tokens default to no cap; org
	// tokens must set it.
	Level string `json:"level,omitempty"`
	// Stacks limits the token to these projects ("web") or stacks ("web/dev"). Empty: all.
	Stacks []string `json:"stacks,omitempty"`
	// Expires is a unix time; 0 means never (or the org's maximum lifetime, if one is set).
	Expires int64 `json:"expires,omitempty"`
}

// CreateTokenResponse returns the new token's value; it's shown only this once.
type CreateTokenResponse struct {
	ID         string `json:"id"`
	TokenValue string `json:"tokenValue"`
	Expires    int64  `json:"expires,omitempty"`
}

// TokenInfo describes a token, without its value.
type TokenInfo struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Kind       string   `json:"kind"`
	Owner      string   `json:"owner"`
	Level      string   `json:"level"`
	Stacks     []string `json:"stacks,omitempty"`
	Created    int64    `json:"created"`
	Expires    int64    `json:"expires,omitempty"`
	LastUsed   int64    `json:"lastUsed,omitempty"`
	LastUsedIP string   `json:"lastUsedIp,omitempty"`
	CreatedBy  string   `json:"createdBy,omitempty"`
}

type ListTokensResponse struct {
	Tokens []TokenInfo `json:"tokens"`
}

func tokenInfo(t store.Token) TokenInfo {
	return TokenInfo{ID: t.ID, Name: t.Name, Kind: string(t.Kind), Owner: t.Owner, Level: t.Level.String(),
		Stacks: t.Stacks, Created: t.Created, Expires: t.Expires, LastUsed: t.LastUsed,
		LastUsedIP: t.LastUsedIP, CreatedBy: t.CreatedBy}
}

func (s *Server) tokenRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/user/tokens", s.user(s.personalOnly(s.listTokens(tokens.Personal))))
	mux.HandleFunc("POST /api/user/tokens", s.audited("token.create", s.user(s.personalOnly(s.createToken(tokens.Personal)))))
	mux.HandleFunc("DELETE /api/user/tokens/{id}", s.audited("token.revoke", s.user(s.personalOnly(s.revokeToken(tokens.Personal)))))
	mux.HandleFunc("GET /api/orgs/{org}/teams/{team}/tokens", s.user(s.orgAdmin(s.listTokens(tokens.Team))))
	mux.HandleFunc("POST /api/orgs/{org}/teams/{team}/tokens", s.audited("token.create", s.user(s.orgAdmin(s.createToken(tokens.Team)))))
	mux.HandleFunc("DELETE /api/orgs/{org}/teams/{team}/tokens/{id}", s.audited("token.revoke", s.user(s.orgAdmin(s.revokeToken(tokens.Team)))))
	mux.HandleFunc("GET /api/orgs/{org}/tokens", s.user(s.orgAdmin(s.listTokens(tokens.Org))))
	mux.HandleFunc("POST /api/orgs/{org}/tokens", s.audited("token.create", s.user(s.orgAdmin(s.createToken(tokens.Org)))))
	mux.HandleFunc("DELETE /api/orgs/{org}/tokens/{id}", s.audited("token.revoke", s.user(s.orgAdmin(s.revokeToken(tokens.Org)))))
}

// personalOnly requires the request to use a personal token.
func (s *Server) personalOnly(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !principalFrom(r).personal() {
			writeError(w, http.StatusForbidden, "Forbidden: use a personal token to manage tokens")
			return
		}
		h(w, r)
	}
}

// orgAdmin requires a personal token of an org admin.
func (s *Server) orgAdmin(h http.HandlerFunc) http.HandlerFunc {
	return s.personalOnly(func(w http.ResponseWriter, r *http.Request) {
		if principalFrom(r).user.Role != access.RoleAdmin {
			writeError(w, http.StatusForbidden, "Forbidden: only org admins can manage team and org tokens")
			return
		}
		h(w, r)
	})
}

// tokenOwner is who tokens of kind belong to for this request.
func (s *Server) tokenOwner(w http.ResponseWriter, r *http.Request, kind tokens.Kind) (string, bool) {
	switch kind {
	case tokens.Personal:
		return principalFrom(r).user.Login, true
	case tokens.Team:
		team := r.PathValue("team")
		ok, err := s.store.TeamExists(r.Context(), team)
		if err != nil {
			s.internalError(w, r, err)
			return "", false
		}
		if !ok {
			writeError(w, http.StatusNotFound, fmt.Sprintf("Team '%s' not found", team))
			return "", false
		}
		return team, true
	default:
		return s.cfg.Org, true
	}
}

func (s *Server) listTokens(kind tokens.Kind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		owner, ok := s.tokenOwner(w, r, kind)
		if !ok {
			return
		}
		list, err := s.store.ListTokens(r.Context(), kind, owner)
		if err != nil {
			s.internalError(w, r, err)
			return
		}
		resp := ListTokensResponse{Tokens: []TokenInfo{}}
		for _, t := range list {
			resp.Tokens = append(resp.Tokens, tokenInfo(t))
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func (s *Server) createToken(kind tokens.Kind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		owner, ok := s.tokenOwner(w, r, kind)
		if !ok {
			return
		}
		var req CreateTokenRequest
		if err := readJSON(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		t, err := s.NewToken(r, kind, owner, req)
		if err != nil {
			writeError(w, http.StatusBadRequest, "Bad Request: "+err.Error())
			return
		}
		value, err := s.store.CreateAccessToken(r.Context(), t)
		if err != nil {
			s.internalError(w, r, err)
			return
		}
		auditTarget(r, string(kind)+":"+owner)
		auditDetail(r, "kind", string(kind))
		auditDetail(r, "token", t.ID)
		auditDetail(r, "name", t.Name)
		auditDetail(r, "level", t.Level.String())
		writeJSON(w, http.StatusOK, CreateTokenResponse{ID: t.ID, TokenValue: value, Expires: t.Expires})
	}
}

func (s *Server) revokeToken(kind tokens.Kind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		owner, ok := s.tokenOwner(w, r, kind)
		if !ok {
			return
		}
		auditTarget(r, string(kind)+":"+owner)
		auditDetail(r, "kind", string(kind))
		auditDetail(r, "token", r.PathValue("id"))
		if err := s.store.RevokeToken(r.Context(), r.PathValue("id"), kind, owner); err != nil {
			s.notFoundOr(w, r, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// NewToken validates a token request and applies the org's maximum lifetime.
func (s *Server) NewToken(r *http.Request, kind tokens.Kind, owner string, req CreateTokenRequest) (*store.Token, error) {
	return s.store.PrepareToken(r.Context(), kind, owner, principalFrom(r).user.Login,
		req.Name, req.Level, req.Stacks, req.Expires)
}
