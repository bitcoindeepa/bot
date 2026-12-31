package api

import "sync"

// keyedLock serializes work per key (for example one account's wallet
// creation) without holding a global lock. Entries are reference-counted and
// removed when nobody holds or waits for them.
type keyedLock struct {
	mu sync.Mutex
	m  map[string]*keyedEntry
}

type keyedEntry struct {
	sync.Mutex
	refs int
}

func newKeyedLock() *keyedLock { return &keyedLock{m: map[string]*keyedEntry{}} }

// lock blocks until key is free, and returns the function that frees it.
func (k *keyedLock) lock(key string) func() {
	k.mu.Lock()
	e := k.m[key]
	if e == nil {
		e = &keyedEntry{}
		k.m[key] = e
	}
	e.refs++
	k.mu.Unlock()
	e.Lock()
	return func() {
		e.Unlock()
		k.mu.Lock()
		e.refs--
		if e.refs == 0 {
			delete(k.m, key)
		}
		k.mu.Unlock()
	}
}
