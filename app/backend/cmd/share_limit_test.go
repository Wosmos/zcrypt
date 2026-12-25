package cmd

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/zcrypt/zcrypt/config"
)

func TestShareChunkDownloadsGetTheirOwnLargerLimit(t *testing.T) {
	s := &Server{
		cfg:               &config.Config{},
		shareLimiter:      newRateLimiter(30, time.Minute),
		shareChunkLimiter: newRateLimiter(600, time.Minute),
	}
	ok := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }
	serve := func(h http.HandlerFunc) int {
		r := httptest.NewRequest(http.MethodGet, "/api/share/t/chunks/0", nil)
		r.RemoteAddr = "203.0.113.7:1234"
		w := httptest.NewRecorder()
		h(w, r)
		return w.Code
	}

	chunks := s.ShareChunkRateLimitMiddleware(ok)
	for i := 0; i < 200; i++ {
		if code := serve(chunks); code != http.StatusOK {
			t.Fatalf("chunk %d of a large shared file got %d", i, code)
		}
	}
	info := s.ShareRateLimitMiddleware(ok)
	for i := 0; i < 30; i++ {
		serve(info)
	}
	if code := serve(info); code != http.StatusTooManyRequests {
		t.Fatalf("link info past its limit got %d, want 429", code)
	}
	if code := serve(chunks); code != http.StatusOK {
		t.Fatalf("chunks share the link-info budget: got %d", code)
	}
}

func TestOneLinkIsLimitedAcrossAllVisitors(t *testing.T) {
	s := &Server{
		cfg:          &config.Config{},
		shareLimiter: newRateLimiter(30, time.Minute),
		linkLimits:   newLinkLimiters(),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/share/{token}", s.LinkFloodMiddleware(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	open := func(token string, visitor int) int {
		r := httptest.NewRequest(http.MethodGet, "/api/share/"+token, nil)
		r.RemoteAddr = fmt.Sprintf("203.0.113.%d:1234", visitor)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w.Code
	}

	for i := 0; i < linkFloodLimit; i++ {
		if code := open("busy", i); code != http.StatusOK {
			t.Fatalf("open %d got %d, want 200", i+1, code)
		}
	}
	if code := open("busy", 200); code != http.StatusTooManyRequests {
		t.Fatalf("a new visitor past the link's limit got %d, want 429", code)
	}
	if code := open("quiet", 200); code != http.StatusOK {
		t.Fatalf("another link got %d, want 200", code)
	}
}
