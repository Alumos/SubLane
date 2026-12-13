package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestClaudeHelloEndpointMatchesAnthropicContract(t *testing.T) {
	handler := New(Options{})

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		req := httptest.NewRequest(method, "/api/hello", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s /api/hello status=%d", method, rec.Code)
		}
		if got := rec.Header().Get("Content-Type"); got != "application/json" {
			t.Fatalf("%s Content-Type=%q", method, got)
		}
		if got := rec.Header().Get("Content-Length"); got != "20" {
			t.Fatalf("%s Content-Length=%q", method, got)
		}
		if got := rec.Header().Get("X-Robots-Tag"); got != "none" {
			t.Fatalf("%s X-Robots-Tag=%q", method, got)
		}
		if method == http.MethodGet && rec.Body.String() != `{"message": "hello"}` {
			t.Fatalf("GET /api/hello body=%q", rec.Body.String())
		}
		if method == http.MethodHead && rec.Body.Len() != 0 {
			t.Fatalf("HEAD /api/hello unexpected body=%q", rec.Body.String())
		}
	}
}
