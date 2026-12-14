package store

import (
	"context"
	"sync"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// LocalDoorbell is the Mode-A in-process pub/sub Ring broadcast matching
// createLocalDoorbell semantics for in-process notification fan-out.
type LocalDoorbell struct {
	mu   sync.RWMutex
	next uint64
	subs map[uint64]*doorbellSub
}

type doorbellSub struct {
	ch     chan contracts.Ring
	mu     sync.Mutex
	closed bool
}

// NewLocalDoorbell creates an in-process Doorbell.
func NewLocalDoorbell() *LocalDoorbell {
	return &LocalDoorbell{
		subs: make(map[uint64]*doorbellSub),
	}
}

// Notify broadcasts ring non-blockingly to all active subscribers.
func (d *LocalDoorbell) Notify(_ context.Context, ring contracts.Ring) error {
	d.mu.RLock()
	subs := make([]*doorbellSub, 0, len(d.subs))
	for _, s := range d.subs {
		subs = append(subs, s)
	}
	d.mu.RUnlock()

	for _, s := range subs {
		s.mu.Lock()
		if !s.closed {
			select {
			case s.ch <- ring:
			default:
				// Doorbells are loss-tolerant hints; never block DB writers on slow readers.
			}
		}
		s.mu.Unlock()
	}
	return nil
}

// Subscribe registers a listener and returns its ring channel plus a cleanup callback.
func (d *LocalDoorbell) Subscribe(ctx context.Context) (<-chan contracts.Ring, func(), error) {
	sub := &doorbellSub{ch: make(chan contracts.Ring, 1024)}
	d.mu.Lock()
	d.next++
	id := d.next
	d.subs[id] = sub
	d.mu.Unlock()

	done := make(chan struct{})
	var once sync.Once
	unsub := func() {
		once.Do(func() {
			close(done)
			d.mu.Lock()
			delete(d.subs, id)
			d.mu.Unlock()

			sub.mu.Lock()
			sub.closed = true
			close(sub.ch)
			sub.mu.Unlock()
		})
	}

	if ctx != nil && ctx.Done() != nil {
		go func() {
			select {
			case <-ctx.Done():
				unsub()
			case <-done:
			}
		}()
	}
	return sub.ch, unsub, nil
}
