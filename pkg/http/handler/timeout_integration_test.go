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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	health "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	pkgnet "knative.dev/pkg/network"
)

func timeoutTestFrontend(t *testing.T, backend http.Handler, tf TimeoutFunc, h2 bool) (*httptest.Server, <-chan struct{}) {
	t.Helper()
	b := httptest.NewUnstartedServer(backend)
	b.Config = pkgnet.NewServer("", backend)
	b.Start()
	t.Cleanup(b.Close)
	done := make(chan struct{}, 1)
	h := NewTimeoutHandler(timeoutTestProxy(b.URL), "request timeout", tf, zap.NewNop().Sugar())
	f := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			select {
			case done <- struct{}{}:
			default:
			}
		}()
		h.ServeHTTP(w, r)
	}))
	f.EnableHTTP2 = h2
	if h2 {
		f.StartTLS()
	} else {
		f.Start()
	}
	t.Cleanup(f.Close)
	return f, done
}

func waitTimeoutTestDone(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not unwind")
	}
}

func TestTimeoutWriterLifetime(t *testing.T) {
	for _, cached := range []bool{false, true} {
		t.Run(fmt.Sprintf("cached=%v", cached), func(t *testing.T) {
			cancelled, release, innerDone, outerDone := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			h := NewTimeoutHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(innerDone)
				header := w.Header()
				<-r.Context().Done()
				close(cancelled)
				<-release
				if !cached {
					header = w.Header()
				}
				for range 1000 {
					header.Set("X-Late", "value")
					header.Del("X-Late")
				}
				if _, err := w.Write([]byte("late")); !errors.Is(err, http.ErrHandlerTimeout) {
					t.Errorf("late write=%v", err)
				}
			}), "timeout", StaticTimeoutFunc(20*time.Millisecond, 0, 0), zap.NewNop().Sugar())
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(outerDone)
				h.ServeHTTP(w, r)
			}))
			server.EnableHTTP2 = true
			server.StartTLS()
			defer server.Close()
			defer unblock()
			result := make(chan error, 1)
			go func() {
				res, err := server.Client().Get(server.URL)
				if err == nil {
					defer res.Body.Close()
					body, readErr := io.ReadAll(res.Body)
					if readErr != nil {
						err = readErr
					} else if res.StatusCode != http.StatusGatewayTimeout || string(body) != "timeout" {
						err = fmt.Errorf("status=%d body=%q", res.StatusCode, body)
					}
				}
				result <- err
			}()
			waitTimeoutTestDone(t, cancelled)
			select {
			case <-outerDone:
				t.Fatal("inner handler was abandoned")
			default:
			}
			unblock()
			waitTimeoutTestDone(t, outerDone)
			select {
			case <-innerDone:
			default:
				t.Fatal("outer returned before inner")
			}
			select {
			case err := <-result:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("client did not finish")
			}
		})
	}
}

func TestTimeoutHTTPResponse(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		for _, mode := range []string{"before", "started", "trailers"} {
			t.Run(fmt.Sprintf("h2=%v/%s", h2, mode), func(t *testing.T) {
				front, done := timeoutTestFrontend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if mode == "trailers" {
						w.Header().Set("Trailer", "X-Final")
					}
					if mode != "before" {
						_, _ = io.WriteString(w, "first")
						w.(http.Flusher).Flush()
					}
					if mode == "trailers" {
						w.Header().Set("X-Final", "yes")
						return
					}
					<-r.Context().Done()
				}), StaticTimeoutFunc(100*time.Millisecond, 0, 0), h2)
				res, err := front.Client().Get(front.URL)
				if err != nil {
					t.Fatal(err)
				}
				defer res.Body.Close()
				body, err := io.ReadAll(res.Body)
				if err != nil {
					t.Fatalf("unreadable response: %v", err)
				}
				wantStatus, wantBody := 200, "firstrequest timeout"
				if mode == "before" {
					wantStatus, wantBody = 504, "request timeout\n"
				}
				if mode == "trailers" {
					wantBody = "first"
					if res.Trailer.Get("X-Final") != "yes" {
						t.Fatalf("trailers=%v", res.Trailer)
					}
				}
				if res.StatusCode != wantStatus || string(body) != wantBody {
					t.Fatalf("status=%d body=%q", res.StatusCode, body)
				}
				waitTimeoutTestDone(t, done)
			})
		}
	}
}

type timeoutDeadlineWriter struct {
	*httptest.ResponseRecorder
	calls   int
	release chan struct{}
	once    sync.Once
	future  bool
}

