// The bearer token check and the log line of each call.

package server

import (
	"context"
	"crypto/subtle"
	"log/slog"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/n8n-io/sandbox-service/internal/runner/runtime/remote/pb"
)

// Interceptors returns the interceptors for the gRPC server: they log each call,
// and refuse a call without "authorization: Bearer <token>", as runner-remote sends it.
func Interceptors(token string) []grpc.ServerOption {
	expected := []byte("Bearer " + token)
	authorize := func(ctx context.Context) error {
		values := metadata.ValueFromIncomingContext(ctx, "authorization")
		if len(values) != 1 || subtle.ConstantTimeCompare([]byte(values[0]), expected) != 1 {
			return status.Error(codes.Unauthenticated, "missing or wrong bearer token")
		}
		return nil
	}
	return []grpc.ServerOption{
		grpc.ChainUnaryInterceptor(func(ctx context.Context, request any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
			start := time.Now()
			if err := authorize(ctx); err != nil {
				logCall(info.FullMethod, start, err)
				return nil, err
			}
			response, err := handler(ctx, request)
			logCall(info.FullMethod, start, err)
			return response, err
		}),
		grpc.ChainStreamInterceptor(func(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
			start := time.Now()
			if err := authorize(stream.Context()); err != nil {
				logCall(info.FullMethod, start, err)
				return err
			}
			err := handler(srv, stream)
			logCall(info.FullMethod, start, err)
			return err
		}),
	}
}

// logCall logs the method, the code and the time of a call. It never logs a
// request: an env value or a header can be a secret.
func logCall(method string, start time.Time, err error) {
	level := slog.LevelInfo
	switch code := status.Code(err); {
	case code == codes.OK && method == pb.RemoteRuntime_GetInfo_FullMethodName:
		level = slog.LevelDebug // The runner polls it as a health check.
	case code != codes.OK && code != codes.NotFound:
		level = slog.LevelWarn
	}
	slog.Log(context.Background(), level, "call", "method", method, "code", status.Code(err).String(), "duration", time.Since(start).Round(time.Millisecond), "error", err)
}
