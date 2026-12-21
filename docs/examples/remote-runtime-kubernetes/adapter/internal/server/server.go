// The RemoteRuntime service: each RPC of the contract, as work on Sandbox objects.
//
// The adapter keeps no state of its own. A sandbox is its Sandbox object, so a
// create that outlives its call goes on in the cluster, and a repeat of the
// call finds it.

package server

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/n8n-io/sandbox-service/docs/examples/remote-runtime-kubernetes/adapter/internal/config"
	"github.com/n8n-io/sandbox-service/docs/examples/remote-runtime-kubernetes/adapter/internal/kube"
	"github.com/n8n-io/sandbox-service/docs/examples/remote-runtime-kubernetes/adapter/internal/volume"
	"github.com/n8n-io/sandbox-service/internal/runner/runtime/remote/pb"
)

const (
	protocolVersion = 1

	// cleanupTimeout bounds a delete that follows a failed call, which runs
	// without the cancellation of the call.
	cleanupTimeout = 10 * time.Second
)

// Server implements pb.RemoteRuntimeServer on Kubernetes.
type Server struct {
	pb.UnimplementedRemoteRuntimeServer
	client *kube.Client
	// registry is nil when the adapter keeps no volumes.
	registry           *volume.Registry
	settings           kube.Settings
	capacityTotal      int32
	unschedulableGrace time.Duration
	idLocks            idLocks
}

// New returns the service. registry is nil when the adapter keeps no volumes.
func New(client *kube.Client, registry *volume.Registry, cfg config.Config) *Server {
	return &Server{
		client: client, registry: registry, settings: cfg.Settings,
		capacityTotal: cfg.CapacityTotal, unschedulableGrace: cfg.UnschedulableGrace,
	}
}

// GetInfo is the health check: it fails when the Sandbox resource is not
// served, or the policies that keep the sandboxes closed are not there.
func (server *Server) GetInfo(ctx context.Context, _ *pb.GetInfoRequest) (*pb.GetInfoResponse, error) {
	if err := server.client.CheckReady(ctx); err != nil {
		return nil, status.Errorf(codes.Unavailable, "the adapter is not ready: %v", err)
	}
	return &pb.GetInfoResponse{
		ProtocolVersion: protocolVersion,
		// A stop deletes the pod and keeps the state volume.
		StopKeeps:     pb.StopKeeps_STOP_KEEPS_FILES,
		MountsVolumes: server.registry != nil,
		CapacityTotal: server.capacityTotal,
	}, nil
}

// CreateSandbox makes the objects, and returns when the daemon is ready.
func (server *Server) CreateSandbox(ctx context.Context, request *pb.CreateSandboxRequest) (*pb.CreateSandboxResponse, error) {
	name, err := kube.SandboxName(request.GetSandboxId())
	if err != nil {
		return nil, grpcError(err)
	}
	created, err := server.makeObjects(ctx, name, request)
	if err != nil {
		return nil, grpcError(err)
	}
	sandbox, err := server.waitUntilReady(ctx, name, created)
	if err != nil {
		return nil, grpcError(err)
	}

	attached := make([]bool, 0, len(request.GetVolumes()))
	for _, mount := range request.GetVolumes() {
		attached = append(attached, sandbox.HasMount(mount.GetMountPath()))
	}
	return &pb.CreateSandboxResponse{DaemonEndpoint: daemonEndpoint(sandbox), VolumesAttached: attached}, nil
}

// makeObjects creates the Sandbox and its network policy. A repeat of a create
// finds the Sandbox and only checks that it is the same sandbox. It reports
// whether this call made the Sandbox.
func (server *Server) makeObjects(ctx context.Context, name string, request *pb.CreateSandboxRequest) (created bool, err error) {
	unlock := server.idLocks.lock(name)
	defer unlock()
	// A delete has run first if the call was canceled while it waited for the lock.
	if err := ctx.Err(); err != nil {
		return false, err
	}

	sandbox, err := server.client.GetSandbox(ctx, name)
	switch {
	case errors.Is(err, kube.ErrNotFound):
		sandbox, err = server.createSandbox(ctx, request)
		created = true
	case err == nil && !sandbox.CreatedFrom(request):
		return false, status.Error(codes.AlreadyExists, "a sandbox with this sandbox_id exists with another request")
	}
	if err != nil {
		return false, err
	}

	// The policy comes after the Sandbox, because it needs its UID to belong to
	// it. Until it exists the policies of the namespace deny all egress.
	policy, err := kube.BuildNetworkPolicy(sandbox, request)
	if err != nil {
		return false, err
	}
	return created, server.client.CreateNetworkPolicy(ctx, policy)
}

