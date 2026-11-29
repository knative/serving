/*
Copyright 2020 The Knative Authors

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
	"bytes"
	"context"
	"go.uber.org/zap"
	"io"
	clocktest "k8s.io/utils/clock/testing"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestTimeoutSynchronousFakeClock(t *testing.T) {
	for _, kind := range []string{"total", "start", "idle"} {
		t.Run(kind, func(t *testing.T) {
			c := clocktest.NewFakeClock(time.Now())
			tf := StaticTimeoutFunc(10*time.Second, 0, 0)
			if kind == "start" {
				tf = StaticTimeoutFunc(time.Minute, 10*time.Second, 0)
			}
			if kind == "idle" {
				tf = StaticTimeoutFunc(time.Minute, 0, 10*time.Second)
			}
			ready, done := make(chan struct{}), make(chan struct{})
			h := timeoutTestHandlerWithClock(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { close(ready); <-r.Context().Done() }), "timeout", tf, zap.NewNop().Sugar(), c)
			rr := &deadlineRecorder{httptest.NewRecorder()}
			go func() { defer close(done); h.ServeHTTP(rr, httptest.NewRequest("GET", "/", nil)) }()
			<-ready
			until := time.Now().Add(time.Second)
			for !c.HasWaiters() {
				if time.Now().After(until) {
					t.Fatal("watchdog did not start")
				}
				runtime.Gosched()
			}
			c.Step(10 * time.Second)
			until = time.Now().Add(time.Second)
			for {
				select {
				case <-done:
					goto expired
				default:
				}
				if time.Now().After(until) {
					t.Fatal("fake-clock timeout did not fire")
				}
				// FakeClock needs Step(0) to deliver a timer reset to zero
				// concurrently with the initial Step. No further time elapses.
				c.Step(0)
				runtime.Gosched()
			}
		expired:
			if rr.Code != 504 {
				t.Fatalf("status=%d", rr.Code)
			}
			if c.HasWaiters() {
				t.Fatal("watchdog left a fake timer behind")
			}
		})
	}
}

type inheritedWriter struct {
	*httptest.ResponseRecorder
	calls atomic.Int32
}

func (w *inheritedWriter) SetReadDeadline(time.Time) error  { w.calls.Add(1); return nil }
func (w *inheritedWriter) SetWriteDeadline(time.Time) error { w.calls.Add(1); return nil }
func TestTimeoutSynchronousRequiresCooperativeHandler(t *testing.T) {
	cancelled, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	h := NewTimeoutHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
		close(cancelled)
		<-release // Simulate an extension blocked in non-cancellable work.
	}), "timeout", StaticTimeoutFunc(10*time.Millisecond, 0, 0), zap.NewNop().Sugar())
	go func() {
		defer close(done)
		h.ServeHTTP(&deadlineRecorder{httptest.NewRecorder()}, httptest.NewRequest("GET", "/", nil))
	}()
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		close(release)
		t.Fatal("context was not cancelled")
	}
	select {
	case <-done:
		close(release)
		t.Fatal("handler was abandoned")
	default:
	}
	close(release)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("released handler did not return")
	}
}

func TestTimeoutSynchronousLeavesInheritedDeadlines(t *testing.T) {
	w := &inheritedWriter{ResponseRecorder: httptest.NewRecorder()}
	h := NewTimeoutHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) }), "timeout", StaticTimeoutFunc(time.Minute, 0, 0), zap.NewNop().Sugar())
	h.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	if n := w.calls.Load(); n != 0 {
		t.Fatalf("normal request overwrote inherited deadlines %d times", n)
	}
}

type bufferedHijacker struct {
	*httptest.ResponseRecorder
	conn net.Conn
	rw   *bufio.ReadWriter
}

func (w *bufferedHijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) { return w.conn, w.rw, nil }
func TestTimeoutSynchronousPreservesHijackBuffers(t *testing.T) {
	conn, peer := net.Pipe()
	defer conn.Close()
	defer peer.Close()
	var output bytes.Buffer
	rw := bufio.NewReadWriter(bufio.NewReader(strings.NewReader("buffered-input")), bufio.NewWriter(&output))
	rw.Writer.WriteString("pending-output")
	w := &bufferedHijacker{httptest.NewRecorder(), conn, rw}
	h := NewTimeoutHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, got, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		// Buffer identity may change to instrument ongoing I/O, but neither
		// prefetched input nor pending output may be discarded.
		input, err := io.ReadAll(got.Reader)
		if err != nil || string(input) != "buffered-input" {
			t.Fatalf("input=%q err=%v", input, err)
		}
		if err = got.Writer.Flush(); err != nil {
			t.Fatal(err)
		}
		if output.String() != "pending-output" {
			t.Fatalf("pending output=%q", output.String())
		}
	}), "timeout", StaticTimeoutFunc(time.Minute, 0, 0), zap.NewNop().Sugar())
	h.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
}

func TestTimeoutSynchronousHTTP2Reuse(t *testing.T) {
	f, done := timeoutTestFrontend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			<-r.Context().Done()
			return
		}
		w.Write([]byte("ok"))
	}), StaticTimeoutFunc(50*time.Millisecond, 0, 0), true)
	var previous net.Conn
	for _, path := range []string{"/slow", "/fast", "/fast"} {
		var connection net.Conn
		req, _ := http.NewRequest("GET", f.URL+path, nil)
		req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{GotConn: func(i httptrace.GotConnInfo) { connection = i.Conn }}))
		res, err := f.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		waitTimeoutTestDone(t, done)
		want := 200
		if path == "/slow" {
			want = 504
		}
		if res.StatusCode != want {
			t.Fatalf("status=%d", res.StatusCode)
		}
		if previous != nil && previous != connection {
			t.Fatal("timeout caused HTTP/2 connection replacement")
		}
		previous = connection
		t.Logf("path=%s status=%d body=%q", path, res.StatusCode, body)
	}
}

func TestTimeoutSynchronousHTTP2Disconnect(t *testing.T) {
	for _, mode := range []string{"headers", "stream"} {
		t.Run(mode, func(t *testing.T) {
			backendReady := make(chan struct{})
			f, done := timeoutTestFrontend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/fast" {
					w.Write([]byte("ok"))
					return
				}
				close(backendReady)
				if mode == "stream" {
					w.Write([]byte("first"))
					w.(http.Flusher).Flush()
				}
				<-r.Context().Done()
			}), StaticTimeoutFunc(5*time.Second, 0, 0), true)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			req, _ := http.NewRequestWithContext(ctx, "GET", f.URL, nil)
			result := make(chan error, 1)
			headers := make(chan struct{})
			go func() {
				res, err := f.Client().Do(req)
				close(headers)
				if res != nil {
					_, err = io.ReadAll(res.Body)
					res.Body.Close()
				}
				result <- err
			}()
			<-backendReady
			if mode == "stream" {
				select {
				case <-headers:
				case <-time.After(time.Second):
					t.Fatal("stream headers not received")
				}
			}
			cancel()
			select {
			case err := <-result:
				t.Logf("disconnect error=%v", err)
			case <-time.After(time.Second):
				t.Fatal("client did not unblock")
			}
			waitTimeoutTestDone(t, done)
			var reused bool
			fast, _ := http.NewRequest("GET", f.URL+"/fast", nil)
			fast = fast.WithContext(httptrace.WithClientTrace(fast.Context(), &httptrace.ClientTrace{GotConn: func(i httptrace.GotConnInfo) { reused = i.Reused }}))
			res, err := f.Client().Do(fast)
			if err != nil {
				t.Fatal(err)
			}
			io.ReadAll(res.Body)
			res.Body.Close()
			waitTimeoutTestDone(t, done)
			if res.StatusCode != 200 || !reused {
				t.Fatalf("after disconnect status=%d reused=%v", res.StatusCode, reused)
			}
		})
	}
}
