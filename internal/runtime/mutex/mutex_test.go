package mutex

import (
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/mux"
)

// Many callers of one lock: never two inside, and nobody is left waiting.
func TestLockIsExclusive(t *testing.T) {
	var wg sync.WaitGroup
	inside, clashes := 0, 0
	var mu sync.Mutex
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; n < 200; n++ {
				Lock("same")
				mu.Lock()
				if inside++; inside > 1 {
					clashes++
				}
				mu.Unlock()
				time.Sleep(time.Microsecond)
				mu.Lock()
				inside--
				mu.Unlock()
				Unlock("same")
			}
		}()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("a caller never got the lock")
	}
	if clashes > 0 {
		t.Fatalf("the lock was held by two callers %d times", clashes)
	}
	if !IsEmpty() {
		t.Fatal("locks left after everyone unlocked")
	}
}

// The admin endpoint frees a stuck lock for the next caller.
func TestUnlockHTTP(t *testing.T) {
	Lock("stuck")
	got := make(chan struct{})
	go func() { Lock("stuck"); close(got) }()
	time.Sleep(20 * time.Millisecond)
	UnlockHTTP(httptest.NewRecorder(), mux.SetURLVars(httptest.NewRequest("GET", "/", nil), map[string]string{"id": "stuck"}))
	select {
	case <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("the waiting caller did not get the lock")
	}
	if IsEmpty() {
		t.Fatal("IsEmpty while a lock is held")
	}
	Unlock("stuck")
	Unlock("stuck") // one too many must do nothing
	if !IsEmpty() {
		t.Fatal("lock left")
	}
}
