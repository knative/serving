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
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"time"

	"go.uber.org/zap"
	"k8s.io/utils/clock"
	clocktest "k8s.io/utils/clock/testing"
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

// timerReadyClock exposes when the watchdog has actually armed its deadline.
// HasWaiters alone also sees the initial placeholder timer and can race Reset.
type timerReadyClock struct {
	*clocktest.FakeClock
	armed chan struct{}
}

func (c *timerReadyClock) NewTimer(delay time.Duration) clock.Timer {
	return &timerReadyTimer{Timer: c.FakeClock.NewTimer(delay), armed: c.armed}
}

type timerReadyTimer struct {
	clock.Timer
	armed chan struct{}
}

func (t *timerReadyTimer) Reset(delay time.Duration) bool {
	active := t.Timer.Reset(delay)
	select {
	case t.armed <- struct{}{}:
	default:
	}
	return active
}

// The fake-clock tests exercise cancellation and timer cleanup independently of
// actual network I/O; real-server tests cover deadline interruption.
type deadlineRecorder struct{ *httptest.ResponseRecorder }

func (w *deadlineRecorder) SetReadDeadline(time.Time) error  { return nil }
func (w *deadlineRecorder) SetWriteDeadline(time.Time) error { return nil }
