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

package sharedmain

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/trace"
	"go.uber.org/zap"
	netstats "knative.dev/networking/pkg/http/stats"
	pkgnet "knative.dev/pkg/network"
	timeouthandler "knative.dev/serving/pkg/http/handler"
	"knative.dev/serving/pkg/queue"
)

func assertTimeoutMetric(t *testing.T, reader *metric.ManualReader, status int64) {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	for _, scope := range rm.ScopeMetrics {
		for _, m := range scope.Metrics {
			if h, ok := m.Data.(metricdata.Histogram[float64]); ok {
				for _, p := range h.DataPoints {
					if v, ok := p.Attributes.Value("http.response.status_code"); ok && v.AsInt64() == status {
						return
					}
				}
			}
		}
	}
	t.Fatalf("no duration metric for status %d: %+v", status, rm)
}

func testTimeoutProductionChain(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer backend.Close()
	_, port, _ := net.SplitHostPort(backend.Listener.Addr().String())
	reader := metric.NewManualReader()
	mp := metric.NewMeterProvider(metric.WithReader(reader))
	defer mp.Shutdown(context.Background())
	tp := trace.NewTracerProvider()
	defer tp.Shutdown(context.Background())
	env := config{UserPort: port, RevisionTimeoutSeconds: 1, ContainerConcurrency: 1}
	log := zap.NewNop().Sugar()
	proxy := buildProxyHandler(log, env, pkgnet.NewProxyAutoTransport(10, 10))
	h, _ := mainHandler(env, Defaults{ProxyHandler: proxy}, func() bool { return true }, netstats.NewRequestStats(time.Now()), log, mp, tp)
	front := httptest.NewServer(h)
	defer front.Close()
	client := front.Client()
	client.Timeout = 3 * time.Second
	res, err := client.Get(front.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	io.ReadAll(res.Body)
	if res.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("status=%d", res.StatusCode)
	}
	assertTimeoutMetric(t, reader, 504)
}

func testTimeoutBreakerAndMetrics(t *testing.T) {
	for _, mode := range []string{"queued-timeout", "queue-full", "upstream-error"} {
		t.Run(mode, func(t *testing.T) {
			reader := metric.NewManualReader()
			mp := metric.NewMeterProvider(metric.WithReader(reader))
			defer mp.Shutdown(context.Background())
			tp := trace.NewTracerProvider()
			defer tp.Shutdown(context.Background())
			log := zap.NewNop().Sugar()
			params := queue.BreakerParams{QueueDepth: 2, MaxConcurrency: 1, InitialCapacity: 0}
			if mode == "queue-full" {
				params.QueueDepth = 1
				params.MaxConcurrency = 0
				params.InitialCapacity = 0
			}
			if mode == "upstream-error" {
				params.InitialCapacity = 1
			}
			breaker := queue.NewBreaker(params)
			var releaseQueue func()
			if mode == "queue-full" {
				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan struct{})
				go func() { defer close(done); _ = breaker.Maybe(ctx, func() {}) }()
				until := time.Now().Add(time.Second)
				for breaker.InFlight() != 1 {
					if time.Now().After(until) {
						cancel()
						t.Fatal("queue did not fill")
					}
					time.Sleep(time.Millisecond)
				}
				releaseQueue = func() { cancel(); <-done }
				defer func() {
					if releaseQueue != nil {
						releaseQueue()
					}
				}()
			}
			proxy := buildProxyHandler(log, config{UserPort: "1"}, pkgnet.NewProxyAutoTransport(1, 1))
			inner := queue.ProxyHandler(tp.Tracer("test"), breaker, netstats.NewRequestStats(time.Now()), proxy)
			timed := timeouthandler.NewTimeoutHandler(inner, "timeout", func(*http.Request) (time.Duration, time.Duration, time.Duration) { return 100 * time.Millisecond, 0, 0 }, log)
			metrics, err := queue.NewAppRequestMetricsHandler(mp, timed, breaker)
			if err != nil {
				t.Fatal(err)
			}
			f := httptest.NewServer(metrics)
			defer f.Close()
			res, err := f.Client().Get(f.URL)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			io.ReadAll(res.Body)
			want := 504
			if mode == "queue-full" {
				want = 503
			}
			if mode == "upstream-error" {
				want = 502
			}
			if res.StatusCode != want {
				t.Fatalf("status=%d want=%d", res.StatusCode, want)
			}
			if releaseQueue != nil {
				releaseQueue()
				releaseQueue = nil
			}
			if breaker.InFlight() != 0 {
				t.Fatalf("breaker leaked requests: %d", breaker.InFlight())
			}
			assertTimeoutMetric(t, reader, int64(want))
		})
	}
}

func testTimeoutAppMetricDuration(t *testing.T) {
	reader := metric.NewManualReader()
	mp := metric.NewMeterProvider(metric.WithReader(reader))
	defer mp.Shutdown(context.Background())
	tp := trace.NewTracerProvider()
	defer tp.Shutdown(context.Background())
	breaker := queue.NewBreaker(queue.BreakerParams{QueueDepth: 2, MaxConcurrency: 1, InitialCapacity: 0})
	app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	metrics, err := queue.NewAppRequestMetricsHandler(mp, app, breaker)
	if err != nil {
		t.Fatal(err)
	}
	inner := queue.ProxyHandler(tp.Tracer("test"), breaker, netstats.NewRequestStats(time.Now()), metrics)
	h := timeouthandler.NewTimeoutHandler(inner, "timeout", func(*http.Request) (time.Duration, time.Duration, time.Duration) { return time.Second, 0, 0 }, zap.NewNop().Sugar())
	f := httptest.NewServer(h)
	defer f.Close()
	done := make(chan error, 1)
	start := time.Now()
	go func() {
		res, err := f.Client().Get(f.URL)
		if res != nil {
			io.ReadAll(res.Body)
			res.Body.Close()
		}
		done <- err
	}()
	until := time.Now().Add(time.Second)
	for breaker.InFlight() != 1 {
		if time.Now().After(until) {
			breaker.UpdateConcurrency(1)
			t.Fatal("request did not queue")
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	breaker.UpdateConcurrency(1)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if time.Since(start) < 200*time.Millisecond {
		t.Fatal("request did not wait")
	}
	var rm metricdata.ResourceMetrics
	if err = reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, scope := range rm.ScopeMetrics {
		for _, m := range scope.Metrics {
			if h, ok := m.Data.(metricdata.Histogram[float64]); ok {
				for _, p := range h.DataPoints {
					if p.Sum >= 0.1 {
						t.Fatalf("app metric included queue wait: %f seconds", p.Sum)
					}
					t.Logf("end-to-end=%s app duration=%f seconds", time.Since(start), p.Sum)
					found = true
				}
			}
		}
	}
	if !found {
		t.Fatal("app duration histogram missing")
	}
}

func TestTimeoutProductionChain(t *testing.T) {
	t.Run("upstream-timeout", testTimeoutProductionChain)
	t.Run("breaker", testTimeoutBreakerAndMetrics)
	t.Run("app-duration-excludes-queue", testTimeoutAppMetricDuration)
}
