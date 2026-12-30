package mutex

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"sync"

	"github.com/gorilla/mux"

	cmap "github.com/orcaman/concurrent-map"
	log "github.com/sirupsen/logrus"
)

// entry is one named lock. ch holds a token while the lock is taken. refs counts
// the holder and everybody waiting, so the entry stays the same object for all
// of them and is only removed once nobody uses it.
type entry struct {
	ch   chan struct{}
	refs int
}

var (
	locksMu sync.Mutex
	locks   = map[string]*entry{}

	// softLocks counts, per context uid, how often LockWithContext was called.
	softLocks = cmap.New()
)

// keys lists the named locks that are held or waited for, and the contexts
// that hold one.
func keys() []string {
	locksMu.Lock()
	ks := make([]string, 0, len(locks))
	for k := range locks {
		ks = append(ks, k)
	}
	locksMu.Unlock()
	sort.Strings(ks)
	return append(ks, softLocks.Keys()...)
}

// IsEmpty reports whether no lock is held.
func IsEmpty() bool {
	return len(keys()) == 0
}

func ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ks := keys()
	w.Write([]byte(fmt.Sprintf("Current number of locks: %d\nLocks: %+v\nUse /mutex/unlock/{id} endpoint to mutex", len(ks), ks)))
}

func UnlockHTTP(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	if release(vars["id"]) {
		ks := keys()
		w.Write([]byte(fmt.Sprintf("Unlocked mutex %s.\nCurrent number of locks: %d\nLocks: %+v",
			vars["id"], len(ks), ks)))
		return
	}
	w.Write([]byte(fmt.Sprintf("Mutex %s not found!", vars["id"])))
}

// checkSoftLock checks in softLocks how often an existing mutex was already SoftLocked.
// The counter is there to avoid multiple recursive locking of an object in the softLocks.
// This happens if multiple handlers call each other and try to lock/unlock multiple times
// the same mutex.
func checkSoftLock(s string) int {
	if v, ok := softLocks.Get(fmt.Sprintf("nLocks:%s", s)); ok {
		return v.(int)
	}
	return 0
}

// LockWithContext locks a mutex only if it hasn't been locked before in a context.
// LockWithContext should be used to lock objects like faucets etc.
// The context carries a uid that is unique the each request (message, button press, etc.).
// If the uid has a lock already *for a certain object*, it increments the
// nLocks in the softLocks. If not, it locks the object. This is supposed to lock only if nLock == 0.
func LockWithContext(ctx context.Context, s string) {
	uid := ctx.Value("uid").(string)
	if len(uid) == 0 {
		log.Error("[Mutex] LockWithContext: uid is empty!")
	}
	if len(s) == 0 {
		log.Error("[Mutex] LockWithContext: s is empty!")
	}
	// sync mutex to sync checkSoftLock with the increment of nLocks
	// same user can't lock the same object multiple times
	Lock(fmt.Sprintf("mutex-sync:%s:%s", s, uid))
	var nLocks = checkSoftLock(uid)
	if nLocks == 0 {
		Lock(s)
	} else {
		log.Tracef("[Mutex] Skip lock (nLocks: %d)", nLocks)
	}
	nLocks++
	softLocks.Set(fmt.Sprintf("nLocks:%s", uid), nLocks)
	Unlock(fmt.Sprintf("mutex-sync:%s:%s", s, uid))
}

// UnlockWithContext unlock a mutex only if it has been locked once within a context.
// If it has been locked more than once
// it only decrements nLocks and skips the unlock of the mutex. This is supposed to unlock only for
// nLocks == 1
func UnlockWithContext(ctx context.Context, s string) {
	uid := ctx.Value("uid").(string)
	if len(uid) == 0 {
		log.Error("[Mutex] UnlockWithContext: uid is empty!")
		return
	}
	if len(s) == 0 {
		log.Error("[Mutex] UnlockWithContext: s is empty!")
		return
	}
	Lock(fmt.Sprintf("mutex-sync:%s:%s", s, uid))
	var nLocks = checkSoftLock(uid)
	nLocks--
	softLocks.Set(fmt.Sprintf("nLocks:%s", uid), nLocks)
	if nLocks == 0 {
		Unlock(s)
		softLocks.Remove(fmt.Sprintf("nLocks:%s", uid))
	} else {
		log.Tracef("[Mutex] Skip unlock (nLocks: %d)", nLocks)
	}
	Unlock(fmt.Sprintf("mutex-sync:%s:%s", s, uid))
}

// Lock takes the lock named s, waiting until nobody else holds it.
func Lock(s string) {
	log.Tracef("[Mutex] Attempt Lock %s", s)
	locksMu.Lock()
	e := locks[s]
	if e == nil {
		e = &entry{ch: make(chan struct{}, 1)}
		locks[s] = e
	}
	e.refs++
	locksMu.Unlock()
	e.ch <- struct{}{}
	log.Tracef("[Mutex] Locked %s", s)
}

// Unlock frees the lock named s.
func Unlock(s string) {
	if !release(s) {
		// this should never happen, unless an admin already unlocked it.
		log.Errorf("[Mutex] ⚠️⚠️⚠️ Unlock %s is not locked. Skip.", s)
		return
	}
	log.Tracef("[Mutex] Unlocked %s", s)
}

// release frees s and reports whether it was held.
func release(s string) bool {
	locksMu.Lock()
	defer locksMu.Unlock()
	e := locks[s]
	if e == nil {
		return false
	}
	select {
	case <-e.ch:
	default:
		return false
	}
	if e.refs--; e.refs == 0 {
		delete(locks, s)
	}
	return true
}
