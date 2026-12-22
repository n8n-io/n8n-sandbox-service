// Serve the control gRPC service that the API uses to create, stop and delete
// sandboxes on this runner and to read and set its cordon.

package runner

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"github.com/n8n-io/sandbox-service/internal/api/grpc/pb"
	"github.com/n8n-io/sandbox-service/internal/api/runnerctl"
	"github.com/n8n-io/sandbox-service/internal/grpctls"
	"github.com/n8n-io/sandbox-service/internal/limits"
	"github.com/n8n-io/sandbox-service/internal/metrics"
	"github.com/n8n-io/sandbox-service/internal/obs"
	"github.com/n8n-io/sandbox-service/internal/runner/config"
	"github.com/n8n-io/sandbox-service/internal/runner/cordon"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
	"github.com/n8n-io/sandbox-service/internal/sandboxkind"
)

// SandboxControlGRPC implements runner.v1.SandboxControl (API → runner).
type SandboxControlGRPC struct {
	pb.UnimplementedSandboxControlServer
	Runtime runnerruntime.Runtime
	Cfg     *config.Config
	Rec     *metrics.RunnerRecorder
	Cordon  *cordon.State

	// now is time.Now unless a test sets it.
	now func() time.Time

	// drainWaits caps the DeleteSandbox calls that wait for the daemon of one
	// sandbox. Read it through drainWaitLimiter.
	drainWaits     *limits.KeyedLimiter
	drainWaitsOnce sync.Once
	// removals makes the removals of one sandbox that overlap share one run.
	removals singleflight.Group
}

func (s *SandboxControlGRPC) clock() func() time.Time {
	if s.now != nil {
		return s.now
	}
	return time.Now
}

var _ pb.SandboxControlServer = (*SandboxControlGRPC)(nil)

func toGRPCError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return status.Error(codes.Canceled, context.Canceled.Error())
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return status.Error(codes.DeadlineExceeded, context.DeadlineExceeded.Error())
	}
	// The API retries this on another runner, so it must only ever mean that
	// nothing was created.
	if errors.Is(err, runnerruntime.ErrCapacityExhausted) {
		return runnerctl.CapacityRefusal(err.Error())
	}
	if errors.Is(err, runnerruntime.ErrVolumesUnsupported) || errors.Is(err, runnerruntime.ErrCodeSandboxesUnsupported) ||
		errors.Is(err, runnerruntime.ErrGeneralSandboxesUnsupported) || errors.Is(err, runnerruntime.ErrBifrostUnsupported) {
		return status.Error(codes.FailedPrecondition, err.Error())
	}
	return status.Errorf(codes.Internal, "%v", err)
}

// withTrace carries the API's trace context into the runtime call so the
// lifecycle event the runner emits joins the API's event for the same request.
// A missing or malformed header yields a fresh id, so events always correlate
// internally even when the caller sends nothing.
func withTrace(ctx context.Context) context.Context {
	header := ""
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if values := md.Get(obs.HeaderTraceparent); len(values) > 0 {
			header = values[0]
		}
	}
	return obs.WithTraceparent(ctx, obs.EnsureTraceparent(header))
}

func (s *SandboxControlGRPC) checkAPIKey(ctx context.Context) error {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return status.Error(codes.Unauthenticated, "missing metadata")
	}
	key := ""
	if values := md.Get("x-api-key"); len(values) > 0 {
		key = strings.TrimSpace(values[0])
	}
	if key == "" {
		return status.Error(codes.Unauthenticated, "missing x-api-key")
	}
	if !constantTimeContains(s.Cfg.APIKeys, key) {
		return status.Error(codes.Unauthenticated, "invalid api key")
	}
	grpctls.NotePeer(grpctls.PeerCertificate(ctx))
	return nil
}

// CreateSandbox creates a managed sandbox for the given sandbox id.
func (s *SandboxControlGRPC) CreateSandbox(ctx context.Context, req *pb.CreateSandboxRequest) (*pb.CreateSandboxResponse, error) {
	if err := s.checkAPIKey(ctx); err != nil {
		return nil, err
	}
	// A capacity refusal makes the API retry the create on another runner.
	if s.Cordon.Cordoned() {
		return nil, runnerctl.CapacityRefusal("runner is cordoned")
	}
	if err := s.Runtime.Ready(ctx); err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	sandboxID := strings.TrimSpace(req.GetSandboxId())
	if !isValidID(sandboxID) {
		return nil, status.Error(codes.InvalidArgument, "invalid sandbox id")
	}
	// An unknown egress is refused rather than defaulted, so an API ahead of this
	// runner cannot have a policy it asked for silently dropped.
	opts, err := runnerruntime.ParseCreateOptions(req.GetCreateOptionsJson())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid create options: "+err.Error())
	}
	if err := s.checkKind(opts); err != nil {
		return nil, err
	}
	ctx = withTrace(ctx)
	start := time.Now()
	info, err := s.Runtime.CreateSandbox(ctx, sandboxID, opts)
	s.Rec.ObserveContainerOp(metrics.OpCreate, err == nil && info != nil, time.Since(start))
	if err != nil {
		return nil, toGRPCError(err)
	}
	if info == nil {
		return nil, status.Error(codes.Internal, "create sandbox returned nil info")
	}
	// Echoed so the API can tell a runner that applied the options from one that
	// ignored them, and see which optional volumes the sandbox did not get.
	// Strings, numbers and booleans only, so marshalling can't fail.
	applied, err := json.Marshal(opts.Applied(info.VolumesLeftOut))
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &pb.CreateSandboxResponse{SandboxId: sandboxID, ContainerIp: info.IP, AppliedCreateOptionsJson: string(applied)}, nil
}

