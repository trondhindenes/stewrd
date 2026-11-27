package server

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"stewrd/internal/obs"
	"strconv"
	"strings"
	"time"

	"github.com/pulumi/pulumi/sdk/v3/go/common/apitype"
	"github.com/pulumi/pulumi/sdk/v3/go/common/tokens"

	"stewrd/internal/access"
	"stewrd/internal/keys"
	"stewrd/internal/store"
	accesstokens "stewrd/internal/tokens"
)

// ---- identity ----

// capabilities advertises delta checkpoints and batch encryption (see delta.go). Everything else
// (journaling, begin-update, ...) is left out, so the CLI uses its plain code paths for those.
func (s *Server) capabilities(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, apitype.CapabilitiesResponse{Capabilities: s.capabilityList()})
}

func (s *Server) cliVersion(w http.ResponseWriter, _ *http.Request) {
	writeError(w, http.StatusNotFound, "Not Found")
}

// Mirrors the unexported serviceUser type in pkg/backend/httpstate/client/client.go.
type serviceUserInfo struct {
	Name        string `json:"name"`
	GitHubLogin string `json:"githubLogin"`
	AvatarURL   string `json:"avatarUrl"`
}

type serviceTokenInfo struct {
	Name string `json:"name"`
}

type serviceUser struct {
	ID            string            `json:"id"`
	GitHubLogin   string            `json:"githubLogin"`
	Name          string            `json:"name"`
	Email         string            `json:"email"`
	AvatarURL     string            `json:"avatarUrl"`
	Organizations []serviceUserInfo `json:"organizations"`
	Identities    []string          `json:"identities"`
	TokenInfo     *serviceTokenInfo `json:"tokenInfo,omitempty"`
}

func (s *Server) getUser(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	name, email := p.login(), ""
	if p.user != nil {
		email = p.user.Email
		if p.user.Name != "" {
			name = p.user.Name
		}
	}
	// There are no personal orgs (ADR 0001): every user belongs to the installation's one org.
	writeJSON(w, http.StatusOK, serviceUser{
		ID: p.login(), GitHubLogin: p.login(), Name: name, Email: email,
		Organizations: []serviceUserInfo{{Name: s.cfg.Org, GitHubLogin: s.cfg.Org}},
		Identities:    []string{},
		TokenInfo:     &serviceTokenInfo{Name: p.token.Name},
	})
}

func (s *Server) getDefaultOrg(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, apitype.GetDefaultOrganizationResponse{GitHubLogin: s.cfg.Org})
}

// ---- stacks ----

func (s *Server) listStacks(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	items, err := s.store.ListStacks(r.Context(), store.StackListFilter{
		Orgs: []string{s.cfg.Org}, Org: q.Get("organization"), Project: q.Get("project"),
		TagName: q.Get("tagName"), TagValue: q.Get("tagValue"),
	})
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	readable, err := s.readable(r, items)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	resp := apitype.ListStacksResponse{Stacks: []apitype.StackSummary{}}
	for _, it := range readable {
		resp.Stacks = append(resp.Stacks, apitype.StackSummary{
			ID: it.ID, OrgName: it.Org, ProjectName: it.Project, StackName: it.Name,
			LastUpdate: it.LastUpdate, ResourceCount: it.ResourceCount,
		})
	}
	writeJSON(w, http.StatusOK, resp)
}

// readable keeps the stacks the requesting user may view.
func (s *Server) readable(r *http.Request, items []store.StackListItem) ([]store.StackListItem, error) {
	def, err := s.store.DefaultAccessLevel(r.Context())
	if err != nil {
		return nil, err
	}
	grants, err := s.store.AllGrants(r.Context())
	if err != nil {
		return nil, err
	}
	p := principalFrom(r)
	var out []store.StackListItem
	for _, it := range items {
		if access.Allows(p.levelOn(def, grants[it.ID], it.Project, it.Name), access.ViewStack) {
			out = append(out, it)
		}
	}
	return out, nil
}

