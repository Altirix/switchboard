package edge

import (
	"sync"
	"time"
)

// maxBuckets is how many buckets the limiter keeps before it drops the full ones.
const maxBuckets = 1024

// limiter gives each client of a path its own token bucket: the requests of one minute at once, then an even rate.
type limiter struct {
	mu      sync.Mutex
	buckets map[limitKey]*bucket
}

type limitKey struct{ path, client string }

type bucket struct {
	tokens, perSecond, size float64
	last                    time.Time
}

// fill adds the tokens since the last fill.
func (b *bucket) fill(now time.Time) {
	b.tokens = min(b.size, b.tokens+max(0, now.Sub(b.last).Seconds())*b.perSecond)
	b.last = now
}

// allow takes a token of the client's bucket on the path. With none left, it gives the time until the next one.
func (l *limiter) allow(k limitKey, perMinute int, now time.Time) (bool, time.Duration) {
	if perMinute == 0 {
		return true, 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.buckets[k]
	if b == nil {
		l.sweep(now)
		b = &bucket{tokens: float64(perMinute), perSecond: float64(perMinute) / 60, size: float64(perMinute), last: now}
		if l.buckets == nil {
			l.buckets = map[limitKey]*bucket{}
		}
		l.buckets[k] = b
	}
	b.fill(now)
	if b.tokens < 1 {
		return false, time.Duration((1 - b.tokens) / b.perSecond * float64(time.Second))
	}
	b.tokens--
	return true, 0
}

// sweep drops the full buckets when there are many. A full bucket is as good as none.
func (l *limiter) sweep(now time.Time) {
	if len(l.buckets) < maxBuckets {
		return
	}
	for k, b := range l.buckets {
		if b.fill(now); b.tokens >= b.size {
			delete(l.buckets, k)
		}
	}
}
