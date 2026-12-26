package pairings

import (
	"sync"
	"time"
)

// Limiter allows at most perKey attempts per key and total attempts overall
// in any sliding window. An attempt that succeeds can be refunded, so only
// failures count: pairing with several agents in a row is normal.
type Limiter struct {
	perKey, total int
	window        time.Duration

	mu   sync.Mutex
	keys map[string][]time.Time
	all  []time.Time
}

func NewLimiter(perKey, total int, window time.Duration) *Limiter {
	return &Limiter{perKey: perKey, total: total, window: window, keys: map[string][]time.Time{}}
}

// Allow records an attempt for key at now, unless that would exceed a limit.
func (l *Limiter) Allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	cut := now.Add(-l.window)
	l.all = prune(l.all, cut)
	for k, ts := range l.keys {
		if ts = prune(ts, cut); len(ts) == 0 {
			delete(l.keys, k)
		} else {
			l.keys[k] = ts
		}
	}
	if len(l.all) >= l.total || len(l.keys[key]) >= l.perKey {
		return false
	}
	l.all = append(l.all, now)
	l.keys[key] = append(l.keys[key], now)
	return true
}

// Refund takes back the attempt that Allow recorded for key at now.
func (l *Limiter) Refund(key string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.all = dropLast(l.all, now)
	l.keys[key] = dropLast(l.keys[key], now)
}

func dropLast(ts []time.Time, t time.Time) []time.Time {
	for i := len(ts) - 1; i >= 0; i-- {
		if ts[i].Equal(t) {
			return append(ts[:i:i], ts[i+1:]...)
		}
	}
	return ts
}

func prune(ts []time.Time, cut time.Time) []time.Time {
	i := 0
	for i < len(ts) && !ts[i].After(cut) {
		i++
	}
	return ts[i:]
}
