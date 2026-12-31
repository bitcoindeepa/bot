package dca

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// The DCA backend gets the shared secret, so it can refuse anyone else.
func TestResetRetryCountsSendsSecret(t *testing.T) {
	var got, path, method string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, path, method = r.Header.Get("X-Callback-Secret"), r.URL.Path, r.Method
	}))
	defer srv.Close()
	resetRetryCounts(srv.URL, "s3cret")
	if got != "s3cret" || path != "/transaction/reset-retry-counts" || method != http.MethodPost {
		t.Fatalf("secret %q path %q method %q", got, path, method)
	}
	resetRetryCounts(srv.URL, "")
	if got != "" {
		t.Fatalf("header sent without a secret: %q", got)
	}
}
