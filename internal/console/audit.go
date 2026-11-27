package console

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"stewrd/internal/store"
)

// Audit log (TH-477): console changes are recorded with via=console, and org admins can browse
// and export the log.

func remoteIP(r *http.Request) string {
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return h
	}
	return r.RemoteAddr
}

// audit records a successful console change made by v.
func (c *Console) audit(r *http.Request, v viewer, action, target string, details map[string]any) {
	c.record(r, &store.AuditEntry{ActorKind: "user", Actor: v.Login, Action: action, Target: target,
		Result: "ok", Details: details})
}

func (c *Console) record(r *http.Request, e *store.AuditEntry) {
	e.Via, e.IP = "console", remoteIP(r)
	c.opts.Audit(context.WithoutCancel(r.Context()), e)
}

type auditView struct {
	store.AuditEntry
	DetailsText string
}

func auditFilter(r *http.Request) store.AuditFilter {
	q := r.URL.Query()
	f := store.AuditFilter{Actor: strings.TrimSpace(q.Get("actor")), Action: strings.TrimSpace(q.Get("action")),
		Target: strings.TrimSpace(q.Get("target")), Result: q.Get("result")}
	if d, err := time.Parse("2006-01-02", q.Get("since")); err == nil {
		f.Since = d.Unix()
	}
	if d, err := time.Parse("2006-01-02", q.Get("until")); err == nil {
		f.Until = d.Add(24 * time.Hour).Unix()
	}
	f.BeforeID, _ = strconv.ParseInt(q.Get("before"), 10, 64)
	return f
}

func (c *Console) auditPage(w http.ResponseWriter, r *http.Request, v viewer) {
	f := auditFilter(r)
	f.Limit = 100
	entries, err := c.store.ListAudit(r.Context(), f)
	if err != nil {
		c.serverError(w, err)
		return
	}
	rows := make([]auditView, 0, len(entries))
	for _, e := range entries {
		var d string
		if len(e.Details) > 0 {
			b, _ := json.Marshal(e.Details)
			d = string(b)
		}
		rows = append(rows, auditView{AuditEntry: e, DetailsText: d})
	}
	q := r.URL.Query()
	q.Del("before")
	data := map[string]any{"Viewer": v, "Title": "Audit log", "Tab": "audit", "Entries": rows,
		"Filter": r.URL.Query(), "Query": q.Encode()}
	if len(entries) == f.Limit {
		data["Older"] = entries[len(entries)-1].ID
	}
	c.render(w, http.StatusOK, "audit", data)
}

// auditExport streams matching entries as JSON lines, newest first.
func (c *Console) auditExport(w http.ResponseWriter, r *http.Request, v viewer) {
	f := auditFilter(r)
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Content-Disposition", `attachment; filename="stewrd-audit.jsonl"`)
	enc := json.NewEncoder(w)
	for {
		f.Limit = 1000
		entries, err := c.store.ListAudit(r.Context(), f)
		if err != nil {
			c.log.Error("audit export", "err", err)
			return
		}
		for i := range entries {
			if err := enc.Encode(entries[i]); err != nil {
				return
			}
		}
		if len(entries) < f.Limit {
			return
		}
		f.BeforeID = entries[len(entries)-1].ID
	}
}
