/*
Copyright 2026 The Knative Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package handler

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
)

// The regression in #16656 is a response-writer lifetime violation, not just
// a late Header() call. Cached and fresh maps must both remain safe until the
// synchronous handler completes and HTTP/2 is allowed to finalize its response.
func TestTimeoutCachedHeaders(t *testing.T) {
	for _, cached := range []bool{false, true} {
		t.Run(map[bool]string{false: "fresh", true: "cached"}[cached], func(t *testing.T) {
			h := NewTimeoutHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				header := w.Header()
				<-r.Context().Done()
				if !cached {
					header = w.Header()
				}
				for range 1000 {
					header.Set("X-Late", "value")
					header.Del("X-Late")
				}
				if _, err := w.Write([]byte("late")); !errors.Is(err, http.ErrHandlerTimeout) {
					t.Errorf("late write error=%v", err)
				}
			}), "timeout", StaticTimeoutFunc(20*time.Millisecond, 0, 0), zap.NewNop().Sugar())
			server := httptest.NewUnstartedServer(h)
			server.EnableHTTP2 = true
			server.StartTLS()
			defer server.Close()
			res, err := server.Client().Get(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			body, err := io.ReadAll(res.Body)
			if err != nil {
				t.Fatal(err)
			}
			if res.StatusCode != http.StatusGatewayTimeout || string(body) != "timeout" {
				t.Fatalf("status=%d body=%q", res.StatusCode, body)
			}
		})
	}
}

// Error responses must be bounded without extending an inherited deadline.
// This writer blocks until the watchdog expires its write deadline; every
// deadline set by the wrapper must be immediate, never a future grace deadline.
type blockedTimeoutWriter struct {
	*httptest.ResponseRecorder
	release chan struct{}
	once    sync.Once
	future  bool
	mu      sync.Mutex
}

func (w *blockedTimeoutWriter) SetReadDeadline(time.Time) error { return nil }
func (w *blockedTimeoutWriter) SetWriteDeadline(d time.Time) error {
	w.mu.Lock()
	w.future = w.future || d.After(time.Now())
	w.mu.Unlock()
	w.once.Do(func() { close(w.release) })
	return nil
}

func (w *blockedTimeoutWriter) Write(p []byte) (int, error) {
	<-w.release
	return 0, os.ErrDeadlineExceeded
}
func (w *blockedTimeoutWriter) WriteString(s string) (int, error) { return w.Write([]byte(s)) }
func (w *blockedTimeoutWriter) FlushError() error                 { return os.ErrDeadlineExceeded }
func TestTimeoutErrorWriteGrace(t *testing.T) {
	w := &blockedTimeoutWriter{ResponseRecorder: httptest.NewRecorder(), release: make(chan struct{})}
	h := NewTimeoutHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }), "timeout", StaticTimeoutFunc(10*time.Millisecond, 0, 0), zap.NewNop().Sugar())
	start := time.Now()
	func() {
		defer func() {
			p := recover()
			panicErr, ok := p.(error)
			if !ok || !errors.Is(panicErr, http.ErrAbortHandler) {
				t.Errorf("panic=%v", p)
			}
		}()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	}()
	if time.Since(start) > time.Second {
		t.Fatal("error write was not bounded")
	}
	w.mu.Lock()
	future := w.future
	w.mu.Unlock()
	if future {
		t.Fatal("error grace extended the write deadline")
	}
}

// Custom upgraded handlers can use the returned buffered reader rather than
// net.Conn. Incoming activity through that reader must reset idle too.
func TestTimeoutBufferedTunnelActivity(t *testing.T) {
	conn, peer := net.Pipe()
	defer conn.Close()
	defer peer.Close()
	w := &bufferedHijacker{httptest.NewRecorder(), conn, bufio.NewReadWriter(bufio.NewReader(conn), bufio.NewWriter(conn))}
	ready, done := make(chan struct{}), make(chan struct{})
	h := NewTimeoutHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			close(ready)
			return
		}
		defer c.Close()
		close(ready)
		p := make([]byte, 1)
		for {
			if _, err := rw.Reader.Read(p); err != nil {
				return
			}
		}
	}), "timeout", StaticTimeoutFunc(2*time.Second, 50*time.Millisecond, 100*time.Millisecond), zap.NewNop().Sugar())
	go func() { defer close(done); h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil)) }()
	<-ready
	for i := range 10 {
		peer.SetWriteDeadline(time.Now().Add(time.Second))
		if _, err := peer.Write([]byte("x")); err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
		time.Sleep(25 * time.Millisecond)
	}
	select {
	case <-done:
		t.Fatal("buffered incoming traffic did not reset idle")
	default:
	}
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("silent buffered tunnel did not time out")
	}
}

// A late application status must not bypass the cancellation guard. Only the
// explicit proxy timeout response is permitted, and it cannot be emitted twice.
func TestTimeoutExplicitErrorResponse(t *testing.T) {
	recorder := httptest.NewRecorder()
	h := NewTimeoutHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
		w.WriteHeader(http.StatusGatewayTimeout)
		if _, err := w.Write([]byte("unexpected")); !errors.Is(err, http.ErrHandlerTimeout) {
			t.Errorf("late write=%v", err)
		}
		if !WriteTimeoutResponse(w, r, "expected") {
			t.Error("explicit timeout response rejected")
		}
		if WriteTimeoutResponse(w, r, "duplicate") {
			t.Error("duplicate timeout response accepted")
		}
	}), "fallback", StaticTimeoutFunc(10*time.Millisecond, 0, 0), zap.NewNop().Sugar())
	h.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/", nil))
	if recorder.Code != 504 || recorder.Body.String() != "expected\n" {
		t.Fatalf("status=%d body=%q", recorder.Code, recorder.Body.String())
	}
}

// Cancellation inherited from another owner is not our timeout. Preserve the
// inner handler's error classification instead of silently discarding its reply.
func TestTimeoutInheritedCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	h := NewTimeoutHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
		if IsRequestTimeout(r.Context()) {
			t.Error("inherited deadline classified as our timeout")
		}
		http.Error(w, "upstream deadline", http.StatusBadGateway)
	}), "timeout", StaticTimeoutFunc(time.Second, 0, 0), zap.NewNop().Sugar())
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx))
	if rr.Code != 502 {
		t.Fatalf("status=%d", rr.Code)
	}
}

func TestTimeoutDisabled(t *testing.T) {
	h := NewTimeoutHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) }), "timeout", StaticTimeoutFunc(0, 0, 0), zap.NewNop().Sugar())
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/", nil))
	if rr.Code != 200 || rr.Body.String() != "ok" {
		t.Fatalf("status=%d body=%q", rr.Code, rr.Body.String())
	}
}
