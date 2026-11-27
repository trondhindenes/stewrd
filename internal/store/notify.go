package store

import (
	"context"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// Operation change notifications: whenever an operation's events or status change, the writing
// transaction sends pg_notify(opsChannel, <operation ID>). Postgres delivers it on commit to every
// app server, so a live view on one server learns about writes made through another.
const opsChannel = "stewrd_ops"

const notifySQL = `SELECT pg_notify('` + opsChannel + `', $1)`

type hub struct {
	mu      sync.Mutex
	subs    map[string]map[chan struct{}]struct{}
	started bool
	stop    context.CancelFunc
}

// Subscribe returns a channel that receives a value (coalesced) whenever operation id changes,
// and whenever the notification connection is re-established (changes may have been missed).
// Call cancel when done.
func (s *Store) Subscribe(id string) (changed <-chan struct{}, cancel func()) {
	h := &s.hub
	ch := make(chan struct{}, 1)
	h.mu.Lock()
	if h.subs == nil {
		h.subs = map[string]map[chan struct{}]struct{}{}
	}
	if h.subs[id] == nil {
		h.subs[id] = map[chan struct{}]struct{}{}
	}
	h.subs[id][ch] = struct{}{}
	if !h.started {
		h.started = true
		ctx, stop := context.WithCancel(context.Background())
		h.stop = stop
		go s.listen(ctx)
	}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		delete(h.subs[id], ch)
		if len(h.subs[id]) == 0 {
			delete(h.subs, id)
		}
		h.mu.Unlock()
	}
}

func (h *hub) wake(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs[id] {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (h *hub) wakeAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, set := range h.subs {
		for ch := range set {
			select {
			case ch <- struct{}{}:
			default:
			}
		}
	}
}

// listen holds a dedicated connection that LISTENs for operation changes, reconnecting with
// backoff if it drops.
func (s *Store) listen(ctx context.Context) {
	backoff := 500 * time.Millisecond
	for ctx.Err() == nil {
		err := s.listenOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		s.log.Warn("operation notifications interrupted; reconnecting", "err", err, "in", backoff)
		s.hub.wakeAll() // subscribers re-check, in case they missed something
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

func (s *Store) listenOnce(ctx context.Context) error {
	conn, err := pgx.Connect(ctx, s.dsn)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(ctx, "LISTEN "+opsChannel); err != nil {
		return err
	}
	s.hub.wakeAll()
	for {
		n, err := conn.WaitForNotification(ctx)
		if err != nil {
			return err
		}
		s.hub.wake(n.Payload)
	}
}