func (s *Server) projectExists(w http.ResponseWriter, r *http.Request) {
	ok, err := s.store.ProjectExists(r.Context(), r.PathValue("org"), r.PathValue("project"))
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) createStack(w http.ResponseWriter, r *http.Request) {
	var req apitype.CreateStackRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	auditTarget(r, r.PathValue("org")+"/"+r.PathValue("project")+"/"+req.StackName)
	if !tokens.IsName(req.StackName) {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid stack name %q", req.StackName))
		return
	}
	if req.Config != nil || req.CreateManagedEnvironment {
		s.log.Warn("createStack: ignoring service-managed config/environment (not supported)")
	}
	st := &store.Stack{
		ID: store.NewID(), Org: r.PathValue("org"), Project: r.PathValue("project"), Name: req.StackName,
		Tags: req.Tags,
	}
	dek, provider, err := s.keys.NewWrappedDEK(r.Context(), st.ID)
	if err != nil {
		s.keyServiceError(w, r, err)
		return
	}
	st.DEK, st.DEKProvider = dek, provider

	var initial []byte
	if req.State != nil {
		initial, err = json.Marshal(req.State)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid initial state")
			return
		}
		st.Version = 1
	}
	// Creating a stack needs a token that may write to it. The creator (the user, or the team for
	// a team token) gets Admin on the new stack (ADR 0001).
	p := principalFrom(r)
	if !inScope(p.token.Stacks, st.Project, st.Name) || p.token.Level < access.Write {
		writeError(w, http.StatusForbidden, "Forbidden: this token can't create stacks here")
		return
	}
	var creator *access.Grant
	switch p.token.Kind {
	case accesstokens.Personal:
		creator = &access.Grant{Kind: access.UserGrant, Name: p.user.Login}
	case accesstokens.Team:
		creator = &access.Grant{Kind: access.TeamGrant, Name: p.token.Owner}
	}
	if err := s.store.CreateStack(r.Context(), st, initial, creator); err != nil {
		if errors.Is(err, store.ErrConflict) {
			writeError(w, http.StatusConflict, fmt.Sprintf("Conflict: Stack '%s' already exists", req.StackName))
			return
		}
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, apitype.CreateStackResponse{})
}

func (s *Server) getStack(w http.ResponseWriter, r *http.Request) {
	st := stackFrom(r)
	tags := st.Tags
	if tags == nil {
		tags = map[string]string{}
	}
	writeJSON(w, http.StatusOK, apitype.Stack{
		ID: st.ID, OrgName: st.Org, ProjectName: st.Project, StackName: tokens.QName(st.Name),
		ActiveUpdate: st.ActiveUpdate, Tags: tags, Version: st.Version,
	})
}

