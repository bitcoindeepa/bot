// Package mutex serialises work on a named object (a user, a faucet, an
// approval) across goroutines.
package mutex

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"sync"

	"github.com/gorilla/mux"
	log "github.com/sirupsen/logrus"
)

// entry is the lock for one key. Holding the lock means owning the one slot
// in ch. refs counts goroutines that hold or wait for it; the entry leaves
// the map only when that reaches zero, so everyone contending for a key
// always uses the same entry.
type entry struct {
	ch   chan struct{}
	refs int
}

var (
	mu      sync.Mutex
	entries = map[string]*entry{}
	// soft counts how often a request (uid) holds an object, so handlers
	// that call each other within one request lock it only once.
	soft = map[string]int{}
)

// Lock blocks until it holds the lock for s.
func Lock(s string) {
	mu.Lock()
	e := entries[s]
	if e == nil {
		e = &entry{ch: make(chan struct{}, 1)}
		entries[s] = e
	}
	e.refs++
	mu.Unlock()
	e.ch <- struct{}{}
	log.Tracef("[Mutex] Locked %s", s)
}

// Unlock releases the lock for s. Releasing a lock that is not held is a bug
// in the caller; it is logged and ignored instead of crashing the process.
func Unlock(s string) {
	mu.Lock()
	defer mu.Unlock()
	e := entries[s]
	if e == nil {
		log.Errorf("[Mutex] ⚠️ Unlock %s: not locked. Skip.", s)
		return
	}
	select {
	case <-e.ch:
	default:
		log.Errorf("[Mutex] ⚠️ Unlock %s: not locked. Skip.", s)
		return
	}
	e.refs--
	if e.refs == 0 {
		delete(entries, s)
	}
	log.Tracef("[Mutex] Unlocked %s", s)
}

func softKey(uid, s string) string { return uid + "\x00" + s }

func requestID(ctx context.Context) string {
	uid, _ := ctx.Value("uid").(string)
	return uid
}

// LockWithContext locks s once per request. The context carries a uid unique
// to each request (message, button press). If this request already holds s,
// it only counts the nested lock; another request blocks until it is free.
// Without a uid it is a plain Lock.
func LockWithContext(ctx context.Context, s string) {
	if s == "" {
		log.Error("[Mutex] LockWithContext: s is empty!")
	}
	uid := requestID(ctx)
	if uid == "" {
		log.Error("[Mutex] LockWithContext: uid is empty!")
		Lock(s)
		return
	}
	k := softKey(uid, s)
	mu.Lock()
	n := soft[k]
	soft[k] = n + 1
	mu.Unlock()
	if n == 0 {
		Lock(s)
	} else {
		log.Tracef("[Mutex] Skip lock of %s (nLocks: %d)", s, n)
	}
}

// UnlockWithContext undoes one LockWithContext of s by this request and
// releases s when it was the outermost one.
func UnlockWithContext(ctx context.Context, s string) {
	if s == "" {
		log.Error("[Mutex] UnlockWithContext: s is empty!")
	}
	uid := requestID(ctx)
	if uid == "" {
		log.Error("[Mutex] UnlockWithContext: uid is empty!")
		Unlock(s)
		return
	}
	k := softKey(uid, s)
	mu.Lock()
	n := soft[k]
	switch {
	case n <= 0:
		mu.Unlock()
		log.Errorf("[Mutex] ⚠️ UnlockWithContext %s: not locked by this request. Skip.", s)
		return
	case n == 1:
		delete(soft, k)
	default:
		soft[k] = n - 1
	}
	mu.Unlock()
	if n == 1 {
		Unlock(s)
	} else {
		log.Tracef("[Mutex] Skip unlock of %s (nLocks: %d)", s, n-1)
	}
}

// IsEmpty reports whether no lock is held or waited for.
func IsEmpty() bool {
	mu.Lock()
	defer mu.Unlock()
	return len(entries) == 0
}

func keys() []string {
	mu.Lock()
	defer mu.Unlock()
	ks := make([]string, 0, len(entries))
	for k := range entries {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// ServeHTTP lists the held locks (admin API).
func ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ks := keys()
	fmt.Fprintf(w, "Current number of locks: %d\nLocks: %+v\nPOST /mutex/unlock/{id} to release one", len(ks), ks)
}

// UnlockHTTP force-releases a stuck lock (admin API). The holder's own
// Unlock later finds it free and only logs.
func UnlockHTTP(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]
	mu.Lock()
	_, held := entries[id]
	mu.Unlock()
	if !held {
		http.Error(w, fmt.Sprintf("Mutex %s not found", id), http.StatusNotFound)
		return
	}
	Unlock(id)
	ks := keys()
	fmt.Fprintf(w, "Unlocked mutex %s.\nCurrent number of locks: %d\nLocks: %+v", id, len(ks), ks)
}
