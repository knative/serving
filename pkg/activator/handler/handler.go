/*
Copyright 2018 The Knative Authors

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
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"strconv"
	"strings"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/types"

	netheader "knative.dev/networking/pkg/http/header"
	netproxy "knative.dev/networking/pkg/http/proxy"
	"knative.dev/pkg/logging/logkey"
	"knative.dev/pkg/network"
	pkghandler "knative.dev/pkg/network/handlers"
	"knative.dev/serving/pkg/activator"
	activatorconfig "knative.dev/serving/pkg/activator/config"
	apiconfig "knative.dev/serving/pkg/apis/config"
	pkghttp "knative.dev/serving/pkg/http"
	"knative.dev/serving/pkg/networking"
	"knative.dev/serving/pkg/queue"
	"knative.dev/serving/pkg/reconciler/serverlessservice/resources/names"
)

// Throttler is the interface that Handler calls to Try to proxy the user request.
type Throttler interface {
	Try(ctx context.Context, revID types.NamespacedName, fn func(string, bool) error) error
}

type configAwareThrottler interface {
	TryWithConfig(ctx context.Context, revID types.NamespacedName, fn func(dest string, isClusterIP, usePassthroughLb bool) error) error
}

// activationHandler will wait for an active endpoint for a revision
// to be available before proxying the request
type activationHandler struct {
	transport        http.RoundTripper
	usePassthroughLb bool
	throttler        Throttler
	bufferPool       httputil.BufferPool
	logger           *zap.SugaredLogger
	tls              bool
	tracer           trace.Tracer
	metrics          *requestMetrics
}

// New constructs a new http.Handler that deals with revision activation.
func New(_ context.Context,
	t Throttler,
	transport http.RoundTripper,
	usePassthroughLb bool,
	logger *zap.SugaredLogger,
	tlsEnabled bool,
	tp trace.TracerProvider,
	mp metric.MeterProvider,
) http.Handler {
	if tp == nil {
		tp = otel.GetTracerProvider()
	}

	transport = otelhttp.NewTransport(
		transport,
		otelhttp.WithTracerProvider(tp),
		otelhttp.WithFilter(func(r *http.Request) bool {
			// Don't trace kubelet probes
			return !network.IsKubeletProbe(r)
		}),
		otelhttp.WithSpanNameFormatter(func(operation string, r *http.Request) string {
			if r.URL.Path == "" {
				return r.Method + " /"
			}
			return fmt.Sprintf("%s %s", r.Method, r.URL.Path)
		}),
	)

	tracer := tp.Tracer("knative.dev/serving/pkg/activator")

	return &activationHandler{
		tracer:           tracer,
		transport:        transport,
		usePassthroughLb: usePassthroughLb,
		throttler:        t,
		bufferPool:       netproxy.NewBufferPool(),
		logger:           logger,
		tls:              tlsEnabled,
		metrics:          newRequestMetrics(mp),
	}
}

func (a *activationHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	tryContext, trySpan := a.tracer.Start(r.Context(), "throttler_try")

	revID := RevIDFrom(r.Context())

	metrics := a.metrics.NewForRequest(revID)
	metrics.OnRequestQueued()

	tryFn := func(dest string, isClusterIP, usePassthroughLb bool) error {
		// Request got capacity - decrement queued, increment active
		metrics.OnRequestDequeued()
		metrics.OnRequestProcessing()
		defer metrics.OnRequestComplete()

		trySpan.End()

		proxyCtx, proxySpan := a.tracer.Start(r.Context(), "activator_proxy")
		a.proxyRequest(revID, w, r.WithContext(proxyCtx), dest, usePassthroughLb, isClusterIP)
		proxySpan.End()

		return nil
	}

	var err error
	if cat, ok := a.throttler.(configAwareThrottler); ok {
		err = cat.TryWithConfig(tryContext, revID, tryFn)
	} else {
		err = a.throttler.Try(tryContext, revID, func(dest string, isClusterIP bool) error {
			usePassthroughLb := a.usePassthroughLb
			if cfg := activatorconfig.FromContext(r.Context()); cfg != nil && cfg.Network != nil {
				usePassthroughLb = cfg.Network.EnableMeshPodAddressability
			}
			return tryFn(dest, isClusterIP, usePassthroughLb)
		})
	}
	if err != nil {
		// Request failed to get capacity - decrement queued count
		metrics.OnRequestDequeued()

		// Set error on our capacity waiting span and end it.
		trySpan.SetStatus(codes.Error, err.Error())
		trySpan.End()

		a.logger.Errorw("Throttler try error", zap.String(logkey.Key, revID.String()), zap.Error(err))

		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, queue.ErrRequestQueueFull) {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
		} else {
			w.WriteHeader(http.StatusInternalServerError)
		}
	}
}

func (a *activationHandler) proxyRequest(revID types.NamespacedName, w http.ResponseWriter,
	r *http.Request, target string, usePassthroughLb bool, isClusterIP bool,
) {
	netheader.RewriteHostIn(r)
	r.Header.Set(netheader.ProxyKey, activator.Name)

	// Set up the reverse proxy.
	hostOverride := pkghttp.NoHostOverride
	if usePassthroughLb {
		hostOverride = names.PrivateService(revID.Name) + "." + revID.Namespace
	}

	var proxy *httputil.ReverseProxy
	if a.tls {
		tlsTargetPort := networking.BackendHTTPSPort
		if isClusterIP {
			tlsTargetPort = 443
		}
		proxy = pkghttp.NewHeaderPruningReverseProxy(useSecurePort(target, tlsTargetPort), hostOverride, activator.RevisionHeaders, true /* uss HTTPS */)
	} else {
		proxy = pkghttp.NewHeaderPruningReverseProxy(target, hostOverride, activator.RevisionHeaders, false /* use HTTPS */)
	}

	proxy.BufferPool = a.bufferPool
	proxy.Transport = a.transport
	proxy.FlushInterval = netproxy.FlushInterval
	proxy.ErrorHandler = func(w http.ResponseWriter, req *http.Request, err error) {
		pkghandler.Error(a.logger.With(zap.String(logkey.Key, revID.String())))(w, req, err)
	}

	proxy.ServeHTTP(w, r)
}

// useSecurePort replaces the default port with HTTPS port (8112).
// TODO: endpointsToDests() should support HTTPS instead of this overwrite but it needs metadata request to be encrypted.
// This code should be removed when https://github.com/knative/serving/issues/12821 was solved.
func useSecurePort(target string, port int) string {
	host, _, err := net.SplitHostPort(target)
	if err != nil {
		host = target
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}

func WrapActivatorHandlerWithFullDuplex(h http.Handler, logger *zap.SugaredLogger) http.HandlerFunc {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		revEnableHTTP1FullDuplex := strings.EqualFold(RevAnnotation(r.Context(), apiconfig.AllowHTTPFullDuplexFeatureKey), "Enabled")
		if revEnableHTTP1FullDuplex {
			rc := http.NewResponseController(w)
			if err := rc.EnableFullDuplex(); err != nil {
				logger.Errorw("Unable to enable full duplex", zap.Error(err))
			}
		}
		h.ServeHTTP(w, r)
	})
}
