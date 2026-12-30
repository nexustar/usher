package web

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func postKeyed(ctx context.Context, h http.Handler, path, key string) *httptest.ResponseRecorder {
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader("hi"))
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// Resends of a POST whose client went away join the running one.
func TestIdempotencyResendsRunOnce(t *testing.T) {
	var runs atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	h := new(idempotency).middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := runs.Add(1)
		body, _ := io.ReadAll(r.Body)
		close(started)
		<-release
		if r.Context().Err() != nil {
			t.Error("the dropped client canceled the handler")
		}
		w.Header().Set("Location", "/x")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, "%s %d", body, n)
	}))

	ctx, drop := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	wg.Go(func() { postKeyed(ctx, h, "/a", "k") })
	<-started
	drop()
	check := func() {
		w := postKeyed(t.Context(), h, "/a", "k")
		if w.Code != http.StatusCreated || w.Body.String() != "hi 1" || w.Header().Get("Location") != "/x" {
			t.Errorf("resend = %d %q %v", w.Code, w.Body, w.Header())
		}
	}
	for range 5 {
		wg.Go(check)
	}
	time.Sleep(10 * time.Millisecond) // let the resends overlap the first
	close(release)
	wg.Wait()
	check() // and one arriving after it finished
	if n := runs.Load(); n != 1 {
		t.Errorf("ran %d times", n)
	}
}

func TestIdempotencyRunsAgain(t *testing.T) {
	runs, status := 0, http.StatusCreated
	h := new(idempotency).middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		runs++
		w.WriteHeader(status)
	}))
	for _, c := range []struct {
		name, path, key string
		status, runs    int
	}{
		{"no key", "/a", "", 201, 1},
		{"no key again", "/a", "", 201, 2},
		{"failure", "/a", "k", 400, 3},
		{"retry after failure", "/a", "k", 201, 4},
		{"other path", "/b", "k", 201, 5},
		{"other key", "/a", "k2", 201, 6},
		{"resend", "/a", "k2", 201, 6},
	} {
		status = c.status
		if w := postKeyed(t.Context(), h, c.path, c.key); w.Code != c.status || runs != c.runs {
			t.Errorf("%s: status %d after %d runs, want %d after %d", c.name, w.Code, runs, c.status, c.runs)
		}
	}
}
