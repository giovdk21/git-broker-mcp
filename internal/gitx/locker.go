package gitx

import "sync"

// Locker is a keyed mutex: one lock per repo ID. Every operation that
// touches a repo — reads included — holds the repo's lock, because a read
// during someone's apply_commits could observe a half-applied state.
// Streamable HTTP can deliver concurrent requests even from a single client,
// so this also serializes that client's own parallel calls. Different repos
// never block each other. Entries are never removed: the key space is bounded
// by the discovered repo count.
type Locker struct {
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

// NewLocker returns an empty Locker.
func NewLocker() *Locker {
	return &Locker{locks: map[string]*sync.Mutex{}}
}

// Lock acquires the lock for key and returns the unlock function.
//
//	defer locker.Lock(repoID)()
func (l *Locker) Lock(key string) func() {
	l.mu.Lock()
	m, ok := l.locks[key]
	if !ok {
		m = &sync.Mutex{}
		l.locks[key] = m
	}
	l.mu.Unlock()
	m.Lock()
	return m.Unlock
}
