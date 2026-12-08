package api

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LightningTipBot/LightningTipBot/internal/lnbits"
	"github.com/LightningTipBot/LightningTipBot/internal/telegram"
	"github.com/eko/gocache/store"
	gocache "github.com/patrickmn/go-cache"
)

func TestKeyedLockSerializesPerKey(t *testing.T) {
	k := newKeyedLock()
	var inside, maxInside atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			unlock := k.lock("a")
			n := inside.Add(1)
			for {
				m := maxInside.Load()
				if n <= m || maxInside.CompareAndSwap(m, n) {
					break
				}
			}
			time.Sleep(time.Millisecond)
			inside.Add(-1)
			unlock()
		}()
	}
	// Another key is never blocked by "a".
	done := make(chan struct{})
	go func() { k.lock("b")(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("key b waited for key a")
	}
	wg.Wait()
	if maxInside.Load() != 1 {
		t.Fatalf("%d holders of one key at once", maxInside.Load())
	}
	if len(k.m) != 0 {
		t.Fatalf("%d entries left after everyone unlocked", len(k.m))
	}
}

// Opening an existing app wallet, however often and however concurrently,
// takes nothing from the new-wallet budget; nor does it touch /init's.
func TestCreateWalletExistingUsesNoBudget(t *testing.T) {
	withP2PConfig(t)
	p := accountService(t)
	p.newAppWallets = newRateLimiter(1, time.Minute)
	p.newWallets = newRateLimiter(1, time.Minute)
	lnb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"id":"w-app","name":"app","balance":0}`))
	}))
	t.Cleanup(lnb.Close)
	p.Bot.Client = lnbits.NewClient("k", "", lnb.URL)
	p.Bot.Cache = telegram.Cache{GoCacheStore: store.NewGoCache(gocache.New(time.Minute, time.Minute), nil)}
	id := "0b6f2a9e-4c1d-4e8a-9f3b-2d7c5e1a8b40"
	app := &lnbits.User{Name: id, ID: "lnb-app", AccountID: id, Initialized: true, Wallet: &lnbits.Wallet{ID: "w-app", Adminkey: "adm"}}
	if err := p.Bot.DB.Users.Create(app).Error; err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	codes := make([]int, 10)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rec := httptest.NewRecorder()
			p.CreateWallet(rec, p2pRequestV2(http.MethodPost, "/api/v1/wallet", "", id, testServiceKey))
			codes[i] = rec.Code
		}(i)
	}
	wg.Wait()
	for i, c := range codes {
		if c != http.StatusOK {
			t.Fatalf("call %d: %d", i, c)
		}
	}
	if !p.newAppWallets.allow("all", time.Now()) || !p.newWallets.allow("all", time.Now()) {
		t.Fatal("opening an existing wallet used the new-wallet budget")
	}
}
