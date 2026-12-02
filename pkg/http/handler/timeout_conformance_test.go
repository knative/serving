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
	"testing"
	"time"
)

// Match TestRevisionTimeout/writes_first_byte_before_timeout: sending the first
// byte preserves HTTP 200 even when the overall timeout later expires. The
// conformance spoofing client reads the body before accepting the response, so
// checking the status without checking ReadAll would miss unexpected EOF.
func TestTimeoutFirstBytePreservesReadableResponse(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		t.Run(map[bool]string{false: "http1", true: "http2"}[h2], func(t *testing.T) {
			frontend, done := timeoutTestFrontend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, "first byte")
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}), StaticTimeoutFunc(100*time.Millisecond, 0, 0), h2)
			response, err := frontend.Client().Get(frontend.URL)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatalf("response rejected after first byte: %v", err)
			}
			if response.StatusCode != http.StatusOK || string(body) != "first byterequest timeout" {
				t.Fatalf("status=%d body=%q", response.StatusCode, body)
			}
			waitTimeoutTestDone(t, done)
		})
	}
}
