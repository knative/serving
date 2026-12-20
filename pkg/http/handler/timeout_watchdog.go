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
	"context"
	"errors"
	"net/http"
	"time"

	"k8s.io/utils/clock"
)

const timeoutErrorWriteGrace = 100 * time.Millisecond

type timeoutWatchdog struct {
	wake  chan struct{}
	done  chan struct{}
	timer clock.Timer

	// Protected by the request writer's mutex; cleared before pooling.
	deadlineErr error
}

type timeoutSettings struct {
	startedAt time.Time
	total     time.Duration
	start     time.Duration
	idle      time.Duration
}

type timeoutDecision struct {
	deadline time.Time
	cause    requestTimeoutError
	expired  bool
	finished bool
}

func (h *timeoutHandler) acquireWatchdog() *timeoutWatchdog {
	if cached := h.watchdogs.Get(); cached != nil {
		return cached.(*timeoutWatchdog)
	}
	return &timeoutWatchdog{
		wake:  make(chan struct{}, 1),
		done:  make(chan struct{}, 1),
		timer: h.clock.NewTimer(time.Hour),
	}
}

func (h *timeoutHandler) releaseWatchdog(writer *timeoutWriter, watchdog *timeoutWatchdog) {
	writer.mu.Lock()
	writer.handlerDone = true
	writer.stopRequested = true
	writer.notify()
	writer.mu.Unlock()
	<-watchdog.done

	// A tunnel copy may report activity after its handler returns. Detach under
	// the notification lock so old activity cannot enter a later request's pool.
	writer.mu.Lock()
	writer.wake = nil
	writer.mu.Unlock()
	select {
	case <-watchdog.wake:
	default:
	}
	watchdog.deadlineErr = nil
	h.watchdogs.Put(watchdog)
}

func (h *timeoutHandler) watchRequest(writer *timeoutWriter, watchdog *timeoutWatchdog, cancel context.CancelCauseFunc, settings timeoutSettings) {
	defer watchdog.signalCompletion()
	for {
		decision := h.nextTimeout(writer, settings)
		if decision.finished {
			return
		}
		if decision.expired {
			cancel(decision.cause)
			h.logger.Warnw("Request timed out", "kind", string(decision.cause))
			h.interruptRequest(writer, watchdog)
			return
		}

		var tick <-chan time.Time
		if !decision.deadline.IsZero() {
			watchdog.resetTimer(decision.deadline.Sub(h.clock.Now()))
			// A fake clock (or scheduler delay) can advance between computing
			// the delay and resetting the timer. Recheck before waiting.
			if !h.clock.Now().Before(decision.deadline) {
				continue
			}
			tick = watchdog.timer.C()
		}
		select {
		case <-writer.wake:
		case <-tick:
		}
	}
}

// Decide and mark timeout under the same lock as handler completion. Whichever
// acquires that lock first determines whether completion or timeout wins.
func (h *timeoutHandler) nextTimeout(writer *timeoutWriter, settings timeoutSettings) timeoutDecision {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	if writer.handlerDone {
		return timeoutDecision{finished: true}
	}
	var decision timeoutDecision
	if settings.total > 0 {
		decision.consider(settings.startedAt.Add(settings.total), "request")
	}
	if settings.start > 0 && !writer.started {
		decision.consider(settings.startedAt.Add(settings.start), "response-start")
	}
	if settings.idle > 0 {
		decision.consider(writer.lastWriteTime.Add(settings.idle), "idle")
	}
	if !decision.deadline.IsZero() && !h.clock.Now().Before(decision.deadline) {
		decision.expired = true
		writer.timedOut = true
	}
	return decision
}

func (d *timeoutDecision) consider(deadline time.Time, cause requestTimeoutError) {
	if d.deadline.IsZero() || deadline.Before(d.deadline) {
		d.deadline = deadline
		d.cause = cause
	}
}

// Deadline operations are serialized with hijack. Ordinary response writes do
// not hold this lock, so a blocked write can always be interrupted here.
func (h *timeoutHandler) interruptRequest(writer *timeoutWriter, watchdog *timeoutWatchdog) {
	writer.mu.Lock()
	if conn := writer.conn; conn != nil {
		writer.mu.Unlock()
		_ = conn.Close()
		return
	}
	rc := http.NewResponseController(writer.w)
	readErr := rc.SetReadDeadline(time.Now())
	if writer.started && !writer.timeoutResponse && writer.abortStream {
		watchdog.deadlineErr = errors.Join(readErr, rc.SetWriteDeadline(time.Now()))
		writer.mu.Unlock()
		return
	}
	watchdog.deadlineErr = readErr
	writer.mu.Unlock()
	h.waitForErrorWrite(writer, watchdog, rc, readErr)
}

// Preserve inherited write deadlines during the grace period. Installing a
// future deadline could extend an earlier one; expire writes only if necessary.
func (h *timeoutHandler) waitForErrorWrite(writer *timeoutWriter, watchdog *timeoutWatchdog, rc *http.ResponseController, readErr error) {
	grace := time.NewTimer(timeoutErrorWriteGrace)
	defer grace.Stop()
	for {
		select {
		case <-writer.wake:
			writer.mu.Lock()
			stopping := writer.stopRequested
			writer.mu.Unlock()
			if stopping {
				return
			}
		case <-grace.C:
			writer.mu.Lock()
			watchdog.deadlineErr = errors.Join(readErr, rc.SetWriteDeadline(time.Now()))
			writer.mu.Unlock()
			return
		}
	}
}

func (watchdog *timeoutWatchdog) resetTimer(delay time.Duration) {
	watchdog.stopTimer()
	watchdog.timer.Reset(delay)
}

func (watchdog *timeoutWatchdog) stopTimer() {
	watchdog.timer.Stop()
	select {
	case <-watchdog.timer.C():
	default:
	}
}

func (watchdog *timeoutWatchdog) signalCompletion() {
	watchdog.stopTimer()
	// Last access: the owner can recycle resources after consuming this event.
	watchdog.done <- struct{}{}
}
