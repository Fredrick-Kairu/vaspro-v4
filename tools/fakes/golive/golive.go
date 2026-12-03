// Package golive is a fake of accounts' go-live sources (task 8.5): the
// ledger's live top-up and webhooks' verified live endpoint, per account.
package golive

import (
	"context"
	"sync"

	"github.com/google/uuid"
)

// Fake answers from what a test set. Nothing set is false.
type Fake struct {
	mu       sync.Mutex
	topups   map[uuid.UUID]bool
	endpoint map[uuid.UUID]bool
	err      error
}

// New is a Fake with nothing done.
func New() *Fake { return &Fake{topups: map[uuid.UUID]bool{}, endpoint: map[uuid.UUID]bool{}} }

// ToppedUp marks tenant as having a live top-up.
func (f *Fake) ToppedUp(tenant uuid.UUID) { f.mu.Lock(); f.topups[tenant] = true; f.mu.Unlock() }

// Verified marks tenant as having a verified live endpoint.
func (f *Fake) Verified(tenant uuid.UUID) { f.mu.Lock(); f.endpoint[tenant] = true; f.mu.Unlock() }

// FailWith makes every answer err (nil to stop).
func (f *Fake) FailWith(err error) { f.mu.Lock(); f.err = err; f.mu.Unlock() }

func (f *Fake) HasLiveTopup(_ context.Context, tenant uuid.UUID) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.topups[tenant], f.err
}

func (f *Fake) HasVerifiedLiveEndpoint(_ context.Context, tenant uuid.UUID) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.endpoint[tenant], f.err
}
