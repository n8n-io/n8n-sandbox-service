// The gRPC client of the runtime adapter: its credentials, retries and errors.

package remote

import (
	"context"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
)

const (
	adapterErrorDomain     = "remote-runtime.n8n.io"
	capacityExhaustedCause = "CAPACITY_EXHAUSTED"
	volumesMissingCause    = "VOLUMES_MISSING"
	// missingVolumesKey is the ErrorInfo metadata key with the digests of the
	// volumes the adapter lacks, separated by commas.
	missingVolumesKey = "missing_volumes"
)

// bearerCredentials requires transport security, so gRPC never sends the token in clear.
type bearerCredentials struct {
	token secret
}

func (bearer bearerCredentials) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{"authorization": "Bearer " + string(bearer.token)}, nil
}

func (bearerCredentials) RequireTransportSecurity() bool { return true }

var _ credentials.PerRPCCredentials = bearerCredentials{}

// callWithRetry repeats only UNAVAILABLE and DEADLINE_EXCEEDED. Each attempt has
// its own deadline, and ctx carries the budget of the call.
func callWithRetry[Request, Response any](
	ctx context.Context,
	runtime *Runtime,
	attemptTimeout time.Duration,
	rpc func(context.Context, *Request, ...grpc.CallOption) (*Response, error),
	request *Request,
) (*Response, error) {
	for {
		attemptCtx, cancel := context.WithTimeout(ctx, attemptTimeout)
		response, err := rpc(attemptCtx, request)
		cancel()
		if err == nil || !isRepeatable(err) || ctx.Err() != nil {
			return response, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(runtime.retryDelay):
		}
	}
}

func isRepeatable(err error) bool {
	code := status.Code(err)
	return code == codes.Unavailable || code == codes.DeadlineExceeded
}

func isNotFound(err error) bool {
	return status.Code(err) == codes.NotFound
}

func isCapacityRefusal(err error) bool {
	_, found := findErrorInfo(err, codes.ResourceExhausted, capacityExhaustedCause)
	return found
}

// findErrorInfo returns the adapter's ErrorInfo of an error with this code and reason.
func findErrorInfo(err error, code codes.Code, reason string) (*errdetails.ErrorInfo, bool) {
	if status.Code(err) != code {
		return nil, false
	}
	for _, detail := range status.Convert(err).Details() {
		if info, ok := detail.(*errdetails.ErrorInfo); ok && info.GetDomain() == adapterErrorDomain && info.GetReason() == reason {
			return info, true
		}
	}
	return nil, false
}