func (server *Server) createSandbox(ctx context.Context, request *pb.CreateSandboxRequest) (*kube.Sandbox, error) {
	// Refuse a request that cannot be honoured before the runner sends volumes.
	if _, err := kube.BuildSandbox(server.settings, request, nil); err != nil {
		return nil, err
	}
	volumes, err := server.findVolumes(ctx, request.GetVolumes())
	if err != nil {
		return nil, err
	}
	sandbox, err := kube.BuildSandbox(server.settings, request, volumes)
	if err != nil {
		return nil, err
	}
	return server.client.CreateSandbox(ctx, sandbox)
}

// waitUntilReady waits for the readiness probe of the daemon. Only the call that
// made the Sandbox refuses for capacity: a repeat is never refused.
func (server *Server) waitUntilReady(ctx context.Context, name string, mayRefuseForCapacity bool) (*kube.Sandbox, error) {
	sandbox, err := server.client.Wait(ctx, name, func(sandbox *kube.Sandbox) (bool, error) {
		switch {
		case sandbox.Finished():
			server.deleteLostSandbox(ctx, name)
			return false, status.Error(codes.Internal, "the sandbox ended while it started")
		case sandbox.Ready():
			return true, nil
		case mayRefuseForCapacity && server.noNodeHasRoom(sandbox):
			return false, server.refuseForCapacity(ctx, name)
		}
		return false, nil
	})
	if errors.Is(err, kube.ErrNotFound) {
		return nil, status.Error(codes.Aborted, "the sandbox was deleted while it started")
	}
	return sandbox, err
}

// noNodeHasRoom is a pod that no node could take for longer than the grace time.
func (server *Server) noNodeHasRoom(sandbox *kube.Sandbox) bool {
	since, unschedulable := sandbox.UnschedulableSince()
	return unschedulable && server.unschedulableGrace > 0 && time.Since(since) > server.unschedulableGrace
}

// refuseForCapacity deletes what the create made, so that a refusal creates nothing.
func (server *Server) refuseForCapacity(ctx context.Context, name string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	if err := server.client.DeleteSandbox(ctx, name); err != nil {
		return err
	}
	if err := server.client.WaitGone(ctx, name); err != nil {
		return err
	}
	return capacityExhausted("no node has room for the sandbox")
}

// GetSandbox returns the state. A sandbox that is unknown, or ended by itself, is GONE.
func (server *Server) GetSandbox(ctx context.Context, request *pb.GetSandboxRequest) (*pb.GetSandboxResponse, error) {
	sandbox, err := server.findLiveSandbox(ctx, request.GetSandboxId())
	if status.Code(err) == codes.NotFound {
		return &pb.GetSandboxResponse{State: pb.SandboxState_SANDBOX_STATE_GONE}, nil
	}
	if err != nil {
		return nil, err
	}
	if sandbox.Suspended() {
		return &pb.GetSandboxResponse{State: pb.SandboxState_SANDBOX_STATE_STOPPED}, nil
	}
	return &pb.GetSandboxResponse{State: pb.SandboxState_SANDBOX_STATE_RUNNING, DaemonEndpoint: daemonEndpoint(sandbox)}, nil
}

// StopSandbox suspends the Sandbox, and returns when the controller has deleted
// the pod, so that the files are on the state volume.
func (server *Server) StopSandbox(ctx context.Context, request *pb.StopSandboxRequest) (*pb.StopSandboxResponse, error) {
	sandbox, err := server.findLiveSandbox(ctx, request.GetSandboxId())
	if err != nil {
		return nil, err
	}
	if err := server.client.PatchSandbox(ctx, sandbox.Name, kube.StopPatch); err != nil {
		return nil, grpcError(notFoundOr(err))
	}
	_, err = server.client.Wait(ctx, sandbox.Name, func(sandbox *kube.Sandbox) (bool, error) {
		return sandbox.PodGone(), nil
	})
	if err != nil {
		return nil, grpcError(notFoundOr(err))
	}
	return &pb.StopSandboxResponse{}, nil
}

// StartSandbox resumes a stopped Sandbox, and returns when the daemon is ready.
// A repeat finds the Sandbox running and waits the same way. It reports FILES
// for a sandbox that a stop came before, until the next stop, and MEMORY for
// one that was never stopped.
func (server *Server) StartSandbox(ctx context.Context, request *pb.StartSandboxRequest) (*pb.StartSandboxResponse, error) {
	sandbox, err := server.findLiveSandbox(ctx, request.GetSandboxId())
	if err != nil {
		return nil, err
	}
	if sandbox.Suspended() {
		if err := server.client.PatchSandbox(ctx, sandbox.Name, kube.StartPatch); err != nil {
			return nil, grpcError(notFoundOr(err))
		}
	}
	// The patch is not applied to the object that was read, so read again.
	sandbox, err = server.client.Wait(ctx, sandbox.Name, func(sandbox *kube.Sandbox) (bool, error) {
		if sandbox.Finished() {
			server.deleteLostSandbox(ctx, sandbox.Name)
			return false, status.Error(codes.NotFound, "the sandbox ended while it started")
		}
		return sandbox.Ready(), nil
	})
	if err != nil {
		return nil, grpcError(notFoundOr(err))
	}

	kept := pb.StopKeeps_STOP_KEEPS_MEMORY
	if sandbox.Kept() {
		kept = pb.StopKeeps_STOP_KEEPS_FILES
	}
	return &pb.StartSandboxResponse{DaemonEndpoint: daemonEndpoint(sandbox), Kept: kept}, nil
}

