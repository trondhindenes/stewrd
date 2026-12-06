// Package console serves a small read-only web console: stacks, their resources, outputs and
// update history. Paths mirror the links the pulumi CLI prints ("View in browser"), i.e.
// /{org}/{project}/{stack} and /{org}/{project}/{stack}/updates/{version}, so setting
// PULUMI_CONSOLE_DOMAIN=<this host> on the client makes those links open here.
package console

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pulumi/pulumi/sdk/v3/go/common/apitype"

	"stewrd/internal/access"
	"stewrd/internal/store"
	"stewrd/internal/tokens"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static/*
var staticFS embed.FS

const cookieName = "stewrd_session"

type Console struct {
	store *store.Store
	org   string // the installation's org
	log   *slog.Logger
	pages map[string]*template.Template
	opts  Options

	shutdownOnce sync.Once
	shutdown     chan struct{}
	sso          *ssoClient
}

// Options tunes the console. The zero value is a sensible default.
type Options struct {
	// LiveFallbackPoll is how often a live view re-checks the database even without a
	// notification (to notice expired leases, or a missed notification). Default 5s.
	LiveFallbackPoll time.Duration
	// Warning, if set, is shown as a banner on every page to org admins (e.g. "the master key
	// is in a local file").
	Warning string
	// Audit records an audit entry. Default: store it. The server passes its own, which also
	// streams entries.
	Audit func(context.Context, *store.AuditEntry)
	// SSO, if set, enables sign-in with an OpenID Connect identity provider.
	SSO *SSOConfig
	// DisableTokenLogin turns off signing in to the console with an access token (with SSO).
	DisableTokenLogin bool
	// SessionTTL is how long a console session lasts. Default 8h.
	SessionTTL time.Duration
	// PublicURL is the console's external URL (e.g. https://pulumi.example.com), used for the
	// SSO callback and to always mark cookies Secure on https. Default: derived from requests.
	PublicURL string
}

func New(st *store.Store, org string, log *slog.Logger, opts ...Options) (*Console, error) {
	c := &Console{store: st, org: org, log: log, pages: map[string]*template.Template{},
		shutdown: make(chan struct{})}
	if len(opts) > 0 {
		c.opts = opts[0]
	}
	if c.opts.LiveFallbackPoll <= 0 {
		c.opts.LiveFallbackPoll = 5 * time.Second
	}
	if c.opts.SessionTTL <= 0 {
		c.opts.SessionTTL = 8 * time.Hour
	}
	if c.opts.SSO != nil {
		c.sso = &ssoClient{cfg: *c.opts.SSO}
	}
	if c.opts.Audit == nil {
		c.opts.Audit = func(ctx context.Context, e *store.AuditEntry) {
			if err := st.AppendAudit(ctx, e); err != nil {
				log.Error("AUDIT: could not record entry", "err", err, "action", e.Action)
			}
		}
	}
	for _, page := range []string{"login", "stacks", "overview", "resources", "updates", "update",
		"members", "teams", "access", "tokens", "audit", "clilogin"} {
		t, err := template.New("layout.html").Funcs(funcs).ParseFS(templateFS,
			"templates/layout.html", "templates/partials.html", "templates/"+page+".html")
		if err != nil {
			return nil, fmt.Errorf("parsing %s template: %w", page, err)
		}
		c.pages[page] = t
	}
	return c, nil
}

// Shutdown ends every open live stream, so browsers reconnect (to another server) while the HTTP
// server waits for ordinary requests to finish. Register it with http.Server.RegisterOnShutdown.
func (c *Console) Shutdown() {
	c.shutdownOnce.Do(func() { close(c.shutdown) })
}

// ReservedOrgNames are the top-level paths stewrd serves itself. An org with one of these names
// would have its console page (/{org}) shadowed, so the server refuses to start with one. The
// console's own entries are checked against its routes by a test; "api", "healthz" and "readyz"
// are routed by internal/server before the console sees a request.
var ReservedOrgNames = []string{"api", "auth", "cli-login", "healthz", "login", "logout", "readyz",
	"settings", "static", "welcome"}

// CheckOrgName returns an error if org can't be used as the installation's org name.
func CheckOrgName(org string) error {
	for _, r := range ReservedOrgNames {
		if strings.EqualFold(org, r) {
			return fmt.Errorf("org name %q clashes with the console's /%s path; choose another STEWRD_ORG "+
				"(reserved: %s)", org, r, strings.Join(ReservedOrgNames, ", "))
		}
	}
	return nil
}

// routeMux is a ServeMux that remembers its patterns, so tests can see every route.
type routeMux struct {
	*http.ServeMux
	patterns []string
}

func (m *routeMux) Handle(pattern string, h http.Handler) {
	m.patterns = append(m.patterns, pattern)
	m.ServeMux.Handle(pattern, h)
}

func (m *routeMux) HandleFunc(pattern string, h func(http.ResponseWriter, *http.Request)) {
	m.patterns = append(m.patterns, pattern)
	m.ServeMux.HandleFunc(pattern, h)
}

func (c *Console) Handler() http.Handler {
	return securityHeaders(sameOrigin(c.routes()))
}

func (c *Console) routes() *routeMux {
	mux := &routeMux{ServeMux: http.NewServeMux()}
	static, _ := fs.Sub(staticFS, "static")
	mux.Handle("GET /static/{file}", http.StripPrefix("/static/", http.FileServerFS(static)))
	mux.HandleFunc("GET /login", c.loginPage)
	mux.HandleFunc("POST /login", c.login)
	mux.HandleFunc("POST /logout", c.logout)
	if c.sso != nil {
		mux.HandleFunc("GET /auth/login", c.ssoLogin)
		mux.HandleFunc("GET /auth/callback", c.ssoCallback)
	}
	// The pulumi CLI's browser login (works with any sign-in method).
	mux.HandleFunc("GET /cli-login", c.auth(c.cliLoginPage))
	mux.HandleFunc("POST /cli-login", c.auth(c.cliLogin))
	mux.HandleFunc("GET /welcome/cli", c.auth(c.cliWelcome))
	mux.HandleFunc("GET /{$}", c.auth(c.stacks))
	mux.HandleFunc("GET /{org}", c.auth(c.stacks))
	mux.HandleFunc("GET /{org}/{project}/{stack}", c.auth(c.withStack(c.overview)))
	mux.HandleFunc("GET /{org}/{project}/{stack}/resources", c.auth(c.withStack(c.resources)))
	mux.HandleFunc("GET /{org}/{project}/{stack}/updates", c.auth(c.withStack(c.updates)))
	mux.HandleFunc("GET /{org}/{project}/{stack}/updates/{version}", c.auth(c.withStack(c.update)))
	mux.HandleFunc("GET /{org}/{project}/{stack}/previews/{updateID}", c.auth(c.withStack(c.preview)))
	mux.HandleFunc("GET /{org}/{project}/{stack}/updates/{version}/live", c.auth(c.withStack(c.liveByVersion)))
	mux.HandleFunc("GET /{org}/{project}/{stack}/previews/{updateID}/live", c.auth(c.withStack(c.liveByID)))
	mux.HandleFunc("GET /{org}/{project}/{stack}/access", c.auth(c.withStack(c.accessPage)))
	mux.HandleFunc("POST /{org}/{project}/{stack}/access", c.auth(c.withStack(c.setAccess)))

	// Org administration (org admins only).
	mux.HandleFunc("GET /settings/members", c.auth(c.admin(c.membersPage)))
	mux.HandleFunc("POST /settings/members", c.auth(c.admin(c.addMember)))
	mux.HandleFunc("POST /settings/members/{login}", c.auth(c.admin(c.updateMember)))
	mux.HandleFunc("POST /settings/default-access", c.auth(c.admin(c.setDefaultAccess)))
	mux.HandleFunc("GET /settings/tokens", c.auth(c.tokensPage))
	mux.HandleFunc("POST /settings/tokens", c.auth(c.createToken))
	mux.HandleFunc("POST /settings/tokens/{id}/revoke", c.auth(c.revokeToken))
	mux.HandleFunc("POST /settings/token-lifetime", c.auth(c.admin(c.setTokenLifetime)))
	mux.HandleFunc("GET /settings/audit", c.auth(c.admin(c.auditPage)))
	mux.HandleFunc("GET /settings/audit/export", c.auth(c.admin(c.auditExport)))
	mux.HandleFunc("GET /settings/teams", c.auth(c.admin(c.teamsPage)))
	mux.HandleFunc("POST /settings/teams", c.auth(c.admin(c.createTeam)))
	mux.HandleFunc("POST /settings/teams/{team}/members", c.auth(c.admin(c.addTeamMember)))
	mux.HandleFunc("POST /settings/teams/{team}/members/{login}/remove", c.auth(c.admin(c.removeTeamMember)))
	mux.HandleFunc("POST /settings/teams/{team}/delete", c.auth(c.admin(c.deleteTeam)))

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		c.notFound(w, r, "Page not found")
	})
	return mux
}

// sameOrigin rejects state-changing requests that come from another site (CSRF). Session cookies
// are SameSite=Lax too; this also covers browsers and setups where that isn't enough.
func sameOrigin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
				http.Error(w, "cross-site request refused", http.StatusForbidden)
				return
			}
			if o := r.Header.Get("Origin"); o != "" {
				if u, err := url.Parse(o); err != nil || u.Host != r.Host {
					http.Error(w, "cross-site request refused", http.StatusForbidden)
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self'; img-src 'self' data:")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}

// ---- auth ----

// viewer is the signed-in user.
type viewer struct {
	Login string
	Role  access.Role
	Org   string
	user  *store.User
}

func (v viewer) IsAdmin() bool { return v.Role == access.RoleAdmin }

type ctxHandler func(w http.ResponseWriter, r *http.Request, v viewer)

// auth requires a console session for an enabled user.
func (c *Console) auth(h ctxHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if ck, err := r.Cookie(cookieName); err == nil {
			if login, err := c.store.LookupSession(r.Context(), ck.Value); err == nil {
				if u, err := c.store.GetUser(r.Context(), login); err == nil && !u.Disabled {
					h(w, r, viewer{Login: u.Login, Role: u.Role, Org: c.org, user: u})
					return
				}
			}
		}
		http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
	}
}

// admin requires an org admin.
func (c *Console) admin(h ctxHandler) ctxHandler {
	return func(w http.ResponseWriter, r *http.Request, v viewer) {
		if !v.IsAdmin() {
			c.forbidden(w, v, "Only org admins can manage members and teams.")
			return
		}
		h(w, r, v)
	}
}

func (c *Console) forbidden(w http.ResponseWriter, v viewer, msg string) {
	c.render(w, http.StatusForbidden, "stacks", map[string]any{"Viewer": v, "Forbidden": msg})
}

func safeNext(next string) string {
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.HasPrefix(next, "/\\") {
		return "/"
	}
	return next
}

func (c *Console) loginPage(w http.ResponseWriter, r *http.Request) {
	c.render(w, http.StatusOK, "login", c.loginData(safeNext(r.URL.Query().Get("next"))))
}

func (c *Console) loginData(next string) map[string]any {
	return map[string]any{"Next": next, "SSO": c.sso != nil, "TokenLogin": !c.opts.DisableTokenLogin}
}

// startSession signs login in to the console.
func (c *Console) startSession(w http.ResponseWriter, r *http.Request, login string) error {
	sid, err := c.store.CreateSession(r.Context(), login, c.opts.SessionTTL)
	if err != nil {
		return err
	}
	secure := r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" ||
		strings.HasPrefix(c.opts.PublicURL, "https://")
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: sid, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode,
		Secure: secure, MaxAge: int(c.opts.SessionTTL.Seconds()),
	})
	return nil
}

func (c *Console) login(w http.ResponseWriter, r *http.Request) {
	if c.opts.DisableTokenLogin {
		http.Error(w, "signing in with a token is turned off; use single sign-on", http.StatusForbidden)
		return
	}
	next := safeNext(r.FormValue("next"))
	tok := strings.TrimSpace(r.FormValue("token"))
	// Only personal tokens can sign in to the console; team and org tokens are for automation.
	var login string
	ip := r.RemoteAddr
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		ip = h
	}
	t, err := c.store.LookupAccessToken(r.Context(), tok, ip)
	if err == nil && t.Kind != tokens.Personal {
		err = store.ErrNotFound
	}
	if err == nil {
		login = t.Owner
		if u, uerr := c.store.GetUser(r.Context(), login); uerr != nil || u.Disabled {
			err = store.ErrNotFound
		}
	}
	if tok == "" || err != nil {
		c.record(r, &store.AuditEntry{ActorKind: "anonymous", Action: "console.sign-in", Result: "failed"})
		data := c.loginData(next)
		data["Error"] = "That access token isn't valid."
		c.render(w, http.StatusUnauthorized, "login", data)
		return
	}
	if err := c.startSession(w, r, login); err != nil {
		c.serverError(w, err)
		return
	}
	c.record(r, &store.AuditEntry{ActorKind: "user", Actor: login, TokenID: t.ID, Action: "console.sign-in",
		Result: "ok"})
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func (c *Console) logout(w http.ResponseWriter, r *http.Request) {
	if ck, err := r.Cookie(cookieName); err == nil {
		_ = c.store.DeleteSession(r.Context(), ck.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1, HttpOnly: true})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// ---- rendering ----

func (c *Console) render(w http.ResponseWriter, status int, page string, data map[string]any) {
	if v, ok := data["Viewer"].(viewer); ok && c.opts.Warning != "" && v.IsAdmin() {
		data["Warning"] = c.opts.Warning
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := c.pages[page].ExecuteTemplate(w, "layout.html", data); err != nil {
		c.log.Error("rendering console page", "page", page, "err", err)
	}
}

func (c *Console) notFound(w http.ResponseWriter, r *http.Request, msg string) {
	c.log.Warn("console 404", "path", r.URL.Path, "reason", msg)
	c.render(w, http.StatusNotFound, "stacks", map[string]any{"NotFound": msg})
}

func (c *Console) serverError(w http.ResponseWriter, err error) {
	c.log.Error("console error", "err", err)
	http.Error(w, "Internal Server Error", http.StatusInternalServerError)
}

// ---- stacks list ----

type stackRow struct {
	Org, Project, Name string
	Path               string
	LastUpdate         *int64
	ResourceCount      *int
	LastKind           string
	LastStatus         string
	Locked             bool
	Tags               map[string]string
}

// projectGroup is a project and its stacks, as the stacks list shows them.
type projectGroup struct {
	Org, Project string
	Stacks       []stackRow
}

func (c *Console) stacks(w http.ResponseWriter, r *http.Request, v viewer) {
	org := r.PathValue("org")
	if org != "" && org != c.org {
		c.notFound(w, r, fmt.Sprintf("Organization %q not found", org))
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	items, err := c.store.ListStacks(r.Context(), store.StackListFilter{Orgs: []string{c.org}})
	if err != nil {
		c.serverError(w, err)
		return
	}
	def, err := c.store.DefaultAccessLevel(r.Context())
	if err != nil {
		c.serverError(w, err)
		return
	}
	grants, err := c.store.AllGrants(r.Context())
	if err != nil {
		c.serverError(w, err)
		return
	}
	var rows []stackRow
	for _, it := range items {
		if !access.Allows(access.Effective(v.user.Subject(), def, grants[it.ID]), access.ViewStack) {
			continue
		}
		full := it.Org + "/" + it.Project + "/" + it.Name
		if q != "" && !strings.Contains(strings.ToLower(full), strings.ToLower(q)) {
			continue
		}
		rows = append(rows, stackRow{
			Org: it.Org, Project: it.Project, Name: it.Name, Path: "/" + full,
			LastUpdate: it.LastUpdate, ResourceCount: it.ResourceCount,
			LastKind: it.LastKind, LastStatus: it.LastStatus, Locked: it.ActiveUpdate != "", Tags: it.Tags,
		})
	}
	// Most recently updated first: stacks within a project, and projects by their latest stack.
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i].LastUpdate, rows[j].LastUpdate
		if (a == nil) != (b == nil) {
			return a != nil
		}
		if a != nil && *a != *b {
			return *a > *b
		}
		return rows[i].Path < rows[j].Path
	})
	var groups []*projectGroup
	byProject := map[string]*projectGroup{}
	for _, row := range rows {
		key := row.Org + "/" + row.Project
		g := byProject[key]
		if g == nil {
			g = &projectGroup{Org: row.Org, Project: row.Project}
			byProject[key] = g
			groups = append(groups, g)
		}
		g.Stacks = append(g.Stacks, row)
	}
	c.render(w, http.StatusOK, "stacks", map[string]any{
		"Viewer": v, "Org": org, "Query": q, "Projects": groups, "StackCount": len(rows),
		"Title": "Stacks",
	})
}

// ---- stack pages ----

type stackCtx struct {
	*store.Stack
	Path   string
	Locked bool
	// LiveURL links to the running update's page, when there is one.
	LiveURL string
	// Level is the viewer's access level on the stack.
	Level access.Level
}

// CanManageAccess reports whether the viewer may change who has access to the stack.
func (s stackCtx) CanManageAccess() bool { return access.Allows(s.Level, access.ManageAccess) }

type stackHandler func(w http.ResponseWriter, r *http.Request, v viewer, st stackCtx)

func (c *Console) withStack(h stackHandler) ctxHandler {
	return func(w http.ResponseWriter, r *http.Request, v viewer) {
		org, project, name := r.PathValue("org"), r.PathValue("project"), r.PathValue("stack")
		notFound := func() { c.notFound(w, r, fmt.Sprintf("Stack %s/%s/%s not found", org, project, name)) }
		if org != c.org {
			notFound()
			return
		}
		st, err := c.store.GetStack(r.Context(), org, project, name)
		if errors.Is(err, store.ErrNotFound) {
			notFound()
			return
		}
		if err != nil {
			c.serverError(w, err)
			return
		}
		level, err := c.levelOn(r, v, st)
		if err != nil {
			c.serverError(w, err)
			return
		}
		if level == access.None {
			notFound() // don't reveal stacks the viewer can't see
			return
		}
		sc := stackCtx{Stack: st, Path: "/" + org + "/" + project + "/" + name, Level: level}
		if st.ActiveUpdate != "" {
			if u, err := c.store.GetUpdate(r.Context(), st.ID, st.ActiveUpdate); err == nil &&
				u.Status == "running" && u.LeaseExpires > time.Now().Unix() {
				sc.Locked = true
				if u.Kind == "preview" {
					sc.LiveURL = sc.Path + "/previews/" + u.ID
				} else {
					sc.LiveURL = fmt.Sprintf("%s/updates/%d", sc.Path, u.Version)
				}
			}
		}
		h(w, r, v, sc)
	}
}

func (c *Console) levelOn(r *http.Request, v viewer, st *store.Stack) (access.Level, error) {
	def, err := c.store.DefaultAccessLevel(r.Context())
	if err != nil {
		return access.None, err
	}
	grants, err := c.store.StackGrants(r.Context(), st.ID)
	if err != nil {
		return access.None, err
	}
	return access.Effective(v.user.Subject(), def, grants), nil
}

func (c *Console) basePage(v viewer, st stackCtx, tab string) map[string]any {
	return map[string]any{"Viewer": v, "Org": st.Org, "Stack": st, "Tab": tab, "Title": st.Name + " · " + st.Project}
}

// loadState returns the deployment at version (<0 = latest) and the update that produced it.
func (c *Console) loadState(r *http.Request, st stackCtx, version int) (*apitype.DeploymentV3, error) {
	b, _, err := c.store.LatestCheckpoint(r.Context(), st.ID, version)
	if errors.Is(err, store.ErrNotFound) {
		return &apitype.DeploymentV3{}, nil
	}
	if err != nil {
		return nil, err
	}
	var ud apitype.UntypedDeployment
	if err := json.Unmarshal(b, &ud); err != nil {
		return nil, err
	}
	var dep apitype.DeploymentV3
	if len(ud.Deployment) > 0 {
		if err := json.Unmarshal(ud.Deployment, &dep); err != nil {
			return nil, err
		}
	}
	return &dep, nil
}

func (c *Console) overview(w http.ResponseWriter, r *http.Request, v viewer, st stackCtx) {
	dep, err := c.loadState(r, st, st.Version)
	if err != nil {
		c.serverError(w, err)
		return
	}
	ups, err := c.store.History(r.Context(), st.ID, 5, 0)
	if err != nil {
		c.serverError(w, err)
		return
	}
	data := c.basePage(v, st, "overview")
	data["Outputs"] = stackOutputs(dep)
	data["ResourceCount"] = len(dep.Resources)
	data["Updates"] = updateRows(ups)
	data["Tags"] = sortedTags(st.Tags)
	if len(ups) > 0 {
		data["Last"] = updateRows(ups[:1])[0]
	}
	c.render(w, http.StatusOK, "overview", data)
}

func (c *Console) resources(w http.ResponseWriter, r *http.Request, v viewer, st stackCtx) {
	dep, err := c.loadState(r, st, st.Version)
	if err != nil {
		c.serverError(w, err)
		return
	}
	ops, err := c.lastOps(r, st)
	if err != nil {
		c.serverError(w, err)
		return
	}
	rows := resourceRows(dep, ops)
	typeFilter := r.URL.Query().Get("type")
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	types := map[string]int{}
	var shown []resourceRow
	for _, row := range rows {
		types[row.Type]++
		if typeFilter != "" && row.Type != typeFilter {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(row.URN+" "+row.ID), q) {
			continue
		}
		shown = append(shown, row)
	}
	typeList := make([]string, 0, len(types))
	for t := range types {
		typeList = append(typeList, t)
	}
	sort.Strings(typeList)

	data := c.basePage(v, st, "resources")
	data["Resources"] = shown
	data["Total"] = len(rows)
	data["Types"] = typeList
	data["TypeFilter"] = typeFilter
	data["Query"] = r.URL.Query().Get("q")
	data["Flat"] = typeFilter != "" || q != ""
	if urn := r.URL.Query().Get("urn"); urn != "" {
		data["SelectedURN"] = urn
		for _, res := range dep.Resources {
			if string(res.URN) == urn {
				data["Selected"] = resourceDetail(res, ops[urn])
			}
		}
		if data["Selected"] == nil {
			data["SelectedMissing"] = urn
		}
	}
	c.render(w, http.StatusOK, "resources", data)
}

func (c *Console) updates(w http.ResponseWriter, r *http.Request, v viewer, st stackCtx) {
	ups, err := c.store.History(r.Context(), st.ID, 0, 0)
	if err != nil {
		c.serverError(w, err)
		return
	}
	data := c.basePage(v, st, "updates")
	data["Updates"] = updateRows(ups)
	c.render(w, http.StatusOK, "updates", data)
}

func (c *Console) update(w http.ResponseWriter, r *http.Request, v viewer, st stackCtx) {
	version, err := strconv.Atoi(r.PathValue("version"))
	if err != nil {
		c.notFound(w, r, "Update not found")
		return
	}
	u, err := c.store.UpdateByVersion(r.Context(), st.ID, version)
	if errors.Is(err, store.ErrNotFound) {
		c.notFound(w, r, fmt.Sprintf("Update %d not found for %s", version, st.Path[1:]))
		return
	}
	if err != nil {
		c.serverError(w, err)
		return
	}
	c.renderUpdate(w, r, v, st, u)
}

// preview serves the "View Live" link the CLI prints for previews (…/previews/{updateID}).
func (c *Console) preview(w http.ResponseWriter, r *http.Request, v viewer, st stackCtx) {
	u, err := c.store.GetUpdate(r.Context(), st.ID, r.PathValue("updateID"))
	if errors.Is(err, store.ErrNotFound) || (err == nil && u.Kind != "preview") {
		c.notFound(w, r, "Preview not found")
		return
	}
	if err != nil {
		c.serverError(w, err)
		return
	}
	c.renderUpdate(w, r, v, st, u)
}

func (c *Console) renderUpdate(w http.ResponseWriter, r *http.Request, v viewer, st stackCtx, u *store.Update) {
	preview := u.Kind == "preview"
	events, err := c.store.Events(r.Context(), u.ID)
	if err != nil {
		c.serverError(w, err)
		return
	}
	var prog apitype.UpdateProgramRequest
	_ = json.Unmarshal(u.Program, &prog)

	data := c.basePage(v, st, "updates")
	data["Update"] = updateRows([]*store.Update{u})[0]
	data["IsPreview"] = preview
	data["EventsExpired"] = u.EventsExpired
	// While the update runs, the page streams progress instead of showing the stored timeline.
	if !terminal(u.Status) {
		data["Live"] = true
		data["LiveStatus"] = liveStatus(u)
		if preview {
			data["StreamURL"] = st.Path + "/previews/" + u.ID + "/live"
		} else {
			data["StreamURL"] = fmt.Sprintf("%s/updates/%d/live", st.Path, u.Version)
		}
		data["StartTime"] = u.StartTime
		if data["StartTime"] == int64(0) {
			data["StartTime"] = u.Created
		}
	}
	data["Log"] = logLines(events, preview, u.StartTime)
	data["Config"] = configRows(prog.Config)
	data["Environment"] = sortedTags(prog.Metadata.Environment)
	if preview {
		data["Title"] = "Preview · " + st.Name
	} else {
		dep, err := c.loadState(r, st, u.Version)
		if err != nil {
			c.serverError(w, err)
			return
		}
		data["Outputs"] = stackOutputs(dep)
		data["Resources"] = resourceRows(dep, opsFromEvents(events))
		data["Title"] = fmt.Sprintf("Update #%d · %s", u.Version, st.Name)
	}
	c.render(w, http.StatusOK, "update", data)
}

// lastOps returns, per URN, the most recent real change (anything but "same") across the last
// historyDepth updates, with the version that made it. A failure in the latest update wins, so
// the resource shows as failed until a later update succeeds for it.
func (c *Console) lastOps(r *http.Request, st stackCtx) (map[string]resourceOp, error) {
	const historyDepth = 50
	ups, err := c.store.History(r.Context(), st.ID, historyDepth, 0)
	if err != nil {
		return nil, err
	}
	out := map[string]resourceOp{}
	for i, u := range ups {
		events, err := c.store.Events(r.Context(), u.ID)
		if err != nil {
			return nil, err
		}
		for urn, op := range opsFromEvents(events) {
			if _, seen := out[urn]; seen {
				continue
			}
			if op.Failed && i > 0 {
				continue // an older failure was superseded by later updates
			}
			if op.Op == "same" && !op.Failed {
				continue
			}
			op.Version = u.Version
			out[urn] = op
		}
	}
	return out, nil
}
