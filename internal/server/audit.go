package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync"

	"stewrd/internal/store"
	"stewrd/internal/tokens"
)

// The audit log (TH-477). Audited routes are wrapped with audited(action, h): the wrapper puts a
// record in the request context, authentication fills in the actor, stack loading the target,
// and the handler any details; after the response the record is stored with its outcome. Write
// operations and every decryption are audited; reads and per-step checkpoints aren't.

type auditRecord struct {
	entry  store.AuditEntry
	denied bool // set when access checks refused the request (even if reported as 404)
}

type auditKey struct{}

func auditFrom(ctx context.Context) *auditRecord {
	rec, _ := ctx.Value(auditKey{}).(*auditRecord)
	return rec
}

// auditDetail adds a detail to the request's audit record, if it has one.
func auditDetail(r *http.Request, key string, value any) {
	if rec := auditFrom(r.Context()); rec != nil {
		if rec.entry.Details == nil {
			rec.entry.Details = map[string]any{}
		}
		rec.entry.Details[key] = value
	}
}

func auditActor(r *http.Request, p principal) {
	rec := auditFrom(r.Context())
	if rec == nil {
		return
	}
	rec.entry.TokenID = p.token.ID
	switch p.token.Kind {
	case tokens.Personal:
		rec.entry.ActorKind, rec.entry.Actor = "user", p.user.Login
	case tokens.Team:
		rec.entry.ActorKind, rec.entry.Actor = "team", p.token.Owner
	case tokens.Org:
		rec.entry.ActorKind, rec.entry.Actor = "org", p.token.Owner
	}
}

func auditTarget(r *http.Request, target string) {
	if rec := auditFrom(r.Context()); rec != nil {
		rec.entry.Target = target
	}
}

func auditDenied(r *http.Request) {
	if rec := auditFrom(r.Context()); rec != nil {
		rec.denied = true
	}
}

// audited records action for every request to h.
func (s *Server) audited(action string, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rec := &auditRecord{entry: store.AuditEntry{
			Action: action, Via: "api", IP: clientIP(r), ActorKind: "anonymous",
		}}
		if org, proj, stack := r.PathValue("org"), r.PathValue("project"), r.PathValue("stack"); stack != "" {
			rec.entry.Target = org + "/" + proj + "/" + stack
		} else if proj != "" {
			rec.entry.Target = org + "/" + proj
		}
		sw := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		h(sw, r.WithContext(context.WithValue(r.Context(), auditKey{}, rec)))

		switch {
		case rec.denied || sw.status == http.StatusUnauthorized || sw.status == http.StatusForbidden:
			rec.entry.Result = "denied"
		case sw.status >= 400:
			rec.entry.Result = "failed"
		default:
			rec.entry.Result = "ok"
		}
		s.writeAudit(context.WithoutCancel(r.Context()), &rec.entry)
	}
}

// writeAudit stores an entry and copies it to the audit stream. A failure is logged loudly but
// doesn't fail the (already completed) request.
func (s *Server) writeAudit(ctx context.Context, e *store.AuditEntry) {
	if err := s.store.AppendAudit(ctx, e); err != nil {
		s.log.Error("AUDIT: could not record entry", "err", err, "action", e.Action, "actor", e.Actor,
			"target", e.Target)
	}
	s.audit.write(e)
}

// auditStream writes entries as JSON lines (e.g. to stdout, for a log collector or SIEM).
type auditStream struct {
	mu sync.Mutex
	w  io.Writer
}

func (a *auditStream) write(e *store.AuditEntry) {
	if a == nil || a.w == nil {
		return
	}
	b, err := json.Marshal(e)
	if err != nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	_, _ = a.w.Write(append(b, '\n'))
}

// WriteAudit records an entry made outside an API request (the console and command-line tools),
// with the same storage and streaming as API entries.
func (s *Server) WriteAudit(ctx context.Context, e *store.AuditEntry) { s.writeAudit(ctx, e) }
