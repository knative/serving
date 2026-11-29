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
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
)

type watchdogErrorRecorder struct{ *deadlineRecorder }

func (w *watchdogErrorRecorder) SetReadDeadline(time.Time) error {
	return errors.New("deadline unsupported")
}

// Reuse coordination resources across every exit path, but never request state.
// Detached old writers may still receive a tunnel copy's final activity report;
// those reports must not enter a later request's pooled notification channel.
func TestTimeoutWatchdogReuse(t *testing.T) {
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
					panicErr, ok := p.(error)
					if !ok || !errors.Is(panicErr, marker) {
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
