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
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"k8s.io/utils/clock"
)

// The handler owns response headers and I/O. The mutex protects only the state
// shared with the watchdog, and is not held during ordinary writes or flushes.
type timeoutWriter struct {
	w     http.ResponseWriter
	clock clock.PassiveClock
	ctx   context.Context

	mu              sync.Mutex
	timedOut        bool
	started         bool
	handlerDone     bool // No new timeout can win after handler completion.
	stopRequested   bool // Watchdog can stop after any timeout response is flushed.
	timeoutResponse bool
	abortStream     bool // Committed gRPC data cannot be followed by timeout text.
	lastWriteTime   time.Time
	conn            net.Conn
	wake            chan struct{}
}

type timeoutResponseState struct {
	timedOut    bool
	started     bool
	hijacked    bool
	responded   bool
	abortStream bool
	deadlineErr error
}

func (tw *timeoutWriter) Unwrap() http.ResponseWriter { return tw.w }
func (tw *timeoutWriter) Header() http.Header         { return tw.w.Header() }

// notify is called with mu held. Cleanup detaches wake under the same lock so
// late tunnel activity cannot signal resources recycled for another request.
func (tw *timeoutWriter) notify() {
	select {
	case tw.wake <- struct{}{}:
	default:
	}
}

func (tw *timeoutWriter) canCompleteAfterTimeout() bool {
	tw.mu.Lock()
	defer tw.mu.Unlock()
	return tw.timedOut && tw.conn == nil && (!tw.started || !tw.abortStream)
}

func (tw *timeoutWriter) reserveTimeoutResponse() bool {
	tw.mu.Lock()
	defer tw.mu.Unlock()
	if !tw.timedOut || tw.started || tw.conn != nil {
		return false
	}
	tw.timeoutResponse = true
	return true
}

func (tw *timeoutWriter) finishHandler(watchdog *timeoutWatchdog) timeoutResponseState {
	tw.mu.Lock()
	defer tw.mu.Unlock()
	tw.handlerDone = true
	return timeoutResponseState{
		timedOut:    tw.timedOut,
		started:     tw.started,
		hijacked:    tw.conn != nil,
		responded:   tw.timeoutResponse,
		abortStream: tw.abortStream,
		deadlineErr: watchdog.deadlineErr,
	}
}

func (tw *timeoutWriter) beforeWrite(final bool) bool {
	tw.mu.Lock()
	defer tw.mu.Unlock()
	if tw.timedOut && !tw.timeoutResponse {
		return false
	}
	if final {
		tw.started = true
	}
	tw.lastWriteTime = tw.clock.Now()
	tw.notify()
	return true
}

func (tw *timeoutWriter) WriteHeader(code int) {
	if tw.beforeWrite(code >= 200) {
		tw.w.WriteHeader(code)
	}
}

func (tw *timeoutWriter) Write(p []byte) (int, error) {
	if !tw.beforeWrite(true) {
		return 0, http.ErrHandlerTimeout
	}
	return tw.w.Write(p)
}

func (tw *timeoutWriter) Flush() { _ = tw.FlushError() }

func (tw *timeoutWriter) FlushError() error {
	if !tw.beforeWrite(true) {
		return http.ErrHandlerTimeout
	}
	return http.NewResponseController(tw.w).Flush()
}

func (tw *timeoutWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	tw.mu.Lock()
	if tw.timedOut || (tw.ctx != nil && tw.ctx.Err() != nil) {
		tw.mu.Unlock()
		return nil, nil, http.ErrHandlerTimeout
	}
	conn, buffers, err := http.NewResponseController(tw.w).Hijack()
	if err != nil {
		tw.mu.Unlock()
		return nil, nil, err
	}
	tracked := &timeoutConn{Conn: conn, writer: tw}
	tw.conn = tracked
	tw.started = true
	tw.lastWriteTime = tw.clock.Now()
	tw.notify()
	tw.mu.Unlock()

	// Register first so timeout can close the connection if this flush blocks.
	// Flush pending output in order before replacing the buffered writer.
	if err := buffers.Writer.Flush(); err != nil {
		_ = tracked.Close()
		return nil, nil, err
	}
	// Retain the original reader's prefetched bytes. Observe buffered traffic
	// too, since custom tunnel handlers may not use the raw connection.
	reader := &timeoutReader{Reader: buffers.Reader, writer: tw}
	trackedBuffers := bufio.NewReadWriter(
		bufio.NewReaderSize(reader, buffers.Reader.Size()),
		bufio.NewWriterSize(tracked, buffers.Writer.Size()),
	)
	return tracked, trackedBuffers, nil
}

func (tw *timeoutWriter) activity() {
	tw.mu.Lock()
	tw.lastWriteTime = tw.clock.Now()
	tw.notify()
	tw.mu.Unlock()
}

type timeoutReader struct {
	io.Reader
	writer *timeoutWriter
}

func (r *timeoutReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if n > 0 {
		r.writer.activity()
	}
	return n, err
}

type timeoutConn struct {
	net.Conn
	writer *timeoutWriter
}

func (c *timeoutConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.writer.activity()
	}
	return n, err
}

func (c *timeoutConn) Write(p []byte) (int, error) {
	// As with HTTP writes, record the attempt before network I/O. A blocked
	// write must not hold the state lock or hide activity until it completes.
	c.writer.activity()
	return c.Conn.Write(p)
}

// These helpers model timeout transitions without changing committed status.
// The production watchdog only marks timedOut; the handler writes the response.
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

// Caller serializes state. Preserve HTTP timeout text, but never append to gRPC.
func (tw *timeoutWriter) timeoutAndWriteError(msg string) {
	tw.timedOut = true
	if tw.conn != nil {
		return // HTTP error bodies cannot be written after hijacking.
	}
	if tw.started {
		if !tw.abortStream {
			_, _ = io.WriteString(tw.w, msg)
		}
		return
	}
	tw.w.WriteHeader(http.StatusGatewayTimeout)
	_, _ = io.WriteString(tw.w, msg)
}
