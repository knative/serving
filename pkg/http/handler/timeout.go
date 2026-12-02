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
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
	"k8s.io/utils/clock"
)

// TimeoutFunc returns total, response-start and idle timeout durations.
// Zero disables the corresponding timeout.
type TimeoutFunc func(*http.Request) (time.Duration, time.Duration, time.Duration)

type timeoutHandler struct {
	handler     http.Handler
	timeoutFunc TimeoutFunc
	body        string
	clock       clock.Clock
	logger      *zap.SugaredLogger

	// Only coordination resources are pooled, never writers or contexts.
	// Each pool belongs to one handler and one clock.
	watchdogs sync.Pool
}

type requestTimeoutError string

func (e requestTimeoutError) Error() string        { return string(e) + " timeout" }
func (e requestTimeoutError) Is(target error) bool { return target == context.DeadlineExceeded }

// IsRequestTimeout distinguishes our timeout from cancellation by another owner.
func IsRequestTimeout(ctx context.Context) bool {
	var timeout requestTimeoutError
	return errors.As(context.Cause(ctx), &timeout)
}

// NewTimeoutHandler applies streaming request timeouts. The inner handler runs
// synchronously and must honor cancellation, including in custom transports.
// Before response commitment a timeout produces 504. Started HTTP responses
// finish with the timeout message; committed gRPC streams are aborted rather
// than corrupted with text. WebSocket traffic in either direction resets idle.
//
// The watchdog cancels work and interrupts I/O but never writes the response.
// Normal requests leave inherited deadlines untouched. On timeout, deadline
// support is required to interrupt blocked I/O. A bounded error-write grace
// preserves existing deadlines before expiring writes immediately if necessary.
func NewTimeoutHandler(h http.Handler, msg string, tf TimeoutFunc, logger *zap.SugaredLogger) http.Handler {
	return &timeoutHandler{
		handler:     h,
		body:        msg,
		timeoutFunc: tf,
		clock:       clock.RealClock{},
		logger:      logger,
	}
}

// WriteTimeoutResponse lets a proxy emit 504 before its metrics recorder unwinds.
// Middleware must support Unwrap. Committed and hijacked responses are left alone.
func WriteTimeoutResponse(w http.ResponseWriter, r *http.Request, msg string) bool {
	if !IsRequestTimeout(r.Context()) {
		return false
	}
	for current := w; current != nil; {
		if writer, ok := current.(*timeoutWriter); ok {
			if !writer.reserveTimeoutResponse() {
				return false
			}
			closeHTTP1Connection(w, r)
			http.Error(w, msg, http.StatusGatewayTimeout)
			return true
		}
		unwrapper, ok := current.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return false
		}
		current = unwrapper.Unwrap()
	}
	return false
}

func (h *timeoutHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithCancelCause(r.Context())
	defer cancel(nil)

	total, start, idle := h.timeoutFunc(r)
	settings := timeoutSettings{startedAt: h.clock.Now(), total: total, start: start, idle: idle}
	watchdog := h.acquireWatchdog()
	writer := &timeoutWriter{
		w:             w,
		ctx:           ctx,
		clock:         h.clock,
		lastWriteTime: settings.startedAt,
		wake:          watchdog.wake,
		abortStream:   isGRPCRequest(r),
	}
	go h.watchRequest(writer, watchdog, cancel, settings)
	defer h.releaseWatchdog(writer, watchdog)

	h.serveInner(writer, r.WithContext(ctx))
	h.completeResponse(writer, watchdog, r)
}

func (h *timeoutHandler) serveInner(writer *timeoutWriter, r *http.Request) {
	defer func() {
		if recovered := recover(); recovered != nil {
			// An aborted upstream operation after our pre-commit timeout must
			// not prevent the response owner from emitting 504. Other panics
			// propagate as they do in net/http.
			panicErr, isError := recovered.(error)
			if !isError || !errors.Is(panicErr, http.ErrAbortHandler) || !writer.canCompleteAfterTimeout() {
				panic(recovered)
			}
		}
	}()
	h.handler.ServeHTTP(writer, r)
}

func (h *timeoutHandler) completeResponse(writer *timeoutWriter, watchdog *timeoutWatchdog, r *http.Request) {
	state := writer.finishHandler(watchdog)
	if !state.timedOut || state.hijacked {
		return
	}
	if state.responded {
		flushTimeoutResponse(writer.w)
		return
	}
	if state.deadlineErr != nil {
		h.logger.Errorw("Unable to interrupt timed-out I/O", "error", state.deadlineErr)
	}
	if state.started {
		if state.abortStream {
			panic(http.ErrAbortHandler)
		}
		// Preserve HTTP conformance: once headers have been sent, return a
		// normally terminated response rather than a transport reset. The
		// synchronous owner appends the legacy timeout message after the
		// inner handler has stopped accessing the response writer.
		// #nosec G705 -- h.body is trusted handler configuration, not request input.
		_, _ = io.WriteString(writer.w, h.body)
		flushTimeoutResponse(writer.w)
		return
	}

	closeHTTP1Connection(writer.w, r)
	// A proxy may have copied upstream headers before timeout prevented its
	// WriteHeader. Do not send plain-text errors as application/grpc, or retain
	// the upstream Content-Length on a different body.
	headers := writer.w.Header()
	headers.Del("Content-Length")
	headers.Set("Content-Type", "text/plain; charset=utf-8")
	headers.Set("X-Content-Type-Options", "nosniff")
	writer.w.WriteHeader(http.StatusGatewayTimeout)
	// #nosec G705 -- h.body is trusted handler configuration, not request input.
	_, _ = io.WriteString(writer.w, h.body)
	// Keep the watchdog alive through flush so the error write is bounded.
	flushTimeoutResponse(writer.w)
}

func isGRPCRequest(r *http.Request) bool {
	mediaType, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";")
	mediaType = strings.TrimSpace(mediaType)
	const prefix = "application/grpc"
	return len(mediaType) >= len(prefix) && strings.EqualFold(mediaType[:len(prefix)], prefix) &&
		(len(mediaType) == len(prefix) || mediaType[len(prefix)] == '+' || mediaType[len(prefix)] == '-')
}

func closeHTTP1Connection(w http.ResponseWriter, r *http.Request) {
	if r.ProtoMajor == 1 {
		w.Header().Set("Connection", "close")
	}
}

func flushTimeoutResponse(w http.ResponseWriter) {
	err := http.NewResponseController(w).Flush()
	if err != nil && !errors.Is(err, http.ErrNotSupported) {
		panic(http.ErrAbortHandler)
	}
}
