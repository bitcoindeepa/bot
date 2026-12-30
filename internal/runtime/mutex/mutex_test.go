package mutex

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/mux"
)

func withUID(uid string) context.Context { return context.WithValue(context.Background(), "uid", uid) }

// waitOrFail fails the test instead of hanging when goroutines deadlock.
func waitOrFail(t *testing.T, wg *sync.WaitGroup) {
	t.Helper()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatalf("deadlock: goroutines still waiting for the lock; held: %v", keys())
	}
}

// Many goroutines hammer one key: never two holders at once, and the map is
// empty afterwards.
func TestLockIsExclusiveUnderContention(t *testing.T) {
	var holders, maxHolders atomic.Int32
	counter := 0 // unsynchronised on purpose: -race flags any overlap
	var wg sync.WaitGroup
	for g := 0; g < 64; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				Lock("faucet-1")
				if h := holders.Add(1); h > maxHolders.Load() {
					maxHolders.Store(h)
				}
				counter++
				holders.Add(-1)
				Unlock("faucet-1")
			}
		}()
	}
	waitOrFail(t, &wg)
	if maxHolders.Load() != 1 || counter != 64*200 {
		t.Fatalf("max holders %d, counter %d", maxHolders.Load(), counter)
	}
	if !IsEmpty() {
		t.Fatalf("locks left behind: %v", keys())
	}
}

// The same pattern through LockWithContext, one request per goroutine.
func TestLockWithContextIsExclusiveAcrossRequests(t *testing.T) {
	var holders, maxHolders atomic.Int32
	var wg sync.WaitGroup
	for g := 0; g < 32; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				ctx := withUID(string(rune('A'+g)) + string(rune(i)))
				LockWithContext(ctx, "tipjar-1")
				LockWithContext(ctx, "tipjar-1") // nested call in the same request
				if h := holders.Add(1); h > maxHolders.Load() {
					maxHolders.Store(h)
				}
				holders.Add(-1)
				UnlockWithContext(ctx, "tipjar-1")
				UnlockWithContext(ctx, "tipjar-1")
			}
		}(g)
	}
	waitOrFail(t, &wg)
	if maxHolders.Load() != 1 {
		t.Fatalf("max holders %d", maxHolders.Load())
	}
	if !IsEmpty() || len(soft) != 0 {
		t.Fatalf("left behind: locks %v, soft %v", keys(), soft)
	}
}

// A request that holds object A and then locks object B really holds B.
func TestLockWithContextLocksEachObject(t *testing.T) {
	ctx := withUID("req-1")
	LockWithContext(ctx, "objA")
	LockWithContext(ctx, "objB")
	got := make(chan struct{})
	go func() {
		LockWithContext(withUID("req-2"), "objB")
		close(got)
	}()
	select {
	case <-got:
		t.Fatal("a second request got objB while the first held it")
	case <-time.After(100 * time.Millisecond):
	}
	UnlockWithContext(ctx, "objB")
	select {
	case <-got:
	case <-time.After(time.Second):
		t.Fatal("objB was not released")
	}
	UnlockWithContext(withUID("req-2"), "objB")
	UnlockWithContext(ctx, "objA")
	if !IsEmpty() {
		t.Fatalf("locks left behind: %v", keys())
	}
}

// Unlocking a free lock (a double unlock, or after an admin force unlock)
// logs instead of crashing.
func TestUnlockOfFreeLockDoesNotCrash(t *testing.T) {
	Unlock("never-locked")
	Lock("k")
	Unlock("k")
	Unlock("k")
	UnlockWithContext(withUID("x"), "k")
	if !IsEmpty() {
		t.Fatalf("locks left behind: %v", keys())
	}
}

// The admin force unlock frees a stuck lock, and the holder's own unlock
// afterwards is harmless.
func TestUnlockHTTPReleasesStuckLock(t *testing.T) {
	Lock("111")
	r := mux.SetURLVars(httptest.NewRequest(http.MethodPost, "/mutex/unlock/111", nil), map[string]string{"id": "111"})
	w := httptest.NewRecorder()
	UnlockHTTP(w, r)
	if w.Code != http.StatusOK || !IsEmpty() {
		t.Fatalf("force unlock: %d, locks %v", w.Code, keys())
	}
	Unlock("111") // the original holder finishing
	w = httptest.NewRecorder()
	UnlockHTTP(w, r)
	if w.Code != http.StatusNotFound {
		t.Fatalf("unlock of a free lock: %d", w.Code)
	}
}
