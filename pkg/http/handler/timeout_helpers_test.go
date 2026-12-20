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
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"time"

	"go.uber.org/zap"
	"k8s.io/utils/clock"
	pkgnet "knative.dev/pkg/network"
)

func timeoutTestProxy(target string) *httputil.ReverseProxy {
	u, err := url.Parse(target)
	if err != nil {
		panic(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(u)
	proxy.Transport = pkgnet.NewProxyAutoTransport(10, 10)
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		if IsRequestTimeout(r.Context()) {
			WriteTimeoutResponse(w, r, "request timeout")
			return
		}
		if r.Context().Err() != nil {
			return
		}
		http.Error(w, err.Error(), http.StatusBadGateway)
	}
	return proxy
}
func timeoutTestHandlerWithClock(h http.Handler, msg string, tf TimeoutFunc, log *zap.SugaredLogger, c clock.Clock) http.Handler {
	return &timeoutHandler{handler: h, body: msg, timeoutFunc: tf, logger: log, clock: c}
}

// The fake-clock tests exercise cancellation and timer cleanup independently of
// actual network I/O; real-server tests cover deadline interruption.
type deadlineRecorder struct{ *httptest.ResponseRecorder }

func (w *deadlineRecorder) SetReadDeadline(time.Time) error  { return nil }
func (w *deadlineRecorder) SetWriteDeadline(time.Time) error { return nil }

// These helpers preserve legacy unit-test scenarios. Production timeout
// transitions run through the watchdog and synchronous response owner.
func (tw *timeoutWriter) tryTimeoutAndWriteError(msg string) bool {
	tw.mu.Lock()
	defer tw.mu.Unlock()
	if tw.timedOut {
		return false
	}
	tw.timeoutAndWriteError(msg)
	return true
}

func (tw *timeoutWriter) tryResponseStartTimeoutAndWriteError(msg string) bool {
	tw.mu.Lock()
	defer tw.mu.Unlock()
	if tw.started || tw.timedOut {
		return false
	}
	tw.timeoutAndWriteError(msg)
	return true
}

func (tw *timeoutWriter) tryIdleTimeoutAndWriteError(now time.Time, idle time.Duration, msg string) (bool, time.Duration) {
	tw.mu.Lock()
	defer tw.mu.Unlock()
	remaining := idle - now.Sub(tw.lastWriteTime)
	if remaining > 0 {
		return false, remaining
	}
	if tw.timedOut {
		return false, 0
	}
	tw.timeoutAndWriteError(msg)
	return true, 0
}

// Caller serializes state. Never append an error body to a committed response.
func (tw *timeoutWriter) timeoutAndWriteError(msg string) {
	tw.timedOut = true
	if tw.conn != nil {
		return
	}
	if tw.started {
		_, _ = io.WriteString(tw.w, msg)
		return
	}
	tw.w.WriteHeader(http.StatusGatewayTimeout)
	_, _ = io.WriteString(tw.w, msg)
}
