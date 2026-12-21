// Turns errors into gRPC errors, with the error details that the contract defines.

package server

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/n8n-io/sandbox-service/docs/examples/remote-runtime-kubernetes/adapter/internal/kube"
	"github.com/n8n-io/sandbox-service/docs/examples/remote-runtime-kubernetes/adapter/internal/volume"
)

const (
	errorDomain             = "remote-runtime.n8n.io"
	reasonCapacityExhausted = "CAPACITY_EXHAUSTED"
	reasonVolumesMissing    = "VOLUMES_MISSING"
)

func errorWithReason(code codes.Code, message, reason string, metadata map[string]string) error {
	withDetails, err := status.New(code, message).WithDetails(&errdetails.ErrorInfo{Reason: reason, Domain: errorDomain, Metadata: metadata})
	if err != nil {
		return status.Error(code, message) // The details are a valid message, so this does not happen.
	}
	return withDetails.Err()
}

func capacityExhausted(message string) error {
	return errorWithReason(codes.ResourceExhausted, message, reasonCapacityExhausted, nil)
}

// volumesMissing names the volumes that the runner must send with PutVolume.
func volumesMissing(digests []string) error {
	return errorWithReason(codes.FailedPrecondition, "the adapter lacks volumes", reasonVolumesMissing,
		map[string]string{"missing_volumes": strings.Join(digests, ",")})
}

// grpcError maps an error to the code that the contract gives it. UNAVAILABLE
// and DEADLINE_EXCEEDED are the codes that the runner repeats; the others end
// the call. A message never holds a secret: the requests carry none that an
// error shows, and the API server names fields, not values.
func grpcError(err error) error {
	var invalid *kube.InvalidArgumentError
	switch {
	case err == nil:
		return nil
	case isGRPCStatus(err):
		return err
	case errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, "the call ran out of time")
	case errors.Is(err, context.Canceled):
		return status.Error(codes.Canceled, "the call was canceled")
	case errors.As(err, &invalid):
		return status.Error(codes.InvalidArgument, invalid.Reason)
	case errors.Is(err, volume.ErrRefused):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, volume.ErrMismatch):
		return status.Error(codes.DataLoss, err.Error())
	case errors.Is(err, volume.ErrStorageFull), isQuotaExceeded(err):
		return capacityExhausted(err.Error())
	case isTemporary(err):
		return status.Error(codes.Unavailable, err.Error())
	default:
		return status.Error(codes.Internal, err.Error())
	}
}

func isGRPCStatus(err error) bool {
	_, isStatus := status.FromError(err)
	return isStatus
}

// isQuotaExceeded is a ResourceQuota that has no room for another Sandbox.
func isQuotaExceeded(err error) bool {
	return apierrors.IsForbidden(err) && strings.Contains(err.Error(), "exceeded quota")
}

// isTemporary is an error that a repeat of the call can get past: the API
// server is busy or down, the network failed, or another request created the
// Sandbox first.
func isTemporary(err error) bool {
	var registryErr *transport.Error
	if errors.As(err, &registryErr) {
		// Wrong credentials or a missing repository do not get better.
		return registryErr.StatusCode >= http.StatusInternalServerError || registryErr.StatusCode == http.StatusTooManyRequests
	}
	var apiStatus apierrors.APIStatus
	if !errors.As(err, &apiStatus) {
		return true
	}
	return apierrors.IsServerTimeout(err) || apierrors.IsTimeout(err) || apierrors.IsServiceUnavailable(err) ||
		apierrors.IsTooManyRequests(err) || apierrors.IsInternalError(err) || apierrors.IsAlreadyExists(err) || apierrors.IsConflict(err)
}
