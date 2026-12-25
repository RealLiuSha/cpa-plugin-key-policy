package plugin

import (
	"sync"
	"sync/atomic"
	"time"
)

const (
	responseTargetCapacity = 16384
	responseTargetTTL      = time.Hour
)

type responseTarget struct {
	authIndex string
	path      string
	at        time.Time
	seq       uint64
}

type responseTargetOrder struct {
	id  string
	seq uint64
	at  time.Time
}

// responseTargets correlates request.intercept_after with response.intercept_after
// by CPA's RequestID: conductor clones Metadata before writing selected_auth_index,
// so response.intercept_after does not carry the winning channel. Retries on the
// same RequestID overwrite or delete the prior attempt so the winning attempt wins.
// Failed requests never reach response.intercept_after, so entries are bounded by
// capacity and TTL.
type responseTargets struct {
	mu       sync.Mutex
	now      func() time.Time
	capacity int
	ttl      time.Duration
	seq      uint64
	order    []responseTargetOrder
	index    map[string]responseTarget
	count    atomic.Int64
}

func newResponseTargets(now func() time.Time) *responseTargets {
	if now == nil {
		now = time.Now
	}
	return &responseTargets{
		now:      now,
		capacity: responseTargetCapacity,
		ttl:      responseTargetTTL,
		index:    make(map[string]responseTarget),
	}
}

func (r *responseTargets) len() int {
	if r == nil {
		return 0
	}
	return int(r.count.Load())
}

func (r *responseTargets) set(requestID, authIndex, path string) {
	if r == nil || requestID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	r.trimLocked(now)
	if _, exists := r.index[requestID]; !exists {
		for len(r.index) >= r.capacity && len(r.order) > 0 {
			oldest := r.order[0]
			r.order = r.order[1:]
			if live, ok := r.index[oldest.id]; ok && live.seq == oldest.seq {
				delete(r.index, oldest.id)
			}
		}
	}
	r.seq++
	r.index[requestID] = responseTarget{authIndex: authIndex, path: path, at: now, seq: r.seq}
	r.order = append(r.order, responseTargetOrder{id: requestID, seq: r.seq, at: now})
	r.compactOrderLocked()
	r.count.Store(int64(len(r.index)))
}

func (r *responseTargets) delete(requestID string) {
	if r == nil || requestID == "" || r.count.Load() == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.index, requestID)
	r.count.Store(int64(len(r.index)))
}

func (r *responseTargets) has(requestID string) bool {
	if r == nil || requestID == "" || r.count.Load() == 0 {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.index[requestID]
	if !ok {
		return false
	}
	if entry.at.Before(r.now().Add(-r.ttl)) {
		delete(r.index, requestID)
		r.count.Store(int64(len(r.index)))
		return false
	}
	return true
}

func (r *responseTargets) take(requestID string) (authIndex, path string, ok bool) {
	if r == nil || requestID == "" || r.count.Load() == 0 {
		return "", "", false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, exists := r.index[requestID]
	if !exists {
		return "", "", false
	}
	delete(r.index, requestID)
	r.count.Store(int64(len(r.index)))
	if entry.at.Before(r.now().Add(-r.ttl)) {
		return "", "", false
	}
	return entry.authIndex, entry.path, true
}

func (r *responseTargets) trimLocked(now time.Time) {
	cutoff := now.Add(-r.ttl)
	drop := 0
	for drop < len(r.order) {
		head := r.order[drop]
		live, ok := r.index[head.id]
		if !ok || live.seq != head.seq {
			drop++
			continue
		}
		if head.at.Before(cutoff) {
			delete(r.index, head.id)
			drop++
			continue
		}
		break
	}
	if drop > 0 {
		r.order = r.order[drop:]
	}
}

func (r *responseTargets) compactOrderLocked() {
	if len(r.order) > 2*r.capacity && len(r.order) > 2*len(r.index) {
		compacted := make([]responseTargetOrder, 0, len(r.index))
		for _, item := range r.order {
			if live, ok := r.index[item.id]; ok && live.seq == item.seq {
				compacted = append(compacted, item)
			}
		}
		r.order = compacted
	}
}
