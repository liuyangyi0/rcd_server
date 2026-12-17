package server

import (
	"sync"
	"time"
)

var pollBuckets = []time.Duration{
	100 * time.Millisecond,
	250 * time.Millisecond,
	500 * time.Millisecond,
	1 * time.Second,
	2 * time.Second,
	5 * time.Second,
	10 * time.Second,
	30 * time.Second,
	60 * time.Second,
}

func quantizeSamplingInterval(interval, minInterval time.Duration) time.Duration {
	if minInterval <= 0 {
		minInterval = pollBuckets[0]
	}
	if interval < minInterval {
		interval = minInterval
	}
	for _, bucket := range pollBuckets {
		if interval <= bucket {
			return bucket
		}
	}
	return pollBuckets[len(pollBuckets)-1]
}

type Scheduler struct {
	sync.Mutex
	server              *Server
	tickers             map[time.Duration]*PollGroup
	minSamplingInterval time.Duration
}

func NewScheduler(server *Server) *Scheduler {
	s := &Scheduler{
		server:              server,
		tickers:             make(map[time.Duration]*PollGroup),
		minSamplingInterval: time.Duration(server.ServerCapabilities().MinSupportedSampleRate) * time.Millisecond,
	}
	return s
}

func isClosedCh(ch <-chan struct{}) bool {
	if ch == nil {
		return false
	}
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func (s *Scheduler) GetPollGroup(interval time.Duration) *PollGroup {
	bucket := quantizeSamplingInterval(interval, s.minSamplingInterval)
	s.Lock()
	defer s.Unlock()
	if t, ok := s.tickers[bucket]; ok {
		t.Lock()
		stopped := t.stopped
		t.Unlock()
		if !stopped {
			return t
		}
		delete(s.tickers, bucket)
	}
	t := newPollGroup(s, bucket, s.server.closing)
	s.tickers[bucket] = t
	return t
}

func (s *Scheduler) Subscribe(interval time.Duration, listener PollListener) *PollGroup {
	bucket := quantizeSamplingInterval(interval, s.minSamplingInterval)
	s.Lock()
	defer s.Unlock()
	if isClosedCh(s.server.closing) {
		b := newPollGroup(s, bucket, s.server.closing)
		b.stopLocked()
		return b
	}
	if b, ok := s.tickers[bucket]; ok {
		b.Lock()
		if !b.stopped {
			b.addSubLocked(listener)
			b.Unlock()
			return b
		}
		b.Unlock()
		delete(s.tickers, bucket)
	}
	b := newPollGroup(s, bucket, s.server.closing)
	s.tickers[bucket] = b
	b.Lock()
	b.addSubLocked(listener)
	b.Unlock()
	return b
}

func (s *Scheduler) Unsubscribe(interval time.Duration, listener PollListener) {
	bucket := quantizeSamplingInterval(interval, s.minSamplingInterval)
	s.Lock()
	defer s.Unlock()
	b, ok := s.tickers[bucket]
	if !ok {
		return
	}
	b.Lock()
	delete(b.subs, listener)
	if len(b.subs) == 0 {
		b.stopLocked()
		delete(s.tickers, bucket)
	}
	b.Unlock()
}

type PollGroup struct {
	sync.Mutex
	scheduler      *Scheduler
	cancellationCh chan struct{}
	stopCh         chan struct{}
	running        bool
	stopped        bool
	interval       time.Duration
	subs           map[PollListener]struct{}
}

func NewPollGroup(interval time.Duration, cancellationCh chan struct{}) *PollGroup {
	return newPollGroup(nil, interval, cancellationCh)
}

func newPollGroup(scheduler *Scheduler, interval time.Duration, cancellationCh chan struct{}) *PollGroup {
	if interval <= 0 {
		interval = pollBuckets[0]
	}
	return &PollGroup{
		scheduler:      scheduler,
		cancellationCh: cancellationCh,
		stopCh:         make(chan struct{}),
		interval:       interval,
		subs:           map[PollListener]struct{}{},
	}
}

func (b *PollGroup) addSubLocked(listener PollListener) {
	b.subs[listener] = struct{}{}
	if !b.running {
		b.running = true
		go b.run()
	}
}

func (b *PollGroup) stopLocked() {
	if !b.stopped {
		b.stopped = true
		close(b.stopCh)
	}
}

func (b *PollGroup) run() {
	ticker := time.NewTicker(b.interval)
	defer ticker.Stop()
	for {
		select {
		case <-b.cancellationCh:
			b.Lock()
			// log.Printf("Closing PollGroup %d ms with %d subs\n", b.interval.Nanoseconds()/1000000, len(b.subs))
			for sub := range b.subs {
				delete(b.subs, sub)
			}
			b.stopLocked()
			b.Unlock()
			return
		case <-b.stopCh:
			return
		case <-ticker.C:
			b.Lock()
			listeners := make([]PollListener, 0, len(b.subs))
			for sub := range b.subs {
				listeners = append(listeners, sub)
			}
			b.Unlock()
			for _, listener := range listeners {
				listener.Poll()
			}
		}
	}
}

func (b *PollGroup) Subscribe(listener PollListener) {
	if b.scheduler != nil {
		s := b.scheduler
		s.Lock()
		defer s.Unlock()
		if isClosedCh(b.cancellationCh) {
			b.Lock()
			b.stopLocked()
			b.Unlock()
			return
		}
		b.Lock()
		if !b.stopped {
			b.addSubLocked(listener)
			b.Unlock()
			return
		}
		b.Unlock()
		// TOCTOU recovery: b was stopped by its last subscriber unsubscribing
		// before Subscribe ran. Transparently re-acquire or create a live bucket
		// for the same interval under the scheduler lock.
		if live, ok := s.tickers[b.interval]; ok && live != b {
			live.Lock()
			if !live.stopped {
				live.addSubLocked(listener)
				live.Unlock()
				return
			}
			live.Unlock()
			delete(s.tickers, b.interval)
		}
		live := newPollGroup(s, b.interval, s.server.closing)
		s.tickers[b.interval] = live
		live.Lock()
		live.addSubLocked(listener)
		live.Unlock()
		return
	}
	b.Lock()
	if !b.stopped && !isClosedCh(b.cancellationCh) {
		b.addSubLocked(listener)
	}
	b.Unlock()
}

func (b *PollGroup) Unsubscribe(listener PollListener) {
	if b.scheduler != nil {
		s := b.scheduler
		s.Lock()
		defer s.Unlock()
		b.Lock()
		_, had := b.subs[listener]
		delete(b.subs, listener)
		if len(b.subs) == 0 {
			if cur, ok := s.tickers[b.interval]; ok && cur == b {
				delete(s.tickers, b.interval)
			}
			b.stopLocked()
		}
		stopped := b.stopped
		b.Unlock()
		if !had && stopped {
			if cur, ok := s.tickers[b.interval]; ok && cur != b {
				cur.Lock()
				delete(cur.subs, listener)
				if len(cur.subs) == 0 {
					delete(s.tickers, b.interval)
					cur.stopLocked()
				}
				cur.Unlock()
			}
		}
		return
	}
	b.Lock()
	delete(b.subs, listener)
	b.Unlock()
}

type PollListener interface {
	Poll()
}
