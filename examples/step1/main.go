// Command step1 demonstrates the thread-safe in-memory boolean store
// from the article's Step 1, kept fresh by a polling goroutine.
//
// The store holds map[string]bool in an atomic.Value: IsEnabled is
// lock-free and safe on every request, while Replace swaps in a brand
// new map atomically so readers never see a half-updated state.
package main

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"
)

type Store struct {
	flags atomic.Value // holds map[string]bool
}

func NewStore() *Store {
	s := &Store{}
	s.flags.Store(map[string]bool{})
	return s
}

func (s *Store) IsEnabled(key string) bool {
	m := s.flags.Load().(map[string]bool)
	return m[key]
}

func (s *Store) Replace(newFlags map[string]bool) {
	s.flags.Store(newFlags)
}

func (s *Store) StartPolling(ctx context.Context, fetch func() (map[string]bool, error), interval time.Duration) {
	ticker := time.NewTicker(interval)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if m, err := fetch(); err == nil {
					s.Replace(m)
				}
			}
		}
	}()
}

func main() {
	// simulate an upstream source whose value flips every poll
	flip := true
	fetch := func() (map[string]bool, error) {
		flip = !flip
		return map[string]bool{"checkout-v2": flip, "dark-mode": true}, nil
	}

	s := NewStore()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.StartPolling(ctx, fetch, 100*time.Millisecond)

	fmt.Println("before first poll:", s.IsEnabled("checkout-v2"))
	time.Sleep(350 * time.Millisecond)
	fmt.Println("after polls:      ", s.IsEnabled("checkout-v2"), "(driven by upstream)")

	// an operator toggles the flag directly with an atomic swap
	s.Replace(map[string]bool{"checkout-v2": false, "dark-mode": true})
	fmt.Println("after Replace:    ", s.IsEnabled("checkout-v2"))

	s.Replace(nil) // empty map: every flag reads false
	fmt.Println("after Replace(nil):", s.IsEnabled("checkout-v2"), s.IsEnabled("dark-mode"))
}
