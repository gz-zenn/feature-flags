package flags

import (
	"context"
	"sync/atomic"
	"time"
)

// Store is a thread-safe in-memory flag store. Reads are lock-free
// (atomic.Value swap of an immutable map), so IsEnabledFor is safe to
// call on every request. A background sync loop (polling, streaming,
// pub/sub) feeds ReplaceConfigs.
type Store struct {
	configs atomic.Value // holds map[string]FlagConfig
}

// NewStore returns a Store with no flags loaded.
func NewStore() *Store {
	s := &Store{}
	s.configs.Store(map[string]FlagConfig{})
	return s
}

// IsEnabledFor evaluates the flag for the given context. Unknown flags
// default closed (false).
func (s *Store) IsEnabledFor(key string, ctx EvalContext) bool {
	m := s.configs.Load().(map[string]FlagConfig)
	fc, ok := m[key]
	if !ok {
		return false
	}
	return fc.Evaluate(ctx)
}

// ReplaceConfigs atomically swaps in a brand-new config map, so readers
// never see a half-updated state.
func (s *Store) ReplaceConfigs(newConfigs map[string]FlagConfig) {
	s.configs.Store(newConfigs)
}

// StartPolling runs fetch on the given interval in the background and
// swaps results into the store. Errors are swallowed so a bad fetch
// never clears the last known good state.
func (s *Store) StartPolling(ctx context.Context, fetch func() (map[string]FlagConfig, error), interval time.Duration) {
	ticker := time.NewTicker(interval)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if m, err := fetch(); err == nil {
					s.ReplaceConfigs(m)
				}
			}
		}
	}()
}
