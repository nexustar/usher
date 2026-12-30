package web

import (
	"bytes"
	"context"
	"io"
	"maps"
	"net/http"
	"sync"
	"time"

	"github.com/nexustar/usher/pkg/api"
)

// idempotencyTTL is how long an answer stays available to a resend.
const idempotencyTTL = 10 * time.Minute

// idempotency runs a POST once per Idempotency-Key and gives every resend the
// first one's answer. A browser may resend a POST by itself when its connection
// drops, and creating a session takes seconds, so resends overlap the original.
type idempotency struct {
	mu      sync.Mutex
	answers map[string]*answer
}

// answer is an http.ResponseWriter holding the response; done closes once it
// is complete.
type answer struct {
	done    chan struct{}
	expires time.Time // zero while running
	header  http.Header
	status  int
	body    bytes.Buffer
}

func (a *answer) Header() http.Header { return a.header }

func (a *answer) WriteHeader(status int) {
	if a.status == 0 {
		a.status = status
	}
}

func (a *answer) Write(b []byte) (int, error) {
	a.WriteHeader(http.StatusOK)
	return a.body.Write(b)
}

func (i *idempotency) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("Idempotency-Key")
		if r.Method != http.MethodPost || key == "" {
			next.ServeHTTP(w, r)
			return
		}
		if len(key) > 128 {
			api.WriteError(w, http.StatusBadRequest, "invalid Idempotency-Key")
			return
		}
		// Read first: a body cut off by the drop must not become the answer.
		body, err := io.ReadAll(r.Body)
		if err != nil {
			api.WriteError(w, http.StatusBadRequest, "invalid body: "+err.Error())
			return
		}
		key = r.URL.Path + " " + key
		a, first := i.claim(key)
		if first {
			// The client going away must not cut short what a resend will get.
			req := r.Clone(context.WithoutCancel(r.Context()))
			req.Body = io.NopCloser(bytes.NewReader(body))
			i.run(key, a, next, req)
		}
		select {
		case <-a.done:
		case <-r.Context().Done():
			return
		}
		maps.Copy(w.Header(), a.header)
		w.WriteHeader(a.status)
		_, _ = w.Write(a.body.Bytes())
	})
}

// claim returns key's answer, and whether the caller is the one to produce it.
func (i *idempotency) claim(key string) (*answer, bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	now := time.Now()
	maps.DeleteFunc(i.answers, func(_ string, a *answer) bool {
		return !a.expires.IsZero() && now.After(a.expires)
	})
	if a := i.answers[key]; a != nil {
		return a, false
	}
	a := &answer{done: make(chan struct{}), header: http.Header{}}
	if i.answers == nil {
		i.answers = map[string]*answer{}
	}
	i.answers[key] = a
	return a, true
}

func (i *idempotency) run(key string, a *answer, next http.Handler, r *http.Request) {
	finished := false
	defer func() {
		if !finished { // panicking: net/http logs it, waiters still need an answer
			a.status = http.StatusInternalServerError
		} else if a.status == 0 {
			a.status = http.StatusOK
		}
		i.mu.Lock()
		if a.status >= 400 {
			delete(i.answers, key) // nothing happened; a retry may succeed
		} else {
			a.expires = time.Now().Add(idempotencyTTL)
		}
		i.mu.Unlock()
		close(a.done)
	}()
	next.ServeHTTP(a, r)
	finished = true
}