func (s *Server) deleteStack(w http.ResponseWriter, r *http.Request) {
	st := stackFrom(r)
	force := r.URL.Query().Get("force") == "true"
	if !force {
		if st.ActiveUpdate != "" {
			if u, err := s.store.GetUpdate(r.Context(), st.ID, st.ActiveUpdate); err == nil &&
				u.Status == "running" && u.LeaseExpires > time.Now().Unix() {
				writeError(w, http.StatusConflict, "Conflict: an update is currently in progress")
				return
			}
		}
		if n, err := s.resourceCount(r, st, -1); err != nil {
			s.internalError(w, r, err)
			return
		} else if n > 0 {
			// The CLI matches on this exact message to offer --force.
			writeError(w, http.StatusBadRequest, "Bad Request: Stack still contains resources.")
			return
		}
	}
	if err := s.store.DeleteStack(r.Context(), st.ID); err != nil {
		s.internalError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) renameStack(w http.ResponseWriter, r *http.Request) {
	st := stackFrom(r)
	var req apitype.StackRenameRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	name, project := req.NewName, req.NewProject
	auditDetail(r, "newName", name)
	auditDetail(r, "newProject", project)
	if name == "" {
		name = st.Name
	}
	if project == "" {
		project = st.Project
	}
	if !tokens.IsName(name) {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid stack name %q", name))
		return
	}
	// Ciphertext is bound to the stack ID, not its name, so secrets survive the rename.
	// The state records the stack's identity for the "service" secrets provider, and the CLI uses it
	// to call /encrypt and /decrypt, so point it at the new name (Pulumi Cloud does the same).
	rewrite := func(b []byte) ([]byte, error) { return rewriteSecretsProvider(b, st.Org, project, name) }
	if err := s.store.RenameStack(r.Context(), st.ID, project, name, rewrite); err != nil {
		if errors.Is(err, store.ErrConflict) {
			writeError(w, http.StatusConflict, "Conflict: a stack with that name already exists")
			return
		}
		s.internalError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) updateTags(w http.ResponseWriter, r *http.Request) {
	var tags map[string]string
	if err := readJSON(r, &tags); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	auditDetail(r, "tags", tags)
	if err := s.store.SetTags(r.Context(), stackFrom(r).ID, tags); err != nil {
		s.internalError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// emptyDeployment is what a stack that has never been updated exports.
var emptyDeployment = []byte(`{"version":3,"deployment":{}}`)

func (s *Server) exportStack(w http.ResponseWriter, r *http.Request) {
	st := stackFrom(r)
	maxVersion := -1
	if v := r.PathValue("version"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > st.Version {
			writeError(w, http.StatusNotFound, "Not Found: no such stack version")
			return
		}
		maxVersion = n
	}
	b, _, err := s.store.LatestCheckpoint(r.Context(), st.ID, maxVersion)
	if errors.Is(err, store.ErrNotFound) {
		if maxVersion > 0 {
			writeError(w, http.StatusNotFound, "Not Found: this version's checkpoint is no longer kept")
			return
		}
		b = emptyDeployment
	} else if err != nil {
		s.internalError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(b)
}

func (s *Server) importStack(w http.ResponseWriter, r *http.Request) {
	st := stackFrom(r)
	var dep apitype.UntypedDeployment
	if err := readJSON(r, &dep); err != nil {
		writeError(w, http.StatusBadRequest, "invalid deployment: "+err.Error())
		return
	}
	if dep.Version == 0 || len(dep.Deployment) == 0 {
		writeError(w, http.StatusBadRequest, "invalid deployment: missing version or deployment")
		return
	}
	b, err := json.Marshal(dep)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	id, err := s.store.ImportDeployment(r.Context(), st.ID, b, countResources(dep.Deployment))
	if err != nil {
		s.notFoundOr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, apitype.ImportStackResponse{UpdateID: id})
}

func (s *Server) stackOutputs(w http.ResponseWriter, r *http.Request) {
	st := stackFrom(r)
	resp := apitype.StackOutputsResponse{State: apitype.StackOutputsCompleted}
	b, _, err := s.store.LatestCheckpoint(r.Context(), st.ID, st.Version)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.internalError(w, r, err)
		return
	}
	if err == nil {
		var ud apitype.UntypedDeployment
		var dep apitype.DeploymentV3
		if json.Unmarshal(b, &ud) == nil && json.Unmarshal(ud.Deployment, &dep) == nil {
			resp.SecretsProviders = dep.SecretsProviders
			for _, res := range dep.Resources {
				if string(res.Type) == "pulumi:pulumi:Stack" && res.Parent == "" {
					resp.Outputs = res.Outputs
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// ---- history ----

func (s *Server) updateInfo(u *store.Update) apitype.UpdateInfo {
	var prog apitype.UpdateProgramRequest
	_ = json.Unmarshal(u.Program, &prog)
	info := apitype.UpdateInfo{
		Kind: apitype.UpdateKind(u.Kind), StartTime: u.StartTime, EndTime: u.EndTime,
		Message: prog.Metadata.Message, Environment: prog.Metadata.Environment, Config: prog.Config,
		Version: u.Version, ResourceCount: u.ResourceCount,
	}
	if info.Environment == nil {
		info.Environment = map[string]string{}
	}
	if info.Config == nil {
		info.Config = map[string]apitype.ConfigValue{}
	}
	switch u.Status {
	case "succeeded":
		info.Result = apitype.SucceededResult
	case "running":
		info.Result = apitype.InProgressResult
	case "not started":
		info.Result = apitype.NotStartedResult
	default:
		info.Result = apitype.FailedResult
	}
	if len(u.ResourceChanges) > 0 {
		_ = json.Unmarshal(u.ResourceChanges, &info.ResourceChanges)
	}
	return info
}

func (s *Server) history(w http.ResponseWriter, r *http.Request) {
	st := stackFrom(r)
	pageSize, _ := strconv.Atoi(r.URL.Query().Get("pageSize"))
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	offset := 0
	if pageSize > 0 {
		offset = (page - 1) * pageSize
	}
	ups, err := s.store.History(r.Context(), st.ID, pageSize, offset)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	resp := apitype.GetHistoryResponse{Updates: []apitype.UpdateInfo{}}
	for _, u := range ups {
		resp.Updates = append(resp.Updates, s.updateInfo(u))
	}
	writeJSON(w, http.StatusOK, resp)
}

type updateInfoResponse struct {
	Info apitype.UpdateInfo `json:"info"`
}

func (s *Server) latestUpdate(w http.ResponseWriter, r *http.Request) {
	ups, err := s.store.History(r.Context(), stackFrom(r).ID, 1, 0)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	if len(ups) == 0 {
		writeError(w, http.StatusNotFound, "Not Found: no updates")
		return
	}
	writeJSON(w, http.StatusOK, updateInfoResponse{Info: s.updateInfo(ups[0])})
}

func (s *Server) updateByVersion(w http.ResponseWriter, r *http.Request) {
	v, err := strconv.Atoi(r.PathValue("version"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid version")
		return
	}
	u, err := s.store.UpdateByVersion(r.Context(), stackFrom(r).ID, v)
	if err != nil {
		s.notFoundOr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, updateInfoResponse{Info: s.updateInfo(u)})
}

// ---- secrets ----

// cipherFor returns a cipher for the stack's data key (every version), cached per server.
// Entries are fresh for KeyCacheTTL; after that the keys are unwrapped again, but if the key
// provider is unreachable the stale entry is still used for up to KeyCacheMaxStale (and a
// warning logged), so a short outage of e.g. Cloud KMS doesn't break stacks that were in use. The cache key covers the
// current wrapped key and version, so after a rewrap or rotation (by any server) the old entry is
// never used again.
func (s *Server) cipherFor(ctx context.Context, st *store.Stack) (*keys.StackCipher, error) {
	sum := sha256.Sum256(st.DEK)
	key := fmt.Sprintf("%s:%s:%d:%s", st.ID, st.DEKProvider, st.DEKVersion, hex.EncodeToString(sum[:8]))
	s.dekMu.Lock()
	cached, ok := s.dekCache[key]
	s.dekMu.Unlock()
	if ok && time.Since(cached.at) < s.cfg.KeyCacheTTL {
		return cached.c, nil
	}
	c, err := s.unwrapStackKeys(ctx, st)
	if err != nil {
		if ok && time.Since(cached.at) < s.cfg.KeyCacheTTL+s.cfg.KeyCacheMaxStale {
			s.log.WarnContext(ctx, "key provider unavailable; using cached data key", "stack", st.ID, "err", err)
			return cached.c, nil
		}
		return nil, err
	}
	s.dekMu.Lock()
	if len(s.dekCache) >= maxCachedKeys {
		clear(s.dekCache) // crude but bounded; unwrapping again is cheap enough
	}
	s.dekCache[key] = cachedCipher{c: c, at: time.Now()}
	s.dekMu.Unlock()
	return c, nil
}

func (s *Server) unwrapStackKeys(ctx context.Context, st *store.Stack) (*keys.StackCipher, error) {
	wrapped, err := s.store.StackKeys(ctx, st)
	if err != nil {
		return nil, err
	}
	versions := make([]keys.StackKey, len(wrapped))
	for i, w := range wrapped {
		versions[i] = keys.StackKey{Version: w.Version, Provider: w.Provider, Wrapped: w.Wrapped}
	}
	return s.keys.Cipher(ctx, st.ID, versions)
}

type cachedCipher struct {
	c  *keys.StackCipher
	at time.Time
}

const maxCachedKeys = 10000

// keyServiceError reports a failure to reach the key provider as 503, so the CLI's retries kick
// in and operators see an availability problem rather than a bug.
func (s *Server) keyServiceError(w http.ResponseWriter, r *http.Request, err error) {
	s.log.ErrorContext(r.Context(), "key provider error", "err", err)
	writeError(w, http.StatusServiceUnavailable, "Service Unavailable: the key provider is unreachable")
}

func (s *Server) encrypt(w http.ResponseWriter, r *http.Request) {
	var req apitype.EncryptValueRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	c, err := s.cipherFor(r.Context(), stackFrom(r))
	if err != nil {
		s.keyServiceError(w, r, err)
		return
	}
	ct, err := c.Encrypt(req.Plaintext)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, apitype.EncryptValueResponse{Ciphertext: ct})
}

func (s *Server) decrypt(w http.ResponseWriter, r *http.Request) {
	var req apitype.DecryptValueRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	auditDetail(r, "values", 1)
	c, err := s.cipherFor(r.Context(), stackFrom(r))
	if err != nil {
		s.keyServiceError(w, r, err)
		return
	}
	pt, err := c.Decrypt(req.Ciphertext)
	if err != nil {
		writeError(w, http.StatusBadRequest, "Bad Request: unable to decrypt value for this stack")
		return
	}
	writeJSON(w, http.StatusOK, apitype.DecryptValueResponse{Plaintext: pt})
}

func (s *Server) batchEncrypt(w http.ResponseWriter, r *http.Request) {
	var req apitype.BatchEncryptRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	c, err := s.cipherFor(r.Context(), stackFrom(r))
	if err != nil {
		s.keyServiceError(w, r, err)
		return
	}
	resp := apitype.BatchEncryptResponse{Ciphertexts: make([][]byte, 0, len(req.Plaintexts))}
	for _, pt := range req.Plaintexts {
		ct, err := c.Encrypt(pt)
		if err != nil {
			s.internalError(w, r, err)
			return
		}
		resp.Ciphertexts = append(resp.Ciphertexts, ct)
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) batchDecrypt(w http.ResponseWriter, r *http.Request) {
	var req apitype.BatchDecryptRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	auditDetail(r, "values", len(req.Ciphertexts))
	c, err := s.cipherFor(r.Context(), stackFrom(r))
	if err != nil {
		s.keyServiceError(w, r, err)
		return
	}
	// The CLI looks results up by the base64 encoding of each ciphertext.
	resp := apitype.BatchDecryptResponse{Plaintexts: make(map[string][]byte, len(req.Ciphertexts))}
	for _, ct := range req.Ciphertexts {
		pt, err := c.Decrypt(ct)
		if err != nil {
			writeError(w, http.StatusBadRequest, "Bad Request: unable to decrypt value for this stack")
			return
		}
		resp.Plaintexts[base64.StdEncoding.EncodeToString(ct)] = pt
	}
	writeJSON(w, http.StatusOK, resp)
}

// ---- update lifecycle ----

func validKind(k string) bool {
	switch k {
	case "update", "preview", "refresh", "destroy", "import":
		return true
	}
	return false
}

func (s *Server) createUpdate(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req apitype.UpdateProgramRequest
		if err := readJSON(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
			return
		}
		// The preview phase of `pulumi up/refresh/destroy` is posted to the same endpoint with
		// dryRun set. Record it as a preview so it takes no stack version and stays out of history.
		kind := kind
		if req.Options.DryRun {
			kind = "preview"
		}
		prog, _ := json.Marshal(req)
		u := &store.Update{ID: store.NewID(), StackID: stackFrom(r).ID, Kind: kind, Status: "not started",
			Program: prog}
		if err := s.store.CreateUpdate(r.Context(), u); err != nil {
			s.internalError(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, apitype.UpdateProgramResponse{UpdateID: u.ID})
	}
}

// loadUpdate fetches the update named in the path. The CLI uses "update" as the path kind for
// every operation (refresh, preview and import included), so the kind segment is not matched
// against the stored kind.
func (s *Server) loadUpdate(w http.ResponseWriter, r *http.Request) (*store.Update, bool) {
	if !validKind(r.PathValue("kind")) {
		s.unknown(w, r)
		return nil, false
	}
	u, err := s.store.GetUpdate(r.Context(), stackFrom(r).ID, r.PathValue("updateID"))
	if err != nil {
		s.notFoundOr(w, r, err)
		return nil, false
	}
	return u, true
}

func (s *Server) startUpdate(w http.ResponseWriter, r *http.Request) {
	u, ok := s.loadUpdate(w, r)
	if !ok {
		return
	}
	auditDetail(r, "operation", u.ID)
	auditDetail(r, "kind", u.Kind)
	// The route only checked for preview access; operations that change the stack need more.
	if u.Kind != "preview" && !access.Allows(levelFrom(r), access.ChangeStack) {
		forbidden(w, access.ChangeStack)
		return
	}
	var req apitype.StartUpdateRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	version, tok, exp, err := s.store.StartUpdate(r.Context(), u.StackID, u.ID, req.Tags, s.cfg.LeaseDuration)
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			// The CLI shows this message, so keep it in Pulumi Cloud's wording.
			writeError(w, http.StatusConflict, "Conflict: Another update is currently in progress.")
			return
		}
		s.internalError(w, r, err)
		return
	}
	if rec := auditFrom(r.Context()); rec != nil {
		if err := s.store.SetOperationStarter(r.Context(), u.ID, rec.entry.ActorKind, rec.entry.Actor); err != nil {
			s.log.Warn("could not record who started an operation", "err", err)
		}
	}
	auditDetail(r, "version", version)
	// JournalVersion is left at 0: we don't support journaling, so the CLI sends full checkpoints.
	writeJSON(w, http.StatusOK, apitype.StartUpdateResponse{Version: version, Token: tok, TokenExpiration: exp})
}

func (s *Server) getUpdateStatus(w http.ResponseWriter, r *http.Request) {
	u, ok := s.loadUpdate(w, r)
	if !ok {
		return
	}
	status := apitype.UpdateStatus(u.Status)
	if u.Status == "cancelled" {
		status = apitype.StatusFailed
	}
	writeJSON(w, http.StatusOK, apitype.UpdateResults{Status: status, Events: []apitype.UpdateEvent{}})
}

func (s *Server) cancelUpdate(w http.ResponseWriter, r *http.Request) {
	u, ok := s.loadUpdate(w, r)
	if !ok {
		return
	}
	auditDetail(r, "operation", u.ID)
	auditDetail(r, "kind", u.Kind)
	if u.Status != "running" && u.Status != "not started" {
		writeError(w, http.StatusConflict, fmt.Sprintf("Conflict: update is already %s", u.Status))
		return
	}
	if err := s.store.CancelUpdate(r.Context(), u); err != nil {
		s.internalError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) patchCheckpoint(w http.ResponseWriter, r *http.Request) {
	u := updateFrom(r)
	var req apitype.PatchUpdateCheckpointRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid checkpoint: "+err.Error())
		return
	}
	if u.Kind == "preview" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if req.IsInvalid {
		s.log.Warn("CLI reported an invalid checkpoint; storing it anyway", "update", u.ID)
	}
	b, err := json.Marshal(apitype.UntypedDeployment{Version: req.Version, Features: req.Features,
		Deployment: req.Deployment})
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	obs.CheckpointBytes.WithLabelValues("full").Observe(float64(len(b)))
	if err := s.store.SaveCheckpoint(r.Context(), u, b); err != nil {
		s.internalError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) postEvent(w http.ResponseWriter, r *http.Request) {
	var ev json.RawMessage
	if err := readJSON(r, &ev); err != nil {
		writeError(w, http.StatusBadRequest, "invalid event")
		return
	}
	s.saveEvents(w, r, []json.RawMessage{ev})
}

func (s *Server) postEventBatch(w http.ResponseWriter, r *http.Request) {
	var batch struct {
		Events []json.RawMessage `json:"events"`
	}
	if err := readJSON(r, &batch); err != nil {
		writeError(w, http.StatusBadRequest, "invalid event batch")
		return
	}
	s.saveEvents(w, r, batch.Events)
}

// saveEvents stores engine events and records the summary's resource changes for history.
func (s *Server) saveEvents(w http.ResponseWriter, r *http.Request, events []json.RawMessage) {
	u := updateFrom(r)
	seqs := make([]int, len(events))
	for i, e := range events {
		var head struct {
			Sequence     int `json:"sequence"`
			SummaryEvent *struct {
				ResourceChanges json.RawMessage `json:"resourceChanges"`
			} `json:"summaryEvent"`
		}
		_ = json.Unmarshal(e, &head)
		seqs[i] = head.Sequence
		if head.SummaryEvent != nil && len(head.SummaryEvent.ResourceChanges) > 0 {
			if err := s.store.SetResourceChanges(r.Context(), u.ID, head.SummaryEvent.ResourceChanges); err != nil {
				s.internalError(w, r, err)
				return
			}
		}
	}
	if err := s.store.SaveEvents(r.Context(), u.ID, events, seqs); err != nil {
		s.internalError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) renewLease(w http.ResponseWriter, r *http.Request) {
	u := updateFrom(r)
	var req apitype.RenewUpdateLeaseRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	d := time.Duration(req.Duration) * time.Second
	if d <= 0 || d > time.Hour {
		d = s.cfg.LeaseDuration
	}
	exp, err := s.store.RenewLease(r.Context(), u.ID, d)
	if err != nil {
		s.notFoundOr(w, r, err)
		return
	}
	_, tok, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	writeJSON(w, http.StatusOK, apitype.RenewUpdateLeaseResponse{Token: tok, TokenExpiration: exp})
}

func (s *Server) completeUpdate(w http.ResponseWriter, r *http.Request) {
	u := updateFrom(r)
	var req apitype.CompleteUpdateRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	status := string(req.Status)
	auditDetail(r, "status", status)
	switch status {
	case "succeeded", "failed", "cancelled":
	default:
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid completion status %q", status))
		return
	}
	count := 0
	if u.Kind != "preview" {
		n, err := s.resourceCount(r, stackFrom(r), u.Version)
		if err != nil {
			s.internalError(w, r, err)
			return
		}
		count = n
	}
	if err := s.store.CompleteUpdate(r.Context(), u, status, count); err != nil {
		s.internalError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---- state helpers ----

func (s *Server) resourceCount(r *http.Request, st *store.Stack, maxVersion int) (int, error) {
	b, _, err := s.store.LatestCheckpoint(r.Context(), st.ID, maxVersion)
	if errors.Is(err, store.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var ud apitype.UntypedDeployment
	if err := json.Unmarshal(b, &ud); err != nil {
		return 0, err
	}
	return countResources(ud.Deployment), nil
}

func countResources(deployment json.RawMessage) int {
	var d struct {
		Resources []json.RawMessage `json:"resources"`
	}
	_ = json.Unmarshal(deployment, &d)
	return len(d.Resources)
}

// rewriteSecretsProvider updates owner/project/stack in a checkpoint's "service" secrets provider
// state. Checkpoints with any other provider are returned unchanged.
func rewriteSecretsProvider(checkpoint []byte, owner, project, stack string) ([]byte, error) {
	var ud apitype.UntypedDeployment
	if err := json.Unmarshal(checkpoint, &ud); err != nil {
		return nil, err
	}
	var dep map[string]json.RawMessage
	if err := json.Unmarshal(ud.Deployment, &dep); err != nil || dep["secrets_providers"] == nil {
		return checkpoint, nil
	}
	var sp struct {
		Type  string         `json:"type"`
		State map[string]any `json:"state"`
	}
	if err := json.Unmarshal(dep["secrets_providers"], &sp); err != nil || sp.Type != "service" || sp.State == nil {
		return checkpoint, nil
	}
	sp.State["owner"], sp.State["project"], sp.State["stack"] = owner, project, stack
	spb, err := json.Marshal(sp)
	if err != nil {
		return nil, err
	}
	dep["secrets_providers"] = spb
	if ud.Deployment, err = json.Marshal(dep); err != nil {
		return nil, err
	}
	return json.Marshal(ud)
}
