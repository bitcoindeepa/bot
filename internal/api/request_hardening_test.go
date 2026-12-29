package api

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	log "github.com/sirupsen/logrus"
)

// Trace logs show the request line and headers but never keys, signatures or
// the body.
func TestDumpRedactsSecretsAndSkipsBody(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/api/v1/send", strings.NewReader(`{"secret":"body-secret"}`))
	r.Header.Set("Authorization", "Bearer adminkey-secret")
	r.Header.Set("X-Api-Key", "apikey-secret")
	r.Header.Set("X-Signature", "sig-secret")
	r.Header.Set("X-Callback-Token", "token-secret")
	r.Header.Set("X-Request-Id", "visible")
	out := dump(r)
	for _, secret := range []string{"adminkey-secret", "apikey-secret", "sig-secret", "token-secret", "body-secret"} {
		if strings.Contains(out, secret) {
			t.Errorf("dump contains %q:\n%s", secret, out)
		}
	}
	if !strings.Contains(out, "visible") || !strings.Contains(out, "/api/v1/send") {
		t.Errorf("dump lost the harmless parts:\n%s", out)
	}
	// The handler still gets the whole body.
	if b, _ := io.ReadAll(r.Body); string(b) != `{"secret":"body-secret"}` {
		t.Errorf("body consumed by dump: %q", b)
	}
}

// Without trace logging the middleware doesn't touch the request at all.
func TestLoggingMiddlewareSkipsDumpBelowTrace(t *testing.T) {
	saved := log.GetLevel()
	defer log.SetLevel(saved)
	log.SetLevel(log.InfoLevel)
	var buf bytes.Buffer
	savedOut := log.StandardLogger().Out
	log.SetOutput(&buf)
	defer log.SetOutput(savedOut)
	r := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader("payload"))
	r.Header.Set("Authorization", "Bearer k")
	var got string
	LoggingMiddleware("API", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = string(b)
	})(httptest.NewRecorder(), r)
	if got != "payload" || buf.Len() != 0 {
		t.Fatalf("body %q, logged %q", got, buf.String())
	}
}

// No request body larger than MaxRequestBodyBytes reaches a handler.
func TestServerCapsRequestBody(t *testing.T) {
	s := NewServer("127.0.0.1:0")
	var readErr error
	var n int
	s.AppendRoute("/echo", func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		n, readErr = len(b), err
	}, http.MethodPost)
	big := httptest.NewRequest(http.MethodPost, "/echo", bytes.NewReader(make([]byte, MaxRequestBodyBytes+1)))
	s.ServeHTTP(httptest.NewRecorder(), big)
	if readErr == nil || n > MaxRequestBodyBytes {
		t.Fatalf("read %d bytes, err %v", n, readErr)
	}
	ok := httptest.NewRequest(http.MethodPost, "/echo", bytes.NewReader(make([]byte, 1000)))
	s.ServeHTTP(httptest.NewRecorder(), ok)
	if readErr != nil || n != 1000 {
		t.Fatalf("small body: %d, %v", n, readErr)
	}
}
