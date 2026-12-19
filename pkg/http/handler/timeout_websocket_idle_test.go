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
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// Incoming frames must keep a WebSocket alive even if the backend never sends
// a response. Once incoming traffic stops, the idle timeout must still fire.
func TestTimeoutSynchronousWebSocketIncomingResetsIdle(t *testing.T) {
	received := make(chan struct{}, 16)
	backendDone := make(chan struct{})
	upgrader := websocket.Upgrader{}
	frontend, done := timeoutTestFrontend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(backendDone)
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			received <- struct{}{}
			// Deliberately do not write an echo or any other response.
		}
	}), StaticTimeoutFunc(2*time.Second, 60*time.Millisecond, 100*time.Millisecond), false)

	conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(frontend.URL, "http"), nil)
	if response != nil && response.Body != nil {
		defer response.Body.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// Keep sending for several idle intervals without receiving any frames.
	for i := range 12 {
		conn.SetWriteDeadline(time.Now().Add(time.Second))
		if err := conn.WriteMessage(websocket.TextMessage, []byte("one-way")); err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
		select {
		case <-received:
		case <-backendDone:
			t.Fatalf("backend connection closed during incoming traffic at frame %d", i)
		case <-time.After(time.Second):
			t.Fatalf("frame %d did not reach backend", i)
		}
		select {
		case <-done:
			t.Fatalf("proxy timed out during incoming traffic at frame %d", i)
		default:
		}
		time.Sleep(30 * time.Millisecond)
	}

	// Traffic has stopped: assert idle expiry, well before the total timeout.
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("idle timeout did not close silent WebSocket")
	}
	select {
	case <-backendDone:
	case <-time.After(time.Second):
		t.Fatal("backend connection did not close")
	}
}
