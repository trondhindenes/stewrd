package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/hexops/gotextdiff"
	"github.com/pulumi/pulumi/sdk/v3/go/common/apitype"

	"stewrd/internal/obs"
	"stewrd/internal/store"
)

// Delta checkpoints (TH-482). When the CLI sees the delta-checkpoint-uploads capability it saves
// the full checkpoint text verbatim when it has no base (or the state is small), and otherwise
// sends only edits against the previous text, plus the SHA-256 of the result. If a delta is
// rejected, the CLI falls back to a verbatim save with the same sequence number.

func (s *Server) capabilityList() []apitype.APICapabilityConfig {
	if s.cfg.DisableCapabilities {
		return []apitype.APICapabilityConfig{}
	}
	cutoff, _ := json.Marshal(apitype.DeltaCheckpointUploadsConfigV2{CheckpointCutoffSizeBytes: s.cfg.DeltaCutoffBytes})
	return []apitype.APICapabilityConfig{
		{Capability: apitype.DeltaCheckpointUploadsV2, Version: 2, Configuration: cutoff},
		{Capability: apitype.BatchEncrypt},
	}
}

func (s *Server) patchCheckpointVerbatim(w http.ResponseWriter, r *http.Request) {
	u := updateFrom(r)
	var req apitype.PatchUpdateVerbatimCheckpointRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid checkpoint: "+err.Error())
		return
	}
	if u.Kind == "preview" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var probe apitype.UntypedDeployment
	if err := json.Unmarshal(req.UntypedDeployment, &probe); err != nil || probe.Version == 0 {
		writeError(w, http.StatusBadRequest, "invalid checkpoint: not an untyped deployment")
		return
	}
	obs.CheckpointBytes.WithLabelValues("verbatim").Observe(float64(len(req.UntypedDeployment)))
	if err := s.store.SaveCheckpointVerbatim(r.Context(), u, req.UntypedDeployment, req.SequenceNumber); err != nil {
		s.internalError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) patchCheckpointDelta(w http.ResponseWriter, r *http.Request) {
	u := updateFrom(r)
	var req apitype.PatchUpdateCheckpointDeltaRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid checkpoint delta: "+err.Error())
		return
	}
	if u.Kind == "preview" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	obs.CheckpointBytes.WithLabelValues("delta").Observe(float64(len(req.DeploymentDelta)))
	var edits []gotextdiff.TextEdit
	if err := json.Unmarshal(req.DeploymentDelta, &edits); err != nil {
		writeError(w, http.StatusBadRequest, "invalid checkpoint delta: "+err.Error())
		return
	}
	err := s.store.ApplyCheckpointDelta(r.Context(), u, req.SequenceNumber, req.CheckpointHash,
		func(base []byte) (next []byte, err error) {
			defer func() {
				// Edits with offsets outside the base text make gotextdiff panic.
				if p := recover(); p != nil {
					err = fmt.Errorf("delta doesn't fit the saved checkpoint: %v", p)
				}
			}()
			return []byte(gotextdiff.ApplyEdits(string(base), edits)), nil
		})
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusConflict, "Conflict: no checkpoint to apply the delta to; send a full checkpoint")
	case errors.Is(err, store.ErrHashMismatch), errors.Is(err, store.ErrConflict):
		writeError(w, http.StatusConflict, "Conflict: delta doesn't match the saved checkpoint; send a full checkpoint")
	default:
		s.log.Warn("rejected checkpoint delta", "update", u.ID, "err", err)
		writeError(w, http.StatusBadRequest, "Bad Request: "+err.Error())
	}
}
