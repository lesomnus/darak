package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHealthcheck(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			w.WriteHeader(http.StatusOK)
		case "/redirect":
			http.Redirect(w, r, "/down", http.StatusFound)
		default:
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		}
	})
	for _, s := range []*httptest.Server{httptest.NewServer(h), httptest.NewTLSServer(h)} {
		for _, path := range []string{"/", "/redirect", "/down"} {
			if err := healthcheck(s.URL + path); (err != nil) != (path == "/down") {
				t.Errorf("%s%s: %v", s.URL, path, err)
			}
		}
		s.Close()
		if healthcheck(s.URL) == nil {
			t.Error("closed server returned success")
		}
	}
}

func TestHealthcheckIncompleteResponse(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "10")
		_, _ = w.Write([]byte("short"))
	}))
	defer s.Close()
	if err := healthcheck(s.URL); err == nil {
		t.Fatal("incomplete HTTP response passed the health check")
	}
}
