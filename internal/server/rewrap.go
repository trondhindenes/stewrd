package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"stewrd/internal/access"
	"stewrd/internal/keys"
	"stewrd/internal/store"
)

// RewrapOptions controls RewrapDataKeys.
type RewrapOptions struct {
	// All re-wraps every data key version, not only those wrapped by a provider other than the
	// active one (e.g. after rotating the master key inside a key service). An interrupted run
	// resumes where it stopped.
	All bool
}

// RewrapDataKeys re-wraps stacks' data keys (every version) with the keyring's active provider,
// e.g. to move an installation from a local master key file to Cloud KMS. The data keys
// themselves don't change, so stored secrets stay valid. It's safe to run while servers are
// serving traffic, and to re-run after an interruption. It returns how many keys it moved.
func RewrapDataKeys(ctx context.Context, st *store.Store, kr *keys.Keyring, log *slog.Logger,
	opts ...RewrapOptions,
) (int, error) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	var o RewrapOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	q := store.KeyQuery{NotProvider: kr.Active().ID()}
	if o.All {
		cutoff, err := st.RewrapCutoff(ctx)
		if err != nil {
			return 0, err
		}
		if cutoff == 0 {
			cutoff = time.Now().UnixMicro()
			if err := st.SetRewrapCutoff(ctx, cutoff); err != nil {
				return 0, err
			}
		} else {
			log.Info("resuming an interrupted rewrap of every key")
		}
		q.WrappedBefore = cutoff
	}
	todo, err := st.WrappedKeys(ctx, q)
	if err != nil {
		return 0, err
	}
	moved := 0
	for _, k := range todo {
		w, provider, changed, err := kr.RewrapAlways(ctx, k.StackID, k.Provider, k.Wrapped)
		if err != nil {
			return moved, err
		}
		if !changed {
			continue
		}
		ok, err := st.ReplaceWrappedKey(ctx, k, provider, w)
		if err != nil {
			return moved, err
		}
		if ok {
			moved++
			log.Info("rewrapped data key", "stack", k.StackID, "version", k.Version, "from", k.Provider, "to", provider)
		}
	}
	if o.All {
		if err := st.SetRewrapCutoff(ctx, 0); err != nil {
			return moved, err
		}
	}
	return moved, nil
}

// ---- API ----

// KeyStatus reports which key providers wrap how many data key versions. Once a provider wraps
// none, it can be removed from STEWRD_PREVIOUS_KEY_PROVIDERS (keep a backup of a local key file).
type KeyStatus struct {
	Active    string         `json:"active"`
	Providers map[string]int `json:"providers"`
}

type RewrapRequest struct {
	All bool `json:"all,omitempty"`
}

type RewrapResponse struct {
	Moved int `json:"moved"`
}

type RotateKeyResponse struct {
	Version uint32 `json:"version"`
}

func (s *Server) keyRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/orgs/{org}/keys", s.user(s.orgAdmin(s.keyStatus)))
	mux.HandleFunc("POST /api/orgs/{org}/keys/rewrap", s.audited("keys.rewrap", s.user(s.orgAdmin(s.rewrap))))
	mux.HandleFunc("POST "+stackPath+"/keys/rotate",
		s.audited("keys.rotate-stack", s.stack(access.RotateKey, s.rotateStackKey)))
}

func (s *Server) keyStatus(w http.ResponseWriter, r *http.Request) {
	counts, err := s.store.KeyProviderCounts(r.Context())
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	if _, ok := counts[s.keys.Active().ID()]; !ok {
		counts[s.keys.Active().ID()] = 0
	}
	writeJSON(w, http.StatusOK, KeyStatus{Active: s.keys.Active().ID(), Providers: counts})
}

func (s *Server) rewrap(w http.ResponseWriter, r *http.Request) {
	var req RewrapRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	auditDetail(r, "all", req.All)
	auditTarget(r, s.keys.Active().ID())
	moved, err := RewrapDataKeys(r.Context(), s.store, s.keys, s.log, RewrapOptions{All: req.All})
	auditDetail(r, "moved", moved)
	if err != nil {
		s.keyServiceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, RewrapResponse{Moved: moved})
}

// rotateStackKey gives the stack a new data key version. Existing secrets stay readable with the
// old version; new ones use the new version. See the README on re-encrypting old secrets.
func (s *Server) rotateStackKey(w http.ResponseWriter, r *http.Request) {
	st := stackFrom(r)
	wrapped, provider, err := s.keys.NewWrappedDEK(r.Context(), st.ID)
	if err != nil {
		s.keyServiceError(w, r, err)
		return
	}
	v, err := s.store.RotateStackKey(r.Context(), st.ID, st.DEKVersion, wrapped, provider)
	if errors.Is(err, store.ErrConflict) {
		writeError(w, http.StatusConflict, "Conflict: the stack's key changed meanwhile; try again")
		return
	}
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	auditDetail(r, "version", v)
	writeJSON(w, http.StatusOK, RotateKeyResponse{Version: v})
}
