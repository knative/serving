# Streaming timeout ownership

## Code layout

- `timeout.go`: request setup, panic propagation, and response completion.
- `timeout_watchdog.go`: scheduling, I/O interruption, and pooled-resource cleanup.
- `timeout_writer.go`: response guards, hijack buffers, and activity tracking.

`handlerDone` prevents a new timeout from winning after handler completion.
`stopRequested` ends the watchdog after any error-response flush. These are
separate phases: finishing the inner handler must not disable the error-write
grace. State decisions are serialized under the writer mutex; ordinary I/O is
outside that lock so the watchdog can interrupt a blocked operation.

`NewTimeoutHandler` executes the inner handler synchronously. The HTTP server
cannot finalize its response while that handler is still accessing headers,
including a header map obtained before timeout. This fixes the lifetime violation
behind #16656 without buffering response bodies.

A watchdog monitors total, response-start and idle deadlines. It cancels upstream
work and interrupts downstream I/O, but never writes response headers or bodies.
Handler completion stops and joins the watchdog, including panic paths. Timers
and coordination channels are pooled per handler, so timers cannot cross clocks.
Request contexts, response writers and header maps are never pooled. After joining,
the old writer's notification channel is detached under its state lock before the
coordination resources are recycled. Late tunnel activity cannot signal a later
request. Completion channels carry a consumed event rather than being closed, and
pending timer/activity events are drained before reuse. Deadline-error bookkeeping
also lives in the watchdog rather than the per-request writer, and is cleared
before reuse so pooled resources retain no request error references.

## Response behavior

- Zero disables the corresponding timeout.
- A final status, body write, flush or successful upgrade satisfies response-start
  timeout. Informational responses alone do not.
- HTTP response activity resets idle timeout. After upgrade, traffic in either
  direction resets it, including I/O through the returned buffered reader/writer.
- Before commitment, timeout emits 504. Started ordinary HTTP responses retain
  their status and finish normally with the legacy timeout message, preserving
  first-byte conformance and readable body EOF. Committed gRPC streams are reset
  rather than corrupted with text. Hijacked connections are closed.
- Ordinary panics propagate. After our own timeout, `http.ErrAbortHandler` is
  suppressed when we can safely finalize HTTP: emit 504 before commitment, or
  finish an ordinary started HTTP response. Committed gRPC aborts propagate.

## Deadlines and extensions

Normal requests do not change inherited I/O deadlines. Timeout expires request
reads immediately. A committed response's writes are also interrupted immediately.
An uncommitted error response has a bounded write/flush grace. During that grace,
existing write deadlines are left untouched; if necessary, the watchdog expires
writes immediately when the grace ends. Ordinary started HTTP responses get the
same bounded grace to finish without a transport reset. It never installs a future deadline that
could extend an earlier one. The error response is flushed before watchdog cleanup.

Go has no deadline getters. Timeout therefore owns termination rather than trying
to restore arbitrary inherited deadlines. Writers need deadline support to unblock
I/O, and custom handlers/transports must honor cancellation. Go cannot safely kill
a goroutine blocked in an arbitrary extension. Middleware should expose `Unwrap`
for response-controller operations and `WriteTimeoutResponse`.

Successful hijack registers the connection before flushing pending output, so a
blocked flush can be interrupted. Existing buffered input is retained, pending
output is flushed in order, and subsequent buffered/raw traffic is tracked.

## gRPC

Real gRPC tests cover unary responses, application status/trailers, active server
streams, client deadlines, and connection reuse. A proxy-owned timeout is not a
gRPC deadline: before commitment it emits HTTP 504; after commitment it resets the
stream. grpc-go 1.83.2 reports `Internal` in the tests (including a missing-trailers
error for HTTP 504); other clients may map 504 to `Unavailable`. Client-owned
deadlines still report `DeadlineExceeded`. Protocol-aware deadline trailers would
require a separate policy, particularly when a partial gRPC frame was forwarded.

## Metrics

App metrics stay inside the breaker, preserving exclusion of queue wait.
`WriteTimeoutResponse` lets the proxy error handler emit 504 before that recorder
unwinds. Queue-wait-only timeouts do not enter app metrics, as before. Stream-abort
panics retain the existing 500 classification.

## Test intent

The original timeout scenarios still verify timeout messages, late-write errors,
idle resets, total/start timeout selection and panic behavior. Their mutex gate
used to require an abandoned inner goroutine; it now explicitly waits for context
cancellation instead. Each scenario owns a fresh fake clock. Started-stream tests
retain their original timeout-text expectations for HTTP. A new first-byte
regression reads the complete body, matching the conformance spoofing client;
status-only checks would miss unexpected EOF. The response-start completion
regression observes the first write explicitly rather than relying on a sleep.

Additional tests cover cached/fresh headers on HTTP/2, fake-clock cleanup, inherited
deadlines, blocked error writes, hijack buffer contents and activity, one-way
WebSocket traffic, slow clients, HTTP/2 stream cancellation/connection reuse, and
production metrics/error classification, and watchdog reuse across normal, timeout
and panic exits with concurrent late activity. Sequential and parallel overhead
benchmarks isolate wrapper cost; they are not network-throughput or tail-latency
benchmarks. Allocation improvements must be checked against both timing cases.
