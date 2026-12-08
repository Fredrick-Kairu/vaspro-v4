// Package paylinks fakes billing's answers about Pay now links for
// payments' tests (internal/payments/adapters.Billing, task 9.7-2).
package paylinks

import (
	"context"
	"sync"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/payments/adapters"
)

// Fake answers each token as set; any other is unknown. FailWith makes
// every call fail, as billing down would.
type Fake struct {
	mu       sync.Mutex
	links    map[string]adapters.PayLink
	failWith error
	Calls    int
}

// New is a Fake that knows no links.
func New() *Fake { return &Fake{links: map[string]adapters.PayLink{}} }

// Set answers token with l.
func (f *Fake) Set(token string, l adapters.PayLink) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.links[token] = l
}

// SetState changes a link's state, keeping the rest.
func (f *Fake) SetState(token, state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	l := f.links[token]
	l.State = state
	f.links[token] = l
}

// FailWith makes every call fail with err (nil restores).
func (f *Fake) FailWith(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failWith = err
}

// ResolvePayLink implements adapters.Billing: a link that isn't live
// shows nothing of its invoice, as billing's does.
func (f *Fake) ResolvePayLink(_ context.Context, token string) (adapters.PayLink, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls++
	if f.failWith != nil {
		return adapters.PayLink{}, f.failWith
	}
	l, ok := f.links[token]
	if !ok {
		return adapters.PayLink{State: "unknown"}, nil
	}
	if l.State != "live" {
		return adapters.PayLink{State: l.State}, nil
	}
	return l, nil
}
