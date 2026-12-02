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
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"go.uber.org/zap"
	pkgnet "knative.dev/pkg/network"
)

func timeoutTestFrontend(t *testing.T, backend http.Handler, tf TimeoutFunc, h2 bool) (*httptest.Server, <-chan struct{}) {
	t.Helper()
	b := httptest.NewUnstartedServer(backend)
	b.Config = pkgnet.NewServer("", backend)
	b.Start()
	t.Cleanup(b.Close)
	done := make(chan struct{}, 1)
	p := timeoutTestProxy(b.URL)
	h := NewTimeoutHandler(p, "request timeout", tf, zap.NewNop().Sugar())
	f := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			// Protocol clients may issue RPCs without observing completion.
			// Do not block cleanup when an earlier notification is unconsumed.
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
	case <-time.After(time.Second):
		t.Fatal("handler did not unwind")
	}
}

func TestTimeoutSynchronousTimers(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		for _, mode := range []string{"response-start", "idle", "active-stream", "informational", "trailers"} {
			t.Run(fmt.Sprintf("h2=%v/%s", h2, mode), func(t *testing.T) {
				tf := StaticTimeoutFunc(time.Second, 50*time.Millisecond, 0)
				if mode == "idle" || mode == "active-stream" {
					tf = StaticTimeoutFunc(time.Second, 50*time.Millisecond, 80*time.Millisecond)
				}
				f, done := timeoutTestFrontend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch mode {
					case "response-start":
						<-r.Context().Done()
					case "trailers":
						w.Header().Set("Trailer", "X-Final")
						w.Write([]byte("ok"))
						w.Header().Set("X-Final", "yes")
					case "informational":
						w.Header().Set("Link", "</test>")
						w.WriteHeader(http.StatusEarlyHints)
						<-r.Context().Done()
					case "idle":
						w.Write([]byte("first"))
						w.(http.Flusher).Flush()
						<-r.Context().Done()
					case "active-stream":
						for range 8 {
							w.Write([]byte("x"))
							w.(http.Flusher).Flush()
							time.Sleep(25 * time.Millisecond)
						}
					}
				}), tf, h2)
				res, err := f.Client().Get(f.URL)
				if err != nil {
					t.Fatal(err)
				}
				defer res.Body.Close()
				body, err := io.ReadAll(res.Body)
				waitTimeoutTestDone(t, done)
				if mode == "idle" {
					if err != nil || res.StatusCode != http.StatusOK || string(body) != "firstrequest timeout" {
						t.Fatalf("HTTP timeout must finish readably: status=%d body=%q error=%v", res.StatusCode, body, err)
					}
				} else if mode == "trailers" {
					if err != nil || string(body) != "ok" || res.Trailer.Get("X-Final") != "yes" {
						t.Fatalf("body=%q trailer=%v err=%v", body, res.Trailer, err)
					}
				} else if mode == "active-stream" {
					if err != nil || string(body) != "xxxxxxxx" {
						t.Fatalf("body=%q err=%v", body, err)
					}
				} else if res.StatusCode != http.StatusGatewayTimeout {
					t.Fatalf("status=%d", res.StatusCode)
				}
				t.Logf("status=%d body=%q err=%v", res.StatusCode, body, err)
			})
		}
	}
}

func TestTimeoutSynchronousSlowHTTP2(t *testing.T) {
	for _, mode := range []string{"upload", "download"} {
		t.Run(mode, func(t *testing.T) {
			f, done := timeoutTestFrontend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if mode == "upload" {
					io.Copy(io.Discard, r.Body)
					return
				}
				block := make([]byte, 64*1024)
				for {
					if _, err := w.Write(block); err != nil {
						return
					}
				}
			}), StaticTimeoutFunc(100*time.Millisecond, 0, 0), true)
			client := f.Client()
			client.Timeout = time.Second
			var res *http.Response
			var err error
			if mode == "upload" {
				reader, writer := io.Pipe()
				defer reader.Close()
				defer writer.Close()
				req, _ := http.NewRequest(http.MethodPost, f.URL, reader)
				req.ContentLength = 1000000
				res, err = client.Do(req)
			} else {
				res, err = client.Get(f.URL)
			}
			// A read deadline can reset an HTTP/2 upload stream before 504 is delivered.
			if res != nil {
				defer res.Body.Close()
				t.Logf("protocol=%s status=%d", res.Proto, res.StatusCode)
			}
			t.Logf("request error=%v", err)
			waitTimeoutTestDone(t, done)
			if mode == "download" && res != nil {
				body, bodyErr := io.ReadAll(res.Body)
				// A writable connection can finish gracefully; a truly blocked
				// write is interrupted. Both must release the handler promptly.
				if bodyErr == nil && !bytes.HasSuffix(body, []byte("request timeout")) {
					t.Fatal("slow HTTP/2 download did not terminate on timeout")
				}
				t.Logf("download body error=%v", bodyErr)
			}
		})
	}
}

