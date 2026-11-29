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
	"testing"
	"time"

	"go.uber.org/zap"
)

func BenchmarkTimeoutOverheadParallel(b *testing.B) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	h := NewTimeoutHandler(next, "timeout", StaticTimeoutFunc(time.Minute, time.Minute, time.Minute), zap.NewNop().Sugar())
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			h.ServeHTTP(&deadlineRecorder{httptest.NewRecorder()}, req)
		}
	})
}

// Isolate wrapper overhead with identical fresh recorders and enabled timers.
// Real-server tests cover I/O behavior; this is not a throughput/p99 benchmark.
func BenchmarkTimeoutOverhead(b *testing.B) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	h := NewTimeoutHandler(next, "timeout", StaticTimeoutFunc(time.Minute, time.Minute, time.Minute), zap.NewNop().Sugar())
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		h.ServeHTTP(&deadlineRecorder{httptest.NewRecorder()}, req)
	}
}