func (w *timeoutDeadlineWriter) SetReadDeadline(time.Time) error { w.calls++; return nil }
func (w *timeoutDeadlineWriter) SetWriteDeadline(d time.Time) error {
	w.calls++
	w.future = w.future || d.After(time.Now())
	if w.release != nil {
		w.once.Do(func() { close(w.release) })
	}
	return nil
}

func (w *timeoutDeadlineWriter) Write(p []byte) (int, error) {
	if w.release == nil {
		return w.ResponseRecorder.Write(p)
	}
	<-w.release
	return 0, os.ErrDeadlineExceeded
}
func (w *timeoutDeadlineWriter) WriteString(s string) (int, error) { return w.Write([]byte(s)) }
func (w *timeoutDeadlineWriter) FlushError() error {
	if w.release != nil {
		return os.ErrDeadlineExceeded
	}
	return nil
}

func TestTimeoutIOInterruption(t *testing.T) {
	t.Run("normal-deadlines", func(t *testing.T) {
		w := &timeoutDeadlineWriter{ResponseRecorder: httptest.NewRecorder()}
		NewTimeoutHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("ok")) }), "timeout", StaticTimeoutFunc(time.Minute, 0, 0), zap.NewNop().Sugar()).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
		if w.calls != 0 {
			t.Fatalf("normal request changed deadlines %d times", w.calls)
		}
	})
	t.Run("error-write", func(t *testing.T) {
		w := &timeoutDeadlineWriter{ResponseRecorder: httptest.NewRecorder(), release: make(chan struct{})}
		h := NewTimeoutHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }), "timeout", StaticTimeoutFunc(10*time.Millisecond, 0, 0), zap.NewNop().Sugar())
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer func() {
				if p, ok := recover().(error); !ok || !errors.Is(p, http.ErrAbortHandler) {
					t.Errorf("panic=%v", p)
				}
			}()
			h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
		}()
		waitTimeoutTestDone(t, done)
		if w.future {
			t.Fatal("timeout extended inherited deadline")
		}
	})
	for _, h2 := range []bool{false, true} {
		for _, mode := range []string{"upload", "download"} {
			t.Run(fmt.Sprintf("h2=%v/%s", h2, mode), func(t *testing.T) {
				front, done := timeoutTestFrontend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if mode == "upload" {
						_, _ = io.Copy(io.Discard, r.Body)
						return
					}
					for {
						if _, err := w.Write(make([]byte, 64*1024)); err != nil {
							return
						}
					}
				}), StaticTimeoutFunc(100*time.Millisecond, 0, 0), h2)
				var conn net.Conn
				if !h2 {
					var err error
					conn, err = net.Dial("tcp", front.Listener.Addr().String())
					if err != nil {
						t.Fatal(err)
					}
					defer conn.Close()
					if mode == "upload" {
						_, _ = fmt.Fprint(conn, "POST / HTTP/1.1\r\nHost: test\r\nContent-Length: 1000000\r\n\r\n")
					} else {
						_, _ = fmt.Fprint(conn, "GET / HTTP/1.1\r\nHost: test\r\n\r\n")
					}
				} else {
					client := front.Client()
					client.Timeout = 2 * time.Second
					var res *http.Response
					if mode == "upload" {
						reader, writer := io.Pipe()
						defer reader.Close()
						defer writer.Close()
						req, _ := http.NewRequest(http.MethodPost, front.URL, reader)
						req.ContentLength = 1000000
						res, _ = client.Do(req)
					} else {
						var err error
						res, err = client.Get(front.URL)
						if err != nil {
							t.Fatal(err)
						}
					}
					if res != nil {
						defer res.Body.Close()
					}
				}
				// Do not consume downloads or finish uploads: timeout must release the owner.
				waitTimeoutTestDone(t, done)
			})
		}
	}
}

type bufferedHijacker struct {
	*httptest.ResponseRecorder
	conn net.Conn
	rw   *bufio.ReadWriter
}

func (w *bufferedHijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) { return w.conn, w.rw, nil }

type timeoutHealthServer struct {
	health.UnimplementedHealthServer
}

