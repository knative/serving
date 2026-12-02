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
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	health "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type timeoutHealthServer struct {
	health.UnimplementedHealthServer
}

func (*timeoutHealthServer) Check(ctx context.Context, req *health.HealthCheckRequest) (*health.HealthCheckResponse, error) {
	grpc.SetTrailer(ctx, metadata.Pairs("x-test-trailer", "preserved"))
	switch req.Service {
	case "error":
		return nil, status.Error(codes.PermissionDenied, "application error")
	case "headers-then-stall":
		if err := grpc.SendHeader(ctx, metadata.Pairs("x-test-header", "committed")); err != nil {
			return nil, err
		}
		fallthrough
	case "stall":
		<-ctx.Done()
		return nil, status.FromContextError(ctx.Err()).Err()
	default:
		return &health.HealthCheckResponse{Status: health.HealthCheckResponse_SERVING}, nil
	}
}

func (*timeoutHealthServer) Watch(req *health.HealthCheckRequest, stream grpc.ServerStreamingServer[health.HealthCheckResponse]) error {
	stream.SetTrailer(metadata.Pairs("x-test-trailer", "preserved"))
	if req.Service == "idle" {
		if err := stream.Send(&health.HealthCheckResponse{Status: health.HealthCheckResponse_SERVING}); err != nil {
			return err
		}
		<-stream.Context().Done()
		return status.FromContextError(stream.Context().Err()).Err()
	}
	for range 8 {
		if err := stream.Send(&health.HealthCheckResponse{Status: health.HealthCheckResponse_SERVING}); err != nil {
			return err
		}
		time.Sleep(20 * time.Millisecond)
	}
	return nil
}

func timeoutTestGRPCClient(t *testing.T, tf TimeoutFunc) health.HealthClient {
	t.Helper()
	backend := grpc.NewServer()
	health.RegisterHealthServer(backend, &timeoutHealthServer{})
	t.Cleanup(backend.Stop)
	frontend, _ := timeoutTestFrontend(t, backend, tf, true)
	tlsConfig := frontend.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	conn, err := grpc.NewClient(strings.TrimPrefix(frontend.URL, "https://"),
		grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return health.NewHealthClient(conn)
}

// Exercise a real gRPC client/server through TLS HTTP/2 -> proxy -> h2c,
// rather than assuming that a generic HTTP trailer test covers gRPC semantics.
func TestTimeoutGRPCUnary(t *testing.T) {
	for _, service := range []string{"ok", "error"} {
		t.Run(service, func(t *testing.T) {
			client := timeoutTestGRPCClient(t, StaticTimeoutFunc(time.Second, 0, 0))
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			var trailers metadata.MD
			response, err := client.Check(ctx, &health.HealthCheckRequest{Service: service}, grpc.Trailer(&trailers))
			if service == "error" {
				if status.Code(err) != codes.PermissionDenied {
					t.Fatalf("application status=%v", err)
				}
			} else if err != nil || response.GetStatus() != health.HealthCheckResponse_SERVING {
				t.Fatalf("response=%v error=%v", response, err)
			}
			if got := trailers.Get("x-test-trailer"); len(got) != 1 || got[0] != "preserved" {
				t.Fatalf("trailers=%v", trailers)
			}
		})
	}
}

func TestTimeoutGRPCActiveStream(t *testing.T) {
	client := timeoutTestGRPCClient(t, StaticTimeoutFunc(time.Second, 100*time.Millisecond, 100*time.Millisecond))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	stream, err := client.Watch(ctx, &health.HealthCheckRequest{})
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for {
		_, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		count++
	}
	if count != 8 || len(stream.Trailer().Get("x-test-trailer")) != 1 {
		t.Fatalf("messages=%d trailers=%v", count, stream.Trailer())
	}
}

func TestTimeoutGRPCClientDeadline(t *testing.T) {
	client := timeoutTestGRPCClient(t, StaticTimeoutFunc(time.Second, 0, 0))
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := client.Check(ctx, &health.HealthCheckRequest{Service: "stall"})
	if status.Code(err) != codes.DeadlineExceeded {
		t.Fatalf("client deadline status=%v", err)
	}
	// Cancelling one RPC must not break the next RPC on the same client.
	ctx, cancel = context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err = client.Check(ctx, &health.HealthCheckRequest{}); err != nil {
		t.Fatal(err)
	}
}

// A proxy-owned timeout is a transport failure, not a gRPC deadline trailer.
// Before HTTP commitment the wire response is 504; clients may map it to
// Unavailable or report missing trailers as Internal (observed with grpc-go
// 1.83.2). A committed stream reset is Internal. Neither is DeadlineExceeded.
// Never append plain text to a protobuf stream.
func TestTimeoutGRPCProxyDeadline(t *testing.T) {
	for _, service := range []string{"stall", "headers-then-stall", "idle"} {
		t.Run(service, func(t *testing.T) {
			timeouts := StaticTimeoutFunc(100*time.Millisecond, 0, 0)
			if service == "idle" {
				timeouts = StaticTimeoutFunc(time.Second, 0, 100*time.Millisecond)
			}
			client := timeoutTestGRPCClient(t, timeouts)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			var err error
			if service == "idle" {
				stream, streamErr := client.Watch(ctx, &health.HealthCheckRequest{Service: service})
				if streamErr != nil {
					t.Fatal(streamErr)
				}
				if _, err = stream.Recv(); err != nil {
					t.Fatal(err)
				}
				_, err = stream.Recv()
			} else {
				_, err = client.Check(ctx, &health.HealthCheckRequest{Service: service})
			}
			code := status.Code(err)
			if code != codes.Internal && (service != "stall" || code != codes.Unavailable) {
				t.Fatalf("proxy timeout status=%v, want Internal (or Unavailable before commitment)", err)
			}
			t.Logf("proxy timeout observed as %v: %v", status.Code(err), err)
			if _, err := client.Check(ctx, &health.HealthCheckRequest{}); err != nil {
				t.Fatalf("RPC after proxy timeout: %v", err)
			}
		})
	}
}
