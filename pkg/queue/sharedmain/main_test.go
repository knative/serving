/*
Copyright 2019 The Knative Authors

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
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"reflect"
	"testing"
	"time"

	"github.com/kelseyhightower/envconfig"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.uber.org/zap"

	netstats "knative.dev/networking/pkg/http/stats"
	pkgnet "knative.dev/pkg/network"
	"knative.dev/serving/pkg/queue"
)

func TestQueueTraceSpans(t *testing.T) {
	testcases := []struct {
		name          string
		wantSpans     int
		requestHeader string
		infiniteCC    bool
	}{{
		name:          "proxy trace",
		wantSpans:     3,
		requestHeader: "",
	}, {
		name:          "proxy trace, no breaker",
		wantSpans:     2,
		requestHeader: "",
		infiniteCC:    true,
	}}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			exporter := tracetest.NewInMemoryExporter()
			tp := trace.NewTracerProvider(trace.WithSyncer(exporter))
			tracer := tp.Tracer("test")

			reader := metric.NewManualReader()
			mp := metric.NewMeterProvider(metric.WithReader(reader))

			writer := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "http://example.com", nil)

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))
			defer server.Close()
			serverURL, _ := url.Parse(server.URL)

			proxy := httputil.NewSingleHostReverseProxy(serverURL)
			params := queue.BreakerParams{QueueDepth: 10, MaxConcurrency: 10, InitialCapacity: 10}
			var breaker *queue.Breaker
			if !tc.infiniteCC {
				breaker = queue.NewBreaker(params)
			}

			proxy.Transport = otelhttp.NewTransport(
				pkgnet.AutoTransport,
				otelhttp.WithMeterProvider(mp),
				otelhttp.WithTracerProvider(tp),
				otelhttp.WithSpanNameFormatter(func(op string, r *http.Request) string {
					return r.URL.Path
				}),
			)

			h := queue.ProxyHandler(tracer, breaker, netstats.NewRequestStats(time.Now()), proxy)
			h(writer, req)

			gotSpans := exporter.GetSpans()
			if len(gotSpans) != tc.wantSpans {
				t.Errorf("Got %d spans, expected %d", len(gotSpans), tc.wantSpans)
			}
			spanNames := []string{"/", "kn.queueproxy.proxy"}

			// We want to add `queueWait` span only if there is possible queueing
			// and if the tests actually expects tracing.
			if !tc.infiniteCC && tc.wantSpans > 1 {
				spanNames = append([]string{"kn.queueproxy.wait"}, spanNames...)
			}
			gs := []string{}
			for i := range gotSpans {
				gs = append(gs, gotSpans[i].Name)
			}
			t.Log(spanNames)
			t.Log(gs)
			for i, spanName := range spanNames[:tc.wantSpans] {
				if gotSpans[i].Name != spanName {
					t.Errorf("Span[%d].Name = %q, want: %q", i, gotSpans[i].Name, spanName)
				}
			}
		})
	}
}

func TestEnv(t *testing.T) {
	envVars := []struct {
		name      string
		value     any
		fieldName string
	}{{
		"ENABLE_HTTP2_AUTO_DETECTION",
		true,
		"EnableHTTP2AutoDetection",
	}, {
		"ENABLE_USER_CONTAINER_POD_IP",
		true,
		"EnableUserContainerPodIP",
	}, {
		"CONTAINER_CONCURRENCY",
		10,
		"ContainerConcurrency",
	}, {
		"QUEUE_SERVING_PORT",
		"8080",
		"QueueServingPort ",
	}, {
		"QUEUE_SERVING_TLS_PORT",
		"443",
		"QueueServingTLSPort  ",
	}, {
		"REVISION_TIMEOUT_SECONDS",
		1000,
		"RevisionTimeoutSeconds ",
	}, {
		"USER_PORT",
		"8081",
		"UserPort",
	}, {
		"SERVING_LOGGING_CONFIG",
		"",
		"ServingLoggingConfig ",
	}, {
		"SERVING_LOGGING_LEVEL",
		"info",
		"ServingLoggingLevel",
	}, {
		"SERVING_NAMESPACE",
		"knative-serving",
		"ServingNamespace",
	}, {
		"SERVING_CONFIGURATION",
		"",
		"ServingConfiguration",
	}, {
		"SERVING_REVISION",
		"rev",
		"ServingRevision",
	}, {
		"SERVING_POD",
		"pod",
		"ServingPod",
	}, {
		"SERVING_POD_IP",
		"1.1.1.1",
		"ServingPodIP",
	}}

	for _, v := range envVars {
		var str string
		switch tp := v.value.(type) {
		case int:
			str = fmt.Sprintf("%d", v.value)
		case bool:
			str = fmt.Sprintf("%t", v.value)
		case string:
			str = v.value.(string)
		default:
			t.Fatalf("Unexpected type: %v", tp)
		}

		t.Setenv(v.name, str)
	}
	var env config
	if err := envconfig.Process("", &env); err != nil {
		t.Fatal("Got unexpected error processing env:", err)
	}

	for _, envVar := range envVars {
		value := getFieldValue(&env, envVar.fieldName)
		switch value.Kind() {
		case reflect.Bool:
			if value.Bool() != envVar.value.(bool) {
				t.Fatalf("Env value for %s is %v, want %v", envVar.name, value.Bool(), envVar.value.(bool))
			}
		case reflect.String:
			if value.String() != envVar.value.(string) {
				t.Fatalf("Env value for %s is %v, want %v", envVar.name, value.String(), envVar.value.(string))
			}
		case reflect.Int:
			if int(value.Int()) != envVar.value.(int) {
				t.Fatalf("Env value for %s is %v, want %v", envVar.name, value.Int(), envVar.value.(int))
			}
		}
	}
}

// getFieldValue extracts the value of a field in env config
func getFieldValue(cfg *config, fieldName string) reflect.Value {
	rVal := reflect.ValueOf(cfg)
	f := reflect.Indirect(rVal).FieldByName(fieldName)
	return f
}

func TestApplyOptions(t *testing.T) {
	t.Run("option sets Transport on proxyHandler", func(t *testing.T) {
		d := &Defaults{}
		proxyHandler := &httputil.ReverseProxy{}
		customTransport := &http.Transport{}

		opt := func(d *Defaults) {
			d.Transport = customTransport
		}

		applyOptions(d, proxyHandler, opt)

		if proxyHandler.Transport != customTransport {
			t.Errorf("proxyHandler.Transport = %v, want %v", proxyHandler.Transport, customTransport)
		}
	})

	t.Run("option receives non-nil ProxyHandler", func(t *testing.T) {
		d := &Defaults{}
		proxyHandler := &httputil.ReverseProxy{}
		var receivedHandler http.Handler

		opt := func(d *Defaults) {
			receivedHandler = d.ProxyHandler
		}

		applyOptions(d, proxyHandler, opt)

		if receivedHandler == nil {
			t.Error("option function received nil ProxyHandler, want non-nil")
		}
		if receivedHandler != proxyHandler {
			t.Errorf("option function received %v, want %v", receivedHandler, proxyHandler)
		}
	})

	t.Run("multiple options with handler and transport changes", func(t *testing.T) {
		d := &Defaults{}
		proxyHandler := &httputil.ReverseProxy{}
		customTransport := &http.Transport{}
		wrappedHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})

		opt1 := func(d *Defaults) {
			d.ProxyHandler = wrappedHandler
		}

		opt2 := func(d *Defaults) {
			d.Transport = customTransport
		}

		applyOptions(d, proxyHandler, opt1, opt2)

		if proxyHandler.Transport != customTransport {
			t.Errorf("proxyHandler.Transport = %v, want %v", proxyHandler.Transport, customTransport)
		}
	})
}

func TestBuildProxyHandlerUserContainerAddress(t *testing.T) {
	tests := []struct {
		name     string
		env      config
		wantHost string
	}{{
		name: "default dials loopback",
		env: config{
			UserPort: "8080",
			Env:      Env{ServingPodIP: "10.244.1.9"},
		},
		wantHost: "127.0.0.1:8080",
	}, {
		name: "opt-in dials IPv4 pod IP",
		env: config{
			UserPort:                 "8080",
			EnableUserContainerPodIP: true,
			Env:                      Env{ServingPodIP: "10.244.1.9"},
		},
		wantHost: "10.244.1.9:8080",
	}, {
		name: "opt-in brackets IPv6 pod IP",
		env: config{
			UserPort:                 "8080",
			EnableUserContainerPodIP: true,
			Env:                      Env{ServingPodIP: "fd00::9"},
		},
		wantHost: "[fd00::9]:8080",
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var gotHost string
			rt := pkgnet.RoundTripperFunc(func(r *http.Request) (*http.Response, error) {
				gotHost = r.URL.Host
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
			})
			proxy := buildProxyHandler(zap.NewNop().Sugar(), tc.env, rt)
			req := httptest.NewRequest(http.MethodGet, "http://hello.default.example.com/", nil)
			req.Host = "hello.default.example.com"
			resp := httptest.NewRecorder()
			proxy.ServeHTTP(resp, req)
			if gotHost != tc.wantHost {
				t.Errorf("proxied URL.Host = %q, want %q", gotHost, tc.wantHost)
			}
		})
	}
}

func TestProxyHandlerPodIPBypassesLocalhostDNSRebindingCheck(t *testing.T) {
	var nonLoopbackIP string
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && !n.IP.IsLoopback() && n.IP.To4() != nil && !n.IP.IsLinkLocalUnicast() {
			nonLoopbackIP = n.IP.String()
			break
		}
	}
	if nonLoopbackIP == "" {
		t.Skip("no non-loopback IPv4 interface available")
	}

	// Mirrors Go MCP SDK localhost DNS-rebinding protection: reject connections
	// arriving on a loopback local address when Host is non-loopback.
	lis, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatalf("net.Listen failed: %v", err)
	}
	t.Cleanup(func() { _ = lis.Close() })

	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			localAddr, _ := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
			host, _, _ := net.SplitHostPort(localAddr.String())
			if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() && r.Host != "127.0.0.1" {
				http.Error(w, "Forbidden: invalid Host header", http.StatusForbidden)
				return
			}
			w.WriteHeader(http.StatusOK)
		}),
	}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(func() { _ = srv.Close() })

	_, port, _ := net.SplitHostPort(lis.Addr().String())

	// Default loopback dial fails with 403 Forbidden.
	defaultProxy := buildProxyHandler(zap.NewNop().Sugar(), config{
		UserPort: port,
		Env:      Env{ServingPodIP: nonLoopbackIP},
	}, http.DefaultTransport)
	req1 := httptest.NewRequest(http.MethodPost, "http://hello.default.example.com/", nil)
	req1.Host = "hello.default.example.com"
	rec1 := httptest.NewRecorder()
	defaultProxy.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusForbidden {
		t.Fatalf("default loopback proxy status = %d, want 403", rec1.Code)
	}

	// Opt-in PodIP dial succeeds with 200 OK while preserving the external Host.
	podIPProxy := buildProxyHandler(zap.NewNop().Sugar(), config{
		UserPort:                 port,
		EnableUserContainerPodIP: true,
		Env:                      Env{ServingPodIP: nonLoopbackIP},
	}, http.DefaultTransport)
	req2 := httptest.NewRequest(http.MethodPost, "http://hello.default.example.com/", nil)
	req2.Host = "hello.default.example.com"
	rec2 := httptest.NewRecorder()
	podIPProxy.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("pod-IP proxy status = %d, want 200", rec2.Code)
	}
}
