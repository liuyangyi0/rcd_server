package api

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"rcd_manager/internal/domain"
)

const defaultMaxSubscribers = 64

var ErrTooManySubscribers = errors.New("too many active event subscribers")

// Broker is a bounded best-effort invalidation stream. On subscriber overflow
// it replaces queued detail with one resync event, so consumers never mistake a
// dropped event for a complete state history.
type Broker struct {
	mu             sync.RWMutex
	subscribers    map[uint64]*brokerSubscriber
	maxSubscribers int
	nextID         atomic.Uint64
	dropped        atomic.Uint64
	clock          func() time.Time
	closed         bool
}

type brokerSubscriber struct {
	mu     sync.Mutex
	events chan Event
	cancel context.CancelFunc
	closed bool
}

func NewBroker() *Broker {
	return &Broker{
		subscribers:    make(map[uint64]*brokerSubscriber),
		maxSubscribers: defaultMaxSubscribers,
		clock:          time.Now,
	}
}

func (b *Broker) Subscribe(ctx context.Context) (Subscription, error) {
	subscriptionContext, cancel := context.WithCancel(ctx)
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		cancel()
		return Subscription{}, fmt.Errorf("event broker closed: %w", domain.ErrShuttingDown)
	}
	limit := b.maxSubscribers
	if limit <= 0 {
		limit = defaultMaxSubscribers
	}
	if len(b.subscribers) >= limit {
		b.mu.Unlock()
		cancel()
		return Subscription{}, ErrTooManySubscribers
	}
	id := b.nextID.Add(1)
	channel := make(chan Event, 64)
	b.subscribers[id] = &brokerSubscriber{events: channel, cancel: cancel}
	b.mu.Unlock()
	var once sync.Once
	closeSubscription := func() {
		once.Do(func() {
			cancel()
			b.mu.Lock()
			if existing, ok := b.subscribers[id]; ok {
				delete(b.subscribers, id)
				existing.mu.Lock()
				if !existing.closed {
					existing.closed = true
					close(existing.events)
				}
				existing.mu.Unlock()
			}
			b.mu.Unlock()
		})
	}
	go func() {
		<-subscriptionContext.Done()
		closeSubscription()
	}()
	return Subscription{Events: channel, Close: closeSubscription}, nil
}

func (b *Broker) Publish(event Event) {
	if event.Time.IsZero() {
		event.Time = b.clock().UTC()
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.closed {
		return
	}
	for _, subscriber := range b.subscribers {
		subscriber.mu.Lock()
		if !subscriber.closed {
			select {
			case subscriber.events <- event:
			default:
				b.dropped.Add(1)
				// Replace all queued detail items with one guaranteed resync event
				// while holding subscriber.mu so concurrent Publish calls cannot
				// steal the freed slot and drop resync.
				for {
					select {
					case <-subscriber.events:
					default:
						goto drained
					}
				}
			drained:
				subscriber.events <- Event{Type: "resync", Time: event.Time}
			}
		}
		subscriber.mu.Unlock()
	}
}

func (b *Broker) Stats() (subscribers int, dropped uint64) {
	b.mu.RLock()
	subscribers = len(b.subscribers)
	b.mu.RUnlock()
	return subscribers, b.dropped.Load()
}

func (b *Broker) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.closed = true
	for id, subscriber := range b.subscribers {
		delete(b.subscribers, id)
		subscriber.mu.Lock()
		if !subscriber.closed {
			subscriber.closed = true
			close(subscriber.events)
		}
		subscriber.mu.Unlock()
		subscriber.cancel()
	}
}
