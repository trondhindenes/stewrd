package server

import (
	"context"
	"log/slog"

	"stewrd/internal/keys"
	"stewrd/internal/store"
)

// RewrapDataKeys re-wraps every stack's data key that isn't wrapped by the keyring's active
// provider, e.g. to move an installation from a local master key file to Cloud KMS. The data keys
// themselves don't change, so stored secrets stay valid. It's safe to run while servers are
// serving traffic, and to re-run after an interruption. It returns how many keys it moved.
func RewrapDataKeys(ctx context.Context, st *store.Store, kr *keys.Keyring, log *slog.Logger) (int, error) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	todo, err := st.WrappedKeys(ctx, kr.Active().ID())
	if err != nil {
		return 0, err
	}
	moved := 0
	for _, k := range todo {
		w, provider, changed, err := kr.Rewrap(ctx, k.StackID, k.Provider, k.Wrapped)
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
			log.Info("rewrapped data key", "stack", k.StackID, "from", k.Provider, "to", provider)
		}
	}
	return moved, nil
}
