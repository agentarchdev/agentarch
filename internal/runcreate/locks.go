package runcreate

import "sync"

// keyLocks serializes work for one key inside this process: either a create
// that carries an Idempotency-Key, or a coding create in one workspace. Without
// it, a request can replay the idempotency outcome while the first attempt is
// still inside Workflow.Start and answer 201 for a run whose workflow was
// never started, or two coding creates in one workspace can both pass the
// active-run check.
//
// With the in-memory store this process-local lock is the whole serialization.
// A shared Postgres store also implements runs.Locker, whose database lease
// serializes the same work across control-plane replicas.
type keyLocks struct {
	mu      sync.Mutex
	entries map[string]*keyLock
}

type keyLock struct {
	mu   sync.Mutex
	refs int
}

func newKeyLocks() *keyLocks {
	return &keyLocks{entries: make(map[string]*keyLock)}
}

// lock acquires the lock for key and returns its release function. A lock is
// removed once no caller holds or waits for it, so the map does not grow with
// every run ever created.
func (k *keyLocks) lock(key string) func() {
	k.mu.Lock()
	entry := k.entries[key]
	if entry == nil {
		entry = &keyLock{}
		k.entries[key] = entry
	}
	entry.refs++
	k.mu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		k.mu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(k.entries, key)
		}
		k.mu.Unlock()
	}
}