func (*timeoutHealthServer) Check(ctx context.Context, req *health.HealthCheckRequest) (*health.HealthCheckResponse, error) {
	_ = grpc.SetTrailer(ctx, metadata.Pairs("x-test-trailer", "preserved"))
	if req.Service == "committed" {
		if err := grpc.SendHeader(ctx, metadata.Pairs("x-test-header", "yes")); err != nil {
			return nil, err
		}
	}
	if req.Service != "" {
		<-ctx.Done()
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	return &health.HealthCheckResponse{Status: health.HealthCheckResponse_SERVING}, nil
}

func TestTimeoutProtocolCompatibility(t *testing.T) {
	t.Run("websocket-inbound-idle", func(t *testing.T) {
		received := make(chan struct{}, 1)
		upgrader := websocket.Upgrader{}
		front, done := timeoutTestFrontend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
				received <- struct{}{} // No outbound echo: inbound traffic alone must count.
			}
		}), StaticTimeoutFunc(2*time.Second, 60*time.Millisecond, 100*time.Millisecond), false)
		conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(front.URL, "http"), nil)
		if response != nil {
			defer response.Body.Close()
		}
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		for range 12 {
			_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
			if err := conn.WriteMessage(websocket.TextMessage, []byte("one-way")); err != nil {
				t.Fatal(err)
			}
			select {
			case <-received:
			case <-done:
				t.Fatal("inbound-only WebSocket timed out")
			case <-time.After(time.Second):
				t.Fatal("frame did not reach backend")
			}
			time.Sleep(30 * time.Millisecond)
		}
		select {
		case <-done:
		case <-time.After(500 * time.Millisecond):
			t.Fatal("silent WebSocket did not idle out")
		}
	})
	for _, buffered := range []bool{false, true} {
		t.Run(fmt.Sprintf("tunnel-inbound-idle/buffered=%v", buffered), func(t *testing.T) {
			conn, peer := net.Pipe()
			defer conn.Close()
			defer peer.Close()
			w := &bufferedHijacker{httptest.NewRecorder(), conn, bufio.NewReadWriter(bufio.NewReader(conn), bufio.NewWriter(conn))}
			h := NewTimeoutHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				c, rw, err := http.NewResponseController(w).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				defer c.Close()
				var reader io.Reader = c
				if buffered {
					reader = rw.Reader
				}
				_, _ = io.Copy(io.Discard, reader)
			}), "timeout", StaticTimeoutFunc(2*time.Second, 0, 100*time.Millisecond), zap.NewNop().Sugar())
			done := make(chan struct{})
			go func() { defer close(done); h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil)) }()
			for range 10 {
				_ = peer.SetWriteDeadline(time.Now().Add(time.Second))
				if _, err := peer.Write([]byte("x")); err != nil {
					t.Fatal(err)
				}
				time.Sleep(25 * time.Millisecond)
			}
			select {
			case <-done:
				t.Fatal("active inbound tunnel timed out")
			default:
			}
			select {
			case <-done:
			case <-time.After(500 * time.Millisecond):
				t.Fatal("silent tunnel did not idle out")
			}
		})
	}
	t.Run("hijack-buffers", func(t *testing.T) {
		conn, peer := net.Pipe()
		defer conn.Close()
		defer peer.Close()
		var output bytes.Buffer
		rw := bufio.NewReadWriter(bufio.NewReader(strings.NewReader("buffered-input")), bufio.NewWriter(&output))
		_, _ = rw.Writer.WriteString("pending-output")
		w := &bufferedHijacker{httptest.NewRecorder(), conn, rw}
		h := NewTimeoutHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, got, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			input, err := io.ReadAll(got.Reader)
			if err != nil || string(input) != "buffered-input" || output.String() != "pending-output" {
				t.Fatalf("input=%q output=%q error=%v", input, output.String(), err)
			}
		}), "timeout", StaticTimeoutFunc(time.Minute, 0, 0), zap.NewNop().Sugar())
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	})
	t.Run("hijack-timeout", func(t *testing.T) {
		conn, peer := net.Pipe()
		defer conn.Close()
		defer peer.Close()
		w := &bufferedHijacker{httptest.NewRecorder(), conn, bufio.NewReadWriter(bufio.NewReader(conn), bufio.NewWriter(conn))}
		h := NewTimeoutHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer c.Close()
			if _, err = c.Read(make([]byte, 1)); err == nil {
				t.Error("timed-out connection remained readable")
			}
		}), "timeout", StaticTimeoutFunc(20*time.Millisecond, 0, 0), zap.NewNop().Sugar())
		done := make(chan struct{})
		go func() { defer close(done); h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil)) }()
		waitTimeoutTestDone(t, done)
	})
	t.Run("grpc", func(t *testing.T) {
		backend := grpc.NewServer()
		health.RegisterHealthServer(backend, &timeoutHealthServer{})
		t.Cleanup(backend.Stop)
		front, _ := timeoutTestFrontend(t, backend, StaticTimeoutFunc(100*time.Millisecond, 0, 0), true)
		tlsConfig := front.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
		conn, err := grpc.NewClient(strings.TrimPrefix(front.URL, "https://"), grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig)))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		client := health.NewHealthClient(conn)
		for _, service := range []string{"", "stall", "", "committed", ""} {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			var trailers metadata.MD
			response, err := client.Check(ctx, &health.HealthCheckRequest{Service: service}, grpc.Trailer(&trailers))
			cancel()
			if service == "" {
				if err != nil || response.GetStatus() != health.HealthCheckResponse_SERVING || len(trailers.Get("x-test-trailer")) != 1 {
					t.Fatalf("success response=%v trailers=%v error=%v", response, trailers, err)
				}
			} else if code := status.Code(err); code != codes.Internal && (service != "stall" || code != codes.Unavailable) {
				t.Fatalf("%s: unexpected timeout status: %v", service, err)
			}
		}
	})
}

