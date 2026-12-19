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
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/trace"
	"go.uber.org/zap"

	netstats "knative.dev/networking/pkg/http/stats"
	timeouthandler "knative.dev/serving/pkg/http/handler"
	"knative.dev/serving/pkg/queue"
)

func TestSynchronousPreservesAppMetricDuration(t *testing.T) {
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