// checkKind refuses a sandbox of a kind the runner does not create, and a
// code sandbox that asks for more memory than the runner allows.
func (s *SandboxControlGRPC) checkKind(opts *runnerruntime.CreateOptions) error {
	kind := opts.Kind()
	if !s.Cfg.SandboxKinds.Has(kind) {
		if kind == sandboxkind.Code {
			return status.Error(codes.FailedPrecondition, runnerruntime.ErrCodeSandboxesUnsupported.Error())
		}
		return status.Error(codes.FailedPrecondition, runnerruntime.ErrGeneralSandboxesUnsupported.Error())
	}
	options := opts.CodeOpts
	if options == nil {
		return nil
	}
	if options.MemoryMB > s.Cfg.CodeMaxMemoryMB {
		return status.Errorf(codes.InvalidArgument, "invalid create options: code_options: memory_mb %d is over the runner maximum of %d", options.MemoryMB, s.Cfg.CodeMaxMemoryMB)
	}
	return nil
}

// StopSandbox stops the sandbox without removing it.
func (s *SandboxControlGRPC) StopSandbox(ctx context.Context, req *pb.StopSandboxRequest) (*pb.StopSandboxResponse, error) {
	if err := s.checkAPIKey(ctx); err != nil {
		return nil, err
	}
	sandboxID := strings.TrimSpace(req.GetSandboxId())
	if !isValidID(sandboxID) {
		return nil, status.Error(codes.InvalidArgument, "invalid sandbox id")
	}
	ctx = withTrace(ctx)
	start := time.Now()
	if err := s.Runtime.StopSandbox(ctx, sandboxID); err != nil {
		if errors.Is(err, runnerruntime.ErrSandboxNotFound) {
			s.Rec.ObserveContainerOp(metrics.OpStop, true, time.Since(start))
			return &pb.StopSandboxResponse{}, nil
		}
		s.Rec.ObserveContainerOp(metrics.OpStop, false, time.Since(start))
		return nil, toGRPCError(err)
	}
	s.Rec.ObserveContainerOp(metrics.OpStop, true, time.Since(start))
	return &pb.StopSandboxResponse{}, nil
}

// DeleteSandbox removes the sandbox if it exists. A grace period above 0
// first gives the tasks of a running code sandbox that time to end. A caller
// that leaves during the grace period gets an error, and the sandbox stays.
func (s *SandboxControlGRPC) DeleteSandbox(ctx context.Context, req *pb.DeleteSandboxRequest) (*pb.DeleteSandboxResponse, error) {
	if err := s.checkAPIKey(ctx); err != nil {
		return nil, err
	}
	sandboxID := strings.TrimSpace(req.GetSandboxId())
	if !isValidID(sandboxID) {
		return nil, status.Error(codes.InvalidArgument, "invalid sandbox id")
	}
	ctx = withTrace(ctx)
	drained, err := s.awaitDrain(ctx, sandboxID, time.Duration(req.GetGracePeriodSeconds())*time.Second)
	if err != nil {
		return nil, err
	}
	removed, err := s.removeSandbox(ctx, sandboxID)
	if err != nil {
		return nil, toGRPCError(err)
	}
	return &pb.DeleteSandboxResponse{Drained: drained || !removed}, nil
}

// GetCordon reports whether the runner is cordoned.
func (s *SandboxControlGRPC) GetCordon(ctx context.Context, _ *pb.GetCordonRequest) (*pb.GetCordonResponse, error) {
	if err := s.checkAPIKey(ctx); err != nil {
		return nil, err
	}
	return &pb.GetCordonResponse{Cordoned: s.Cordon.Cordoned()}, nil
}

// SetCordon cordons or uncordons the runner. Idempotent.
func (s *SandboxControlGRPC) SetCordon(ctx context.Context, req *pb.SetCordonRequest) (*pb.SetCordonResponse, error) {
	if err := s.checkAPIKey(ctx); err != nil {
		return nil, err
	}
	// Another runner may now hold the address the caller has for this one.
	if id := req.GetRunnerId(); id != "" && id != s.Cfg.RunnerID {
		return nil, status.Errorf(codes.FailedPrecondition, "this is runner %q, not %q", s.Cfg.RunnerID, id)
	}
	if s.Cordon.Set(req.GetCordoned()) {
		remote := ""
		if peerInfo, ok := peer.FromContext(ctx); ok {
			remote = peerInfo.Addr.String()
		}
		slog.InfoContext(ctx, "runner cordon changed", "cordoned", req.GetCordoned(), "remote_addr", remote)
	}
	return &pb.SetCordonResponse{Cordoned: req.GetCordoned()}, nil
}