// DeleteSandbox returns when the Sandbox object is gone. The controller deletes
// the pod, the Service, the state volume and the network policy after it.
// A create that is making objects finishes first, so that it does not make them
// after the delete; a create that waits for the daemon sees the Sandbox go.
func (server *Server) DeleteSandbox(ctx context.Context, request *pb.DeleteSandboxRequest) (*pb.DeleteSandboxResponse, error) {
	name, err := kube.SandboxName(request.GetSandboxId())
	if err != nil {
		return &pb.DeleteSandboxResponse{}, nil // No sandbox has this ID, and an unknown ID succeeds.
	}
	unlock := server.idLocks.lock(name)
	defer unlock()
	if err := server.client.DeleteSandbox(ctx, name); err != nil {
		return nil, grpcError(err)
	}
	if err := server.client.WaitGone(ctx, name); err != nil {
		return nil, grpcError(err)
	}
	return &pb.DeleteSandboxResponse{}, nil
}

// ListSandboxes returns the sandboxes that have all the labels.
func (server *Server) ListSandboxes(ctx context.Context, request *pb.ListSandboxesRequest) (*pb.ListSandboxesResponse, error) {
	selector, possible := kube.ContractLabelSelector(request.GetLabels())
	if !possible {
		return &pb.ListSandboxesResponse{}, nil // No sandbox can have a label that is not valid.
	}
	sandboxes, err := server.client.ListSandboxes(ctx, selector)
	if err != nil {
		return nil, grpcError(err)
	}
	response := &pb.ListSandboxesResponse{}
	for _, sandbox := range sandboxes {
		if sandbox.Finished() {
			server.deleteLostSandbox(ctx, sandbox.Name)
			continue
		}
		state := pb.SandboxState_SANDBOX_STATE_RUNNING
		if sandbox.Suspended() {
			state = pb.SandboxState_SANDBOX_STATE_STOPPED
		}
		response.Sandboxes = append(response.Sandboxes, &pb.SandboxSummary{
			SandboxId: kube.SandboxID(sandbox.Name), State: state, Labels: sandbox.ContractLabels(),
		})
	}
	return response, nil
}

// findLiveSandbox returns the Sandbox of a sandbox ID. It returns NOT_FOUND when
// the sandbox is unknown, or ended by itself: it is lost, and its objects go.
func (server *Server) findLiveSandbox(ctx context.Context, sandboxID string) (*kube.Sandbox, error) {
	name, err := kube.SandboxName(sandboxID)
	if err != nil {
		return nil, status.Error(codes.NotFound, "unknown sandbox")
	}
	sandbox, err := server.client.GetSandbox(ctx, name)
	if errors.Is(err, kube.ErrNotFound) {
		return nil, status.Error(codes.NotFound, "unknown sandbox")
	}
	if err != nil {
		return nil, grpcError(err)
	}
	if sandbox.Finished() {
		server.deleteLostSandbox(ctx, name)
		return nil, status.Error(codes.NotFound, "the sandbox ended by itself")
	}
	return sandbox, nil
}

// deleteLostSandbox deletes a sandbox that ended by itself. It does not wait: the
// sandbox is already reported lost, and a failed delete is tried again by the
// next call that sees the sandbox.
func (server *Server) deleteLostSandbox(ctx context.Context, name string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	if err := server.client.DeleteSandbox(ctx, name); err != nil {
		slog.Warn("delete a sandbox that ended by itself", "sandbox", name, "error", err)
	}
}

// notFoundOr turns the loss of the Sandbox during a call into NOT_FOUND.
func notFoundOr(err error) error {
	if errors.Is(err, kube.ErrNotFound) {
		return status.Error(codes.NotFound, "unknown sandbox")
	}
	return err
}

func daemonEndpoint(sandbox *kube.Sandbox) *pb.DaemonEndpoint {
	if url := sandbox.DaemonURL(); url != "" {
		return &pb.DaemonEndpoint{BaseUrl: url}
	}
	return nil
}
