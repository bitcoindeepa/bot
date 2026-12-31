package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/LightningTipBot/LightningTipBot/internal/api/admin"
)

// The admin API refuses requests without the token, and state-changing routes
// refuse GET even with it: a fetched URL or a link can't ban anyone.
func TestAdminServerNeedsTokenAndPOST(t *testing.T) {
	token := strings.Repeat("a", 64)
	s := newAdminServer("127.0.0.1:0", token, admin.New(nil))
	do := func(method, path, auth string) int {
		r := httptest.NewRequest(method, path, nil)
		if auth != "" {
			r.Header.Set("Authorization", "Bearer "+auth)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w.Code
	}
	for _, path := range []string{"/admin/ban/123", "/admin/unban/123", "/admin/dalle/enable", "/admin/dalle/disable", "/mutex/unlock/123"} {
		if c := do(http.MethodGet, path, ""); c != http.StatusUnauthorized {
			t.Errorf("GET %s without token: %d", path, c)
		}
		if c := do(http.MethodPost, path, ""); c != http.StatusUnauthorized {
			t.Errorf("POST %s without token: %d", path, c)
		}
		if c := do(http.MethodPost, path, "wrong"); c != http.StatusUnauthorized {
			t.Errorf("POST %s with a wrong token: %d", path, c)
		}
		if c := do(http.MethodGet, path, token); c != http.StatusMethodNotAllowed {
			t.Errorf("GET %s with token: %d, want 405", path, c)
		}
	}
	if c := do(http.MethodGet, "/mutex", token); c != http.StatusOK {
		t.Errorf("GET /mutex with token: %d", c)
	}
	if c := do(http.MethodPost, "/mutex/unlock/nothing-held", token); c != http.StatusNotFound {
		t.Errorf("POST /mutex/unlock with token: %d", c)
	}
}