type watchdogErrorRecorder struct{ *deadlineRecorder }

func (w *watchdogErrorRecorder) SetReadDeadline(time.Time) error {
	return errors.New("deadline unsupported")
}

// Reuse coordination resources across every exit path, but never request state.
// Detached old writers may still receive a tunnel copy's final activity report;
// those reports must not enter a later request's pooled notification channel.
func TestTimeoutWatchdogLifecycle(t *testing.T) {
	marker := errors.New("handler panic")
	var previous *timeoutWriter
	var late sync.WaitGroup
	h := NewTimeoutHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		previous = w.(*timeoutWriter)
		switch r.URL.Path {
		case "/panic":
			panic(marker)
		case "/timeout":
			<-r.Context().Done()
			if !WriteTimeoutResponse(w, r, "timeout") {
				t.Error("timeout response rejected")
			}
		default:
			if IsRequestTimeout(r.Context()) {
				t.Error("reused cancellation state")
			}
			if _, err := w.Write([]byte("ok")); err != nil {
				t.Error(err)
			}
		}
	}), "timeout", StaticTimeoutFunc(20*time.Millisecond, 0, 0), zap.NewNop().Sugar()).(*timeoutHandler)
	defer late.Wait()
	for i := range 30 {
		path := []string{"/normal", "/timeout", "/panic"}[i%3]
		rr := &deadlineRecorder{httptest.NewRecorder()}
		var writer http.ResponseWriter = rr
		if path == "/timeout" {
			writer = &watchdogErrorRecorder{rr}
		}
		func() {
			defer func() {
				p := recover()
				if path == "/panic" {
					if err, ok := p.(error); !ok || !errors.Is(err, marker) {
						t.Errorf("panic=%v", p)
					}
				} else if p != nil {
					t.Errorf("unexpected panic=%v", p)
				}
			}()
			h.ServeHTTP(writer, httptest.NewRequest(http.MethodGet, path, nil))
		}()
		previous.mu.Lock()
		detached := previous.wake == nil
		previous.mu.Unlock()
		if !detached {
			t.Fatal("completed writer retains pooled notification channel")
		}
		if path == "/normal" && (rr.Code != 200 || rr.Body.String() != "ok") {
			t.Fatalf("normal status=%d body=%q", rr.Code, rr.Body.String())
		}
		if path == "/timeout" && rr.Code != 504 {
			t.Fatalf("timeout status=%d", rr.Code)
		}
		// sync.Pool can discard entries at GC, so correctness cannot depend on
		// receiving a particular object (or any object) back from Get.
		if cached := h.watchdogs.Get(); cached != nil {
			control := cached.(*timeoutWatchdog)
			if control.deadlineErr != nil {
				t.Error("request error retained in pooled watchdog")
			}
			select {
			case <-control.done:
				t.Error("stale completion in reused watchdog")
			default:
			}
			select {
			case <-control.wake:
				t.Error("stale activity in reused watchdog")
			default:
			}
			select {
			case <-control.timer.C():
				t.Error("stale timer tick in reused watchdog")
			default:
			}
			h.watchdogs.Put(control)
		}
		late.Add(1)
		go func(old *timeoutWriter) {
			defer late.Done()
			for range 1000 {
				old.activity()
			}
		}(previous)
	}
}