func TestTimeoutSynchronousWebSocket(t *testing.T) {
	for _, mode := range []string{"response-start", "idle", "active", "total"} {
		t.Run(mode, func(t *testing.T) {
			upgrader := websocket.Upgrader{}
			tf := StaticTimeoutFunc(3*time.Second, 300*time.Millisecond, 0)
			if mode == "idle" || mode == "active" {
				tf = StaticTimeoutFunc(3*time.Second, 300*time.Millisecond, 300*time.Millisecond)
			}
			if mode == "total" {
				tf = StaticTimeoutFunc(400*time.Millisecond, 300*time.Millisecond, 0)
			}
			f, done := timeoutTestFrontend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				c, e := upgrader.Upgrade(w, r, nil)
				if e != nil {
					return
				}
				defer c.Close()
				for {
					kind, p, e := c.ReadMessage()
					if e != nil {
						return
					}
					if e = c.WriteMessage(kind, p); e != nil {
						return
					}
				}
			}), tf, false)
			c, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(f.URL, "http"), nil)
			if response != nil && response.Body != nil {
				defer response.Body.Close()
			}
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			echo := func() error {
				c.SetWriteDeadline(time.Now().Add(time.Second))
				if e := c.WriteMessage(websocket.TextMessage, []byte("ping")); e != nil {
					return e
				}
				c.SetReadDeadline(time.Now().Add(time.Second))
				_, _, e := c.ReadMessage()
				return e
			}
			if err = echo(); err != nil {
				t.Fatal(err)
			}
			if mode == "active" {
				for range 15 {
					time.Sleep(30 * time.Millisecond)
					if e := echo(); e != nil {
						t.Fatal(e)
					}
				}
				c.Close()
				waitTimeoutTestDone(t, done)
				return
			}
			time.Sleep(450 * time.Millisecond)
			err = echo()
			if mode == "response-start" {
				if err != nil {
					t.Fatalf("upgrade failed to satisfy start timer: %v", err)
				}
				c.Close()
			} else if err == nil {
				t.Fatal("timed-out tunnel remained open")
			}
			waitTimeoutTestDone(t, done)
			t.Logf("post-wait echo error=%v", err)
		})
	}
}

func TestTimeoutSynchronousStalledUpload(t *testing.T) {
	for _, deadline := range []bool{true} {
		t.Run(fmt.Sprintf("read-deadline=%v", deadline), func(t *testing.T) {
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.Copy(io.Discard, r.Body) }))
			defer backend.Close()
			done := make(chan struct{}, 1)
			front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer func() { done <- struct{}{} }()
				NewTimeoutHandler(timeoutTestProxy(backend.URL), "timeout", StaticTimeoutFunc(100*time.Millisecond, 0, 0), zap.NewNop().Sugar()).ServeHTTP(w, r)
			}))
			defer front.Close()
			conn, err := net.Dial("tcp", front.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			fmt.Fprintf(conn, "POST / HTTP/1.1\r\nHost: test\r\nContent-Length: 1000000\r\n\r\n")
			select {
			case <-done:
				t.Log("handler returned before client supplied body")
				conn.SetReadDeadline(time.Now().Add(time.Second))
				res, err := http.ReadResponse(bufio.NewReader(conn), nil)
				if err != nil {
					t.Fatal(err)
				}
				defer res.Body.Close()
				t.Logf("status=%d", res.StatusCode)
				if !deadline {
					t.Log("context cancellation alone unblocked upload")
				}
			case <-time.After(400 * time.Millisecond):
				t.Log("handler STILL BLOCKED at 4x timeout; closing client connection to release it")
				conn.Close()
				select {
				case <-done:
				case <-time.After(time.Second):
					t.Fatal("handler did not return after closing client")
				}
				if deadline {
					t.Fatal("read deadline did not unblock upload")
				}
			}
		})
	}
}

func TestTimeoutSynchronousSlowDownstream(t *testing.T) {
	for _, deadline := range []bool{true} {
		t.Run(fmt.Sprintf("write-deadline=%v", deadline), func(t *testing.T) {
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				block := make([]byte, 64*1024)
				for {
					if _, err := w.Write(block); err != nil {
						return
					}
				}
			}))
			defer backend.Close()
			done := make(chan struct{}, 1)
			proxy := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer func() { done <- struct{}{} }()
				NewTimeoutHandler(timeoutTestProxy(backend.URL), "timeout", StaticTimeoutFunc(100*time.Millisecond, 0, 0), zap.NewNop().Sugar()).ServeHTTP(w, r)
			})
			front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				proxy.ServeHTTP(w, r)
			}))
			defer front.Close()
			conn, err := net.Dial("tcp", front.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: test\r\n\r\n")
			conn.SetReadDeadline(time.Now().Add(time.Second))
			res, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("received status %d; intentionally not consuming body", res.StatusCode)
			select {
			case <-done:
				t.Log("handler returned with slow downstream")
			case <-time.After(400 * time.Millisecond):
				t.Log("handler STILL BLOCKED at 4x timeout; closing downstream connection")
				conn.Close()
				select {
				case <-done:
				case <-time.After(time.Second):
					t.Fatal("handler did not return after client close")
				}
				if deadline {
					t.Fatal("write deadline did not unblock handler")
				}
			}
			// Close the socket before closing the response body (which could drain it).
			conn.Close()
			res.Body.Close()
		})
	}
}
