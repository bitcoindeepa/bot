package thirdparty

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A slow price source never holds up an answer, and is asked once for everybody.
func TestDisplayPriceDoesNotWait(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	d := &displayPrice{fetch: func() (float64, float64, error) {
		calls.Add(1)
		<-release
		return 0.15, 0.0005, nil
	}}
	start := time.Now()
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, ok := d.get(); ok {
				t.Error("a price before one was fetched")
			}
		}()
	}
	wg.Wait()
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("waited %s", took)
	}
	close(release)
	for i := 0; i < 100; i++ {
		if p, ok := d.get(); ok && p == 0.15 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if p, ok := d.get(); !ok || p != 0.15 || calls.Load() != 1 {
		t.Fatalf("%v %v after %d calls", p, ok, calls.Load())
	}
}

func TestDisplayPriceKeepsTheLastOne(t *testing.T) {
	var calls atomic.Int32
	d := &displayPrice{lkrPerSat: 0.2, at: time.Now().Add(-20 * time.Minute), fetch: func() (float64, float64, error) {
		calls.Add(1)
		return 0, 0, errors.New("down")
	}}
	for i := 0; i < 5; i++ {
		if p, ok := d.get(); !ok || p != 0.2 {
			t.Fatalf("%v %v", p, ok)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if calls.Load() != 1 {
		t.Fatalf("a failed source was asked %d times", calls.Load())
	}
	d.mu.Lock()
	d.at = time.Now().Add(-2 * time.Hour)
	d.mu.Unlock()
	if _, ok := d.get(); ok {
		t.Fatal("a 2 hour old price is shown")
	}
}
