// Tests the codes of the errors that the runner sees.

package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"testing"

	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/n8n-io/sandbox-service/docs/examples/remote-runtime-kubernetes/adapter/internal/kube"
	"github.com/n8n-io/sandbox-service/docs/examples/remote-runtime-kubernetes/adapter/internal/volume"
)

func TestGRPCErrorGivesTheCodesTheRunnerRepeatsOnlyForTemporaryErrors(t *testing.T) {
	resource := schema.GroupResource{Group: "agents.x-k8s.io", Resource: "sandboxes"}
	tests := []struct {
		name string
		err  error
		want codes.Code
	}{
		{"deadline", fmt.Errorf("get: %w", context.DeadlineExceeded), codes.DeadlineExceeded},
		{"cancel", context.Canceled, codes.Canceled},
		{"invalid request", &kube.InvalidArgumentError{Reason: "bad"}, codes.InvalidArgument},
		{"unsafe volume", fmt.Errorf("%w: absolute path", volume.ErrRefused), codes.InvalidArgument},
		{"bytes that do not match", volume.ErrMismatch, codes.DataLoss},
		{"registry storage full", fmt.Errorf("%w: 507", volume.ErrStorageFull), codes.ResourceExhausted},
		{"quota used", apierrors.NewForbidden(resource, "x", errors.New("exceeded quota: sandboxes")), codes.ResourceExhausted},
		{"role missing", apierrors.NewForbidden(resource, "x", errors.New("cannot create")), codes.Internal},
		{"invalid object", apierrors.NewInvalid(schema.GroupKind{Kind: "Sandbox"}, "x", nil), codes.Internal},
		{"API server busy", apierrors.NewServiceUnavailable("busy"), codes.Unavailable},
		{"API server slow", apierrors.NewServerTimeout(resource, "get", 1), codes.Unavailable},
		{"too many requests", apierrors.NewTooManyRequests("slow down", 1), codes.Unavailable},
		{"created by another request", apierrors.NewAlreadyExists(resource, "x"), codes.Unavailable},
		{"registry refuses the credentials", &transport.Error{StatusCode: http.StatusForbidden}, codes.Internal},
		{"registry down", &transport.Error{StatusCode: http.StatusBadGateway}, codes.Unavailable},
		{"network", &net.OpError{Op: "dial", Err: errors.New("connection refused")}, codes.Unavailable},
		{"already a status", status.Error(codes.AlreadyExists, "mine"), codes.AlreadyExists},
		{"a status inside", fmt.Errorf("wrapped: %w", status.Error(codes.Aborted, "mine")), codes.Aborted},
	}
	for _, test := range tests {
		if got := status.Code(grpcError(test.err)); got != test.want {
			t.Errorf("%s: code = %v, want %v", test.name, got, test.want)
		}
	}
	if grpcError(nil) != nil {
		t.Error("nil must stay nil")
	}
}
