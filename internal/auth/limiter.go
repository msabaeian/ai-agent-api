package auth

import (
	"container/list"
	"sync"

	"golang.org/x/time/rate"
)

func perMinute(n int) rate.Limit { return rate.Limit(float64(n) / 60.0) }

// KeyedLimiter is a token-bucket limiter per key with bounded cardinality:
// when full, the least recently used key is evicted.
type KeyedLimiter struct {
	mu    sync.Mutex
	limit rate.Limit
	burst int
	max   int
	items map[string]*list.Element
	lru   *list.List
}

type limiterEntry struct {
	key string
	lim *rate.Limiter
}

// NewKeyedLimiter creates a limiter tracking at most max keys.
func NewKeyedLimiter(limit rate.Limit, burst, max int) *KeyedLimiter {
	if max < 1 {
		max = 1
	}
	if burst < 1 {
		burst = 1
	}
	return &KeyedLimiter{limit: limit, burst: burst, max: max, items: map[string]*list.Element{}, lru: list.New()}
}

// Allow reports whether a request for key may proceed.
func (k *KeyedLimiter) Allow(key string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	if el, ok := k.items[key]; ok {
		k.lru.MoveToFront(el)
		return el.Value.(*limiterEntry).lim.Allow()
	}
	for k.lru.Len() >= k.max {
		old := k.lru.Back()
		k.lru.Remove(old)
		delete(k.items, old.Value.(*limiterEntry).key)
	}
	e := &limiterEntry{key: key, lim: rate.NewLimiter(k.limit, k.burst)}
	k.items[key] = k.lru.PushFront(e)
	return e.lim.Allow()
}

// Len returns the number of tracked keys.
func (k *KeyedLimiter) Len() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.lru.Len()
}
