package gateway

import (
	"sync"
	"time"
)

// Breaker is a per-target circuit breaker. After Failures consecutive
// failures a target is skipped for Cooldown; then one trial request is let
// through (half-open). Success closes it, failure reopens it.
type Breaker struct {
	cfg BreakerConfig
	Now func() time.Time

	mu    sync.Mutex
	state map[string]*breakerState
}

type breakerState struct {
	failures  int
	openUntil time.Time
	trial     bool // a half-open trial is in flight
}

// Breaker states as exported in the gateway_breaker_state gauge.
const (
	StateClosed   = 0
	StateOpen     = 1
	StateHalfOpen = 2
)

// NewBreaker returns a breaker with every target closed.
func NewBreaker(cfg BreakerConfig) *Breaker {
	return &Breaker{cfg: cfg, Now: time.Now, state: map[string]*breakerState{}}
}

func (b *Breaker) get(name string) *breakerState {
	s := b.state[name]
	if s == nil {
		s = &breakerState{}
		b.state[name] = s
	}
	return s
}

// Allow reports whether a request may go to the target.
func (b *Breaker) Allow(name string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.get(name)
	if s.failures < b.cfg.Failures {
		return true
	}
	if b.Now().Before(s.openUntil) || s.trial {
		return false
	}
	s.trial = true
	return true
}

// Success closes the target's circuit.
func (b *Breaker) Success(name string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.get(name)
	s.failures, s.trial = 0, false
}

// Abandon ends a half-open trial that told us nothing about the target (the
// client left), so the next request may try again. Counts are unchanged.
func (b *Breaker) Abandon(name string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.get(name).trial = false
}

// Failure counts a failure and opens the circuit at the threshold.
func (b *Breaker) Failure(name string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.get(name)
	s.failures++
	s.trial = false
	if s.failures >= b.cfg.Failures {
		s.openUntil = b.Now().Add(b.cfg.Cooldown)
	}
}

// State reports the target's state for metrics.
func (b *Breaker) State(name string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.get(name)
	switch {
	case s.failures < b.cfg.Failures:
		return StateClosed
	case b.Now().Before(s.openUntil):
		return StateOpen
	default:
		return StateHalfOpen
	}
}
