package bandwidth

import (
	"encoding/json"
	"math"
	"time"

	"vrcvh/internal/settings"
)

// Settings validates each named rate before the manager is created.
func namedRates(text string) map[string]int64 {
	var values map[string]string
	_ = json.Unmarshal([]byte(text), &values)
	if len(values) == 0 {
		return nil
	}
	rates := make(map[string]int64, len(values))
	for k, v := range values {
		rates[k], _ = settings.ParseRate(v)
	}
	return rates
}

type key struct{ pool, name string }
type bucket struct {
	last                   time.Time
	tokens, rate, capacity float64
}

// Never charge a parent while waiting on a narrower child. All pools for a
// single transfer are refilled, checked and debited under the manager lock.
type allowance struct {
	buckets   [4]*bucket
	n         int
	available float64
}

func (m *Manager) take(now time.Time, f Flow, want int) int {
	r := m.values
	var a allowance
	a.available = math.Inf(1)
	add := func(pool, name string, limit int64) {
		if limit == 0 {
			return
		}
		k := key{pool, name}
		b := m.buckets[k]
		if b == nil {
			rate := float64(limit)
			capacity := max(1, rate*r.Duration("bandwidth.burst").Seconds())
			b = &bucket{tokens: capacity, rate: rate, capacity: capacity}
			m.buckets[k] = b
		} else {
			b.tokens = min(b.capacity, b.tokens+now.Sub(b.last).Seconds()*b.rate)
		}
		b.last = now
		a.available = min(a.available, b.tokens)
		a.buckets[a.n] = b
		a.n++
	}
	if f.Upload {
		add("upload", "", r.Int("bandwidth.upload"))
		add("stream", f.Stream, r.Int("bandwidth.stream"))
	} else {
		add("download", "", r.Int("bandwidth.download"))
		if f.Background {
			add("background", "", r.Int("bandwidth.background"))
		}
		if f.Source != "" {
			add("source", f.Source, m.sources[f.Source])
		}
		if f.Proxy != "" {
			add("proxy", f.Proxy, m.proxies[f.Proxy])
		}
	}
	if a.available < float64(want) {
		want = int(a.available)
	}
	for _, b := range a.buckets[:a.n] {
		b.tokens -= float64(want)
	}
	if now.After(m.sweep) {
		// Fully refilled, idle buckets can be recreated without granting
		// extra bursts. Bound state by active flows, not server lifetime.
		for k, b := range m.buckets {
			if b.tokens+now.Sub(b.last).Seconds()*b.rate >= b.capacity {
				delete(m.buckets, k)
			}
		}
		m.sweep = now.Add(time.Minute)
	}
	return want
}
