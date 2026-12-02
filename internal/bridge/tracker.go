package bridge

import (
	"sync"
	"sync/atomic"
	"time"
)

type messageReference struct {
	officialID string
	scene      string
	target     string
	nextSeq    int
	receivedAt time.Time
	expires    time.Time
}

type messageTracker struct {
	mu      sync.Mutex
	next    atomic.Int64
	ttl     time.Duration
	entries map[int64]messageReference
	recent  map[string]int64
}

func newMessageTracker(ttl time.Duration) *messageTracker {
	tracker := &messageTracker{
		ttl:     ttl,
		entries: make(map[int64]messageReference),
		recent:  make(map[string]int64),
	}
	tracker.next.Store(time.Now().Unix()%1_000_000_000 + 1)
	return tracker
}

func (t *messageTracker) Track(officialID, scene, target string) int64 {
	return t.track(officialID, scene, target, false)
}

func (t *messageTracker) TrackIncoming(officialID, scene, target string) int64 {
	return t.track(officialID, scene, target, true)
}

func (t *messageTracker) track(officialID, scene, target string, incoming bool) int64 {
	localID := t.next.Add(1)
	now := time.Now()
	t.mu.Lock()
	t.cleanupLocked()
	reference := messageReference{
		officialID: officialID,
		scene:      scene,
		target:     target,
		expires:    now.Add(t.ttl),
	}
	if incoming {
		reference.receivedAt = now
		t.recent[messageTargetKey(scene, target)] = localID
	}
	t.entries[localID] = reference
	t.mu.Unlock()
	return localID
}

func (t *messageTracker) NextReply(localID int64, scene, target string) (string, int, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.cleanupLocked()
	entry, ok := t.entries[localID]
	if !ok || entry.officialID == "" || entry.scene != scene || entry.target != target {
		return "", 0, false
	}
	entry.nextSeq++
	entry.expires = time.Now().Add(t.ttl)
	t.entries[localID] = entry
	return entry.officialID, entry.nextSeq, true
}

func (t *messageTracker) NextRecentReply(scene, target string, window time.Duration) (string, int, bool) {
	if window <= 0 {
		return "", 0, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.cleanupLocked()
	key := messageTargetKey(scene, target)
	localID, ok := t.recent[key]
	if !ok {
		return "", 0, false
	}
	entry, ok := t.entries[localID]
	if !ok || entry.receivedAt.IsZero() || time.Since(entry.receivedAt) > window {
		delete(t.recent, key)
		return "", 0, false
	}
	entry.nextSeq++
	entry.expires = time.Now().Add(t.ttl)
	t.entries[localID] = entry
	return entry.officialID, entry.nextSeq, true
}

func (t *messageTracker) cleanupLocked() {
	now := time.Now()
	for id, entry := range t.entries {
		if now.After(entry.expires) {
			delete(t.entries, id)
		}
	}
	for key, id := range t.recent {
		if _, ok := t.entries[id]; !ok {
			delete(t.recent, key)
		}
	}
}

func messageTargetKey(scene, target string) string {
	return scene + "\x00" + target
}

type deduplicator struct {
	mu      sync.Mutex
	ttl     time.Duration
	entries map[string]time.Time
}

func newDeduplicator(ttl time.Duration) *deduplicator {
	return &deduplicator{ttl: ttl, entries: make(map[string]time.Time)}
}

func (d *deduplicator) First(key string) bool {
	if key == "" {
		return true
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	now := time.Now()
	for candidate, expires := range d.entries {
		if now.After(expires) {
			delete(d.entries, candidate)
		}
	}
	if expires, ok := d.entries[key]; ok && now.Before(expires) {
		return false
	}
	d.entries[key] = now.Add(d.ttl)
	return true
}

func (d *deduplicator) Forget(key string) {
	if key == "" {
		return
	}
	d.mu.Lock()
	delete(d.entries, key)
	d.mu.Unlock()
}
