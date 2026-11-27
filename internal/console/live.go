package console

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"stewrd/internal/obs"
	"strconv"
	"time"

	"github.com/pulumi/pulumi/sdk/v3/go/common/apitype"

	"stewrd/internal/store"
)

// Live updates use server-sent events. The stream replays an update's engine events (or resumes
// after Last-Event-ID), then polls for new ones until the update reaches a terminal state.
//
//	event: step    a resource's progress changed (stepUpdate)
//	event: line    a timeline line (logLine)
//	event: status  {"status": "...", "now": <server unix secs>}
//	event: done    the update finished; the client reloads for the final page

const liveHeartbeat = 15 * time.Second

func (c *Console) liveByVersion(w http.ResponseWriter, r *http.Request, v viewer, st stackCtx) {
	version, err := strconv.Atoi(r.PathValue("version"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	u, err := c.store.UpdateByVersion(r.Context(), st.ID, version)
	c.liveStream(w, r, u, err)
}

func (c *Console) liveByID(w http.ResponseWriter, r *http.Request, v viewer, st stackCtx) {
	u, err := c.store.GetUpdate(r.Context(), st.ID, r.PathValue("updateID"))
	c.liveStream(w, r, u, err)
}

func terminal(status string) bool {
	return status == "succeeded" || status == "failed" || status == "cancelled"
}

// liveStatus is the status shown to viewers. A running update whose lease has expired (the CLI
// died without completing it) is reported as "stalled".
func liveStatus(u *store.Update) string {
	if u.Status == "running" && u.LeaseExpires > 0 && u.LeaseExpires < time.Now().Unix() {
		return "stalled"
	}
	return u.Status
}

func (c *Console) liveStream(w http.ResponseWriter, r *http.Request, u *store.Update, err error) {
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		c.serverError(w, err)
		return
	}
	preview := u.Kind == "preview"
	rc := http.NewResponseController(w)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no") // don't let a reverse proxy buffer the stream
	w.WriteHeader(http.StatusOK)
	obs.LiveConnections.Inc()
	defer obs.LiveConnections.Dec()

	var pos int64
	if id, err := strconv.ParseInt(r.Header.Get("Last-Event-ID"), 10, 64); err == nil && id > 0 {
		pos = id // browser reconnect: resume where we left off
	}
	send := func(event string, id int64, v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		if id > 0 {
			if _, err := fmt.Fprintf(w, "id: %d\n", id); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b); err != nil {
			return err
		}
		return rc.Flush()
	}

	ctx := r.Context()
	// Woken by Postgres notifications for this operation (from any app server), with a slow
	// fallback poll for lease expiry and anything a dropped connection might have missed.
	changed, unsubscribe := c.store.Subscribe(u.ID)
	defer unsubscribe()
	ticker := time.NewTicker(c.opts.LiveFallbackPoll)
	defer ticker.Stop()
	lastBeat := time.Now()
	lastStatus := ""
	for {
		events, err := c.store.EventsSince(ctx, u.ID, pos)
		if err != nil {
			if ctx.Err() == nil {
				c.log.Error("live events", "err", err)
			}
			return
		}
		for _, se := range events {
			pos = se.Pos
			var e apitype.EngineEvent
			if json.Unmarshal(se.Body, &e) != nil {
				continue
			}
			if s, ok := eventStep(e, preview); ok {
				if send("step", pos, s) != nil {
					return
				}
			}
			if l, ok := eventLine(e, preview); ok {
				if send("line", pos, l) != nil {
					return
				}
			}
		}

		cur, err := c.store.GetUpdate(ctx, u.StackID, u.ID)
		if err != nil {
			return
		}
		status := liveStatus(cur)
		if status != lastStatus {
			lastStatus = status
			if send("status", 0, map[string]any{"status": status, "now": time.Now().Unix()}) != nil {
				return
			}
		}
		// Finished and fully drained: all events are posted before the CLI completes the update.
		if terminal(cur.Status) && len(events) == 0 {
			_ = send("done", 0, map[string]string{"status": cur.Status})
			return
		}
		if time.Since(lastBeat) > liveHeartbeat {
			if _, err := fmt.Fprint(w, ": keep-alive\n\n"); err != nil || rc.Flush() != nil {
				return
			}
			lastBeat = time.Now()
		}
		select {
		case <-ctx.Done():
			return
		case <-c.shutdown:
			return // the browser's EventSource reconnects, normally to another server
		case <-changed:
		case <-ticker.C:
		}
	}
}
