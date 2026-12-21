package remote

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/n8n-io/sandbox-service/internal/runner/config"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
	"github.com/n8n-io/sandbox-service/internal/runner/runtime/netpolicy"
	"github.com/n8n-io/sandbox-service/internal/runner/runtime/remote/pb"
	"github.com/n8n-io/sandbox-service/internal/sandboxkind"
)

const (
	supportedProtocolVersion = 1

	// runnerIDLabel marks the sandboxes of this runner, for the cleanup at start.
	runnerIDLabel = "runner_id"

	mebibyte = 1 << 20 // 1 MiB, in bytes

	// An attempt that gets no answer in time counts as DEADLINE_EXCEEDED and
	// repeats inside the budget of the call. A create gets longer, because the
	// adapter may pull the image. A repeat of a create in progress waits for its
	// result, so three attempts fit in CreateBudget.
	createAttemptTimeout     = time.Minute
	transitionAttemptTimeout = 30 * time.Second
	// infoBudget is for GetInfo, ListSandboxes and GetSandbox, which answer from memory.
	infoBudget         = 10 * time.Second
	infoAttemptTimeout = 5 * time.Second

	// retryDelay is the wait between attempts: short enough to use the budget,
	// long enough not to flood an adapter that is restarting.
	retryDelay = time.Second
	// prepareRetryDelay is how often Prepare asks again while the adapter is
	// down or refused. Nothing else can run until it succeeds.
	prepareRetryDelay = 10 * time.Second

	// deleteConcurrency is how many sandboxes of an earlier run, or at shutdown,
	// are deleted at once. A runner holds tens of sandboxes, so 16 clears them
	// within the 30 seconds of shutdown, and is a light load for an adapter.
	deleteConcurrency = 16

	daemonPollInterval = 200 * time.Millisecond
	daemonProbeTimeout = 3 * time.Second
)

var (
	errNotPrepared          = errors.New("remote runtime adapter not ready")
	errEndpointHeadersWrong = errors.New("daemon refused the endpoint's headers: the adapter's daemon_endpoint.headers are wrong")
	errEndpointRedirects    = errors.New("daemon redirected the health check: the adapter's daemon_endpoint.base_url or headers are wrong")
	errStoppedDuringStart   = errors.New("sandbox was stopped while it started")
	errAdapterNoKept        = errors.New("adapter reported no kept value for a started sandbox")
	errAdapterState         = errors.New("adapter reported an unknown sandbox state")
)

// sandbox lives in memory only, so a restarted runner can't reach its sandboxes;
// Prepare deletes them.
type sandbox struct {
	// endpoint is nil after a stop.
	endpoint *daemonEndpoint
	// stopGeneration grows when a stop begins and when it ends. A start that began
	// before either does not cache its endpoint.
	stopGeneration int
	// filesLost is set when a start found the files gone. Only the delete is
	// repeated then, never a stop or a start.
	filesLost bool
}

// Runtime runs sandboxes through a runtime adapter.
type Runtime struct {
	client        pb.RemoteRuntimeClient
	connection    *grpc.ClientConn
	runnerID      string
	capacityTotal int32
	resources     *pb.Resources
	image         *pb.Image
	retryDelay    time.Duration
	daemonClient  *http.Client

	readyCh chan struct{}
	info    atomic.Pointer[pb.GetInfoResponse]

	mutex         sync.RWMutex
	sandboxesByID map[string]sandbox
	creatingIDs   map[string]struct{}
	wakes         singleflight.Group
}

var (
	_ runnerruntime.Runtime                = (*Runtime)(nil)
	_ runnerruntime.EndpointHeaderProvider = (*Runtime)(nil)
)

// New connects to the adapter. It does not call it: Prepare does.
func New(runnerCfg *config.Config, cfg Config) (*Runtime, error) {
	tlsConfig, err := cfg.tlsConfig()
	if err != nil {
		return nil, err
	}
	connection, err := grpc.NewClient(cfg.AdapterAddr,
		grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig)),
		grpc.WithPerRPCCredentials(bearerCredentials{token: cfg.AdapterToken}))
	if err != nil {
		return nil, fmt.Errorf("connect to adapter: %w", err)
	}
	runtime := newRuntime(pb.NewRemoteRuntimeClient(connection), runnerCfg, cfg)
	runtime.connection = connection
	return runtime, nil
}

func newRuntime(client pb.RemoteRuntimeClient, runnerCfg *config.Config, cfg Config) *Runtime {
	parts := pinnedImagePattern.FindStringSubmatch(cfg.SandboxImage)
	return &Runtime{
		client:        client,
		runnerID:      runnerCfg.RunnerID,
		capacityTotal: runnerCfg.CapacityTotal,
		resources: &pb.Resources{
			MemoryBytes: cfg.DefaultMemoryMB * mebibyte,
			CpuPercent:  int32(cfg.DefaultCPUPercent), //nolint:gosec // Validated as a small positive number.
			PidsLimit:   int32(cfg.DefaultPidsMax),    //nolint:gosec // Validated as a small positive number.
		},
		image:         &pb.Image{Reference: parts[1], Digest: parts[2]},
		retryDelay:    retryDelay,
		daemonClient:  &http.Client{Transport: runnerruntime.NoProxyTransport, CheckRedirect: runnerruntime.RefuseRedirect, Timeout: daemonProbeTimeout},
		readyCh:       make(chan struct{}),
		sandboxesByID: map[string]sandbox{},
		creatingIDs:   map[string]struct{}{},
	}
}

// Prepare asks the adapter what it can do, and deletes the sandboxes of an
// earlier run of this runner. It repeats until both succeed or ctx ends.
func (r *Runtime) Prepare(ctx context.Context) {
	for {
		err := r.prepare(ctx)
		if err == nil {
			return
		}
		slog.ErrorContext(ctx, "remote runtime: adapter not ready", "error", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(prepareRetryDelay):
		}
	}
}

func (r *Runtime) prepare(ctx context.Context) error {
	info, err := r.getInfo(ctx)
	if err != nil {
		return err
	}
	if err := r.deleteOwnSandboxes(ctx); err != nil {
		return err
	}
	r.info.Store(info)
	close(r.readyCh)
	return nil
}

// getInfo asks the adapter, and refuses one the runner cannot work with.
func (r *Runtime) getInfo(ctx context.Context) (*pb.GetInfoResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, infoBudget)
	defer cancel()
	info, err := callWithRetry(ctx, r, infoAttemptTimeout, r.client.GetInfo, &pb.GetInfoRequest{})
	if err != nil {
		return nil, fmt.Errorf("get adapter info: %w", err)
	}
	if info.GetProtocolVersion() != supportedProtocolVersion {
		return nil, fmt.Errorf("adapter speaks protocol version %d, the runner needs %d", info.GetProtocolVersion(), supportedProtocolVersion)
	}
	if info.GetStopKeeps() == pb.StopKeeps_STOP_KEEPS_UNSPECIFIED {
		return nil, errors.New("adapter did not say what a stop keeps (stop_keeps)")
	}
	return info, nil
}

// Ready reports whether Prepare finished and the adapter answers.
func (r *Runtime) Ready(ctx context.Context) error {
	select {
	case <-r.readyCh:
	default:
		return errNotPrepared
	}
	if _, err := r.getInfo(ctx); err != nil {
		slog.DebugContext(ctx, "remote runtime: adapter check failed", "error", err)
		return errors.New("remote runtime adapter unavailable")
	}
	return nil
}

func (r *Runtime) ReadyCh() <-chan struct{} {
	return r.readyCh
}

// Capacity counts the sandboxes of this runner. The adapter's limit counts, or
// the runner's own when the adapter has none.
func (r *Runtime) Capacity(ctx context.Context) (runnerruntime.Capacity, error) {
	capacity := runnerruntime.Capacity{Total: r.capacityTotal}
	info, err := r.getInfo(ctx)
	if err != nil {
		return capacity, err
	}
	if info.GetCapacityTotal() > 0 {
		capacity.Total = info.GetCapacityTotal()
	}
	summaries, err := r.listOwnSandboxes(ctx)
	capacity.Used = int32(len(summaries)) //nolint:gosec // An adapter does not list 2^31 sandboxes.
	return capacity, err
}

func (r *Runtime) listOwnSandboxes(ctx context.Context) ([]*pb.SandboxSummary, error) {
	ctx, cancel := context.WithTimeout(ctx, infoBudget)
	defer cancel()
	request := &pb.ListSandboxesRequest{Labels: map[string]string{runnerIDLabel: r.runnerID}}
	response, err := callWithRetry(ctx, r, infoAttemptTimeout, r.client.ListSandboxes, request)
	if err != nil {
		return nil, fmt.Errorf("list sandboxes: %w", err)
	}
	// A filter the adapter ignores must not make the runner delete, or count,
	// the sandboxes of others.
	var own []*pb.SandboxSummary
	for _, summary := range response.GetSandboxes() {
		if summary.GetLabels()[runnerIDLabel] == r.runnerID {
			own = append(own, summary)
		}
	}
	return own, nil
}

// deleteOwnSandboxes logs a sandbox it can't delete, and goes on: one stuck
// sandbox must not keep the runner unready.
func (r *Runtime) deleteOwnSandboxes(ctx context.Context) error {
	summaries, err := r.listOwnSandboxes(ctx)
	if err != nil {
		return err
	}
	var deletes errgroup.Group
	deletes.SetLimit(deleteConcurrency)
	for _, summary := range summaries {
		deletes.Go(func() error {
			deleteCtx, cancel := context.WithTimeout(ctx, runnerruntime.TransitionBudget)
			defer cancel()
			if err := r.deleteOnAdapter(deleteCtx, summary.GetSandboxId()); err != nil {
				slog.WarnContext(ctx, "remote runtime: delete sandbox of an earlier run", "sandbox_id", summary.GetSandboxId(), "error", err)
			}
			return nil
		})
	}
	_ = deletes.Wait() // The functions return no error.
	return nil
}

// CreateSandbox returns when the daemon answers. It refuses code sandboxes and
// required volumes, and leaves out optional ones.
func (r *Runtime) CreateSandbox(ctx context.Context, sandboxID string, opts *runnerruntime.CreateOptions) (*runnerruntime.SandboxInfo, error) {
	if opts.Kind() == sandboxkind.Code {
		return nil, runnerruntime.ErrCodeSandboxesUnsupported
	}
	if r.info.Load() == nil {
		return nil, errNotPrepared
	}
	if !r.tryStartCreating(sandboxID) {
		return nil, fmt.Errorf("sandbox %s already exists on this runner", sandboxID)
	}
	defer r.finishCreating(sandboxID)
	var volumesLeftOut map[int]string
	if opts != nil {
		for index, volume := range opts.Volumes {
			if !volume.Optional {
				return nil, runnerruntime.ErrVolumesUnsupported
			}
			if volumesLeftOut == nil {
				volumesLeftOut = map[int]string{}
			}
			volumesLeftOut[index] = runnerruntime.VolumeLeftOutMount
		}
	}

	request := &pb.CreateSandboxRequest{
		SandboxId: sandboxID,
		Kind:      pb.SandboxKind_SANDBOX_KIND_WORKSPACE,
		Image:     r.image,
		Resources: r.resources,
		Egress:    pb.Egress_EGRESS_PUBLIC,
		Labels:    map[string]string{runnerIDLabel: r.runnerID},
	}
	if opts.BlockEgress() {
		request.Egress = pb.Egress_EGRESS_NONE
	} else {
		request.BlockedCidrs = netpolicy.PrivateRangesV4
	}

	ctx, cancel := context.WithTimeout(ctx, runnerruntime.CreateBudget)
	defer cancel()
	endpoint, err := r.createAndWait(ctx, request)
	if err != nil {
		// A refused create made nothing. Any other failure may have, even a
		// create that ran out of budget, so the adapter is told to delete it.
		if !errors.Is(err, runnerruntime.ErrCapacityExhausted) {
			r.deleteAfterFailedCreate(ctx, sandboxID)
		}
		return nil, err
	}
	r.mutex.Lock()
	r.sandboxesByID[sandboxID] = sandbox{endpoint: endpoint}
	r.mutex.Unlock()
	return &runnerruntime.SandboxInfo{ID: sandboxID, Name: sandboxID, VolumesLeftOut: volumesLeftOut}, nil
}

func (r *Runtime) createAndWait(ctx context.Context, request *pb.CreateSandboxRequest) (*daemonEndpoint, error) {
	response, err := callWithRetry(ctx, r, createAttemptTimeout, r.client.CreateSandbox, request)
	if isCapacityRefusal(err) {
		return nil, fmt.Errorf("%w: %w", runnerruntime.ErrCapacityExhausted, err)
	}
	if err != nil {
		return nil, fmt.Errorf("create sandbox: %w", err)
	}
	endpoint, err := parseEndpoint(response.GetDaemonEndpoint())
	if err != nil {
		return nil, err
	}
	return endpoint, r.waitForDaemon(ctx, endpoint)
}

// deleteAfterFailedCreate deletes on a fresh budget: the create may have failed
// because its own ran out.
func (r *Runtime) deleteAfterFailedCreate(ctx context.Context, sandboxID string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), runnerruntime.TransitionBudget)
	defer cancel()
	if err := r.deleteOnAdapter(ctx, sandboxID); err != nil {
		slog.WarnContext(ctx, "remote runtime: delete after a failed create", "sandbox_id", sandboxID, "error", err)
	}
}

func (r *Runtime) waitForDaemon(ctx context.Context, endpoint *daemonEndpoint) error {
	ticker := time.NewTicker(daemonPollInterval)
	defer ticker.Stop()
	var lastResult error
	for {
		status, err := r.probeDaemon(ctx, endpoint)
		switch {
		case err == nil && status == http.StatusOK:
			return nil
		case err == nil && (status == http.StatusUnauthorized || status == http.StatusForbidden):
			return errEndpointHeadersWrong
		case err == nil && status >= http.StatusMultipleChoices && status < http.StatusBadRequest:
			return errEndpointRedirects
		case err == nil:
			lastResult = fmt.Errorf("status %d", status)
		default:
			// The URL is the adapter's internal address, and this error reaches the API.
			lastResult = err
			if urlErr, ok := errors.AsType[*url.Error](err); ok {
				lastResult = urlErr.Err
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("daemon not healthy: %w (last result: %w)", ctx.Err(), lastResult)
		case <-ticker.C:
		}
	}
}

func (r *Runtime) probeDaemon(ctx context.Context, endpoint *daemonEndpoint) (int, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.healthURL(), nil)
	if err != nil {
		return 0, err
	}
	for name, value := range endpoint.headers {
		request.Header.Set(name, value)
	}
	response, err := r.daemonClient.Do(request)
	if err != nil {
		return 0, err
	}
	_ = response.Body.Close()
	return response.StatusCode, nil
}

// GetSandboxInfo has no IP: the runner reaches a sandbox through its endpoint.
// It asks the adapter, so a sandbox that the platform lost is forgotten and
// reported gone.
func (r *Runtime) GetSandboxInfo(ctx context.Context, sandboxID string) (*runnerruntime.SandboxInfo, error) {
	current, found := r.lookup(sandboxID)
	if !found {
		return nil, runnerruntime.ErrSandboxNotFound
	}
	if current.filesLost {
		return nil, r.deleteLostSandbox(ctx, sandboxID)
	}
	if _, err := r.getAdapterSandbox(ctx, sandboxID); err != nil {
		return nil, err
	}
	return &runnerruntime.SandboxInfo{ID: sandboxID, Name: sandboxID}, nil
}

// getAdapterSandbox asks the adapter about a sandbox. NOT_FOUND and GONE mean
// the platform lost it: the runner forgets it and reports it gone.
func (r *Runtime) getAdapterSandbox(ctx context.Context, sandboxID string) (*pb.GetSandboxResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, infoBudget)
	defer cancel()
	response, err := callWithRetry(ctx, r, infoAttemptTimeout, r.client.GetSandbox, &pb.GetSandboxRequest{SandboxId: sandboxID})
	if isNotFound(err) || response.GetState() == pb.SandboxState_SANDBOX_STATE_GONE {
		r.forget(sandboxID)
		return nil, runnerruntime.ErrSandboxNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get sandbox: %w", err)
	}
	return response, nil
}

// DaemonURL has no endpoint after a stop, so it asks the adapter whether the
// sandbox is still there. A running sandbox is not served from here either: every
// return to service goes through EnsureSandboxRunning, which waits for the daemon
// and reports a recovery.
func (r *Runtime) DaemonURL(ctx context.Context, sandboxID string) (string, error) {
	current, found := r.lookup(sandboxID)
	if !found {
		return "", runnerruntime.ErrSandboxNotFound
	}
	if current.filesLost {
		// No call here, so that each request does not start a delete of its own: the
		// wake that follows shares one.
		return "", runnerruntime.ErrSandboxNotRunning
	}
	if current.endpoint != nil {
		return current.endpoint.baseURL, nil
	}
	response, err := r.getAdapterSandbox(ctx, sandboxID)
	if errors.Is(err, runnerruntime.ErrSandboxNotFound) {
		return "", err
	}
	if err != nil {
		slog.WarnContext(ctx, "remote runtime: get sandbox for a request failed", "sandbox_id", sandboxID, "error", err)
		// The sentinel stands for "the adapter cannot be reached": the proxy answers
		// 503 and the client retries, and the adapter's address and error text stay
		// out of the response.
		return "", fmt.Errorf("%w: %w", runnerruntime.ErrSandboxNetworkUnavailable, err)
	}
	switch response.GetState() {
	case pb.SandboxState_SANDBOX_STATE_RUNNING, pb.SandboxState_SANDBOX_STATE_STOPPED:
		return "", runnerruntime.ErrSandboxNotRunning
	}
	return "", errAdapterState
}

// StopSandbox deletes the sandbox when a stop keeps nothing, so a later request
// finds it gone and n8n creates a new one.
func (r *Runtime) StopSandbox(ctx context.Context, sandboxID string) error {
	current, found := r.lookup(sandboxID)
	if !found {
		return runnerruntime.ErrSandboxNotFound
	}
	if current.filesLost {
		return r.deleteLostSandbox(ctx, sandboxID)
	}
	if r.info.Load().GetStopKeeps() == pb.StopKeeps_STOP_KEEPS_NOTHING {
		return r.DeleteSandbox(ctx, sandboxID)
	}
	// The endpoint goes first, and the call runs without the caller's cancellation:
	// a stop that the adapter applies but reports as failed must not leave a
	// cached endpoint that no longer works. The next request wakes the sandbox.
	r.markStopped(sandboxID)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), runnerruntime.TransitionBudget)
	defer cancel()
	// A request during the call can wake the sandbox, because the adapter still
	// runs it, and cache an endpoint that the stop then kills. So clear it again
	// when the call ends, whatever its result.
	defer r.markStopped(sandboxID)
	_, err := callWithRetry(ctx, r, transitionAttemptTimeout, r.client.StopSandbox, &pb.StopSandboxRequest{SandboxId: sandboxID})
	if isNotFound(err) {
		r.forget(sandboxID)
		return runnerruntime.ErrSandboxNotFound
	}
	if err != nil {
		return fmt.Errorf("stop sandbox: %w", err)
	}
	return nil
}

// EnsureSandboxRunning shares one start between the requests that arrive during
// it, so a burst after a recovery is told once.
func (r *Runtime) EnsureSandboxRunning(ctx context.Context, sandboxID string) (runnerruntime.WakeResult, error) {
	result, err, _ := r.wakes.Do(sandboxID, func() (any, error) {
		// One caller hanging up must not fail the others.
		startCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), runnerruntime.TransitionBudget)
		defer cancel()
		return r.startSandbox(startCtx, sandboxID)
	})
	wake, _ := result.(runnerruntime.WakeResult)
	return wake, err
}

func (r *Runtime) startSandbox(ctx context.Context, sandboxID string) (runnerruntime.WakeResult, error) {
	current, found := r.lookup(sandboxID)
	if !found {
		return runnerruntime.WakeResult{}, runnerruntime.ErrSandboxNotFound
	}
	if current.filesLost {
		return runnerruntime.WakeResult{}, r.deleteLostSandbox(ctx, sandboxID)
	}
	response, err := callWithRetry(ctx, r, transitionAttemptTimeout, r.client.StartSandbox, &pb.StartSandboxRequest{SandboxId: sandboxID})
	if isNotFound(err) {
		r.forget(sandboxID)
		return runnerruntime.WakeResult{}, runnerruntime.ErrSandboxNotFound
	}
	if err != nil {
		return runnerruntime.WakeResult{}, fmt.Errorf("start sandbox: %w", err)
	}
	// The values of StopKeeps grow with what a stop keeps.
	kept, expected := response.GetKept(), r.info.Load().GetStopKeeps()
	if kept == pb.StopKeeps_STOP_KEEPS_UNSPECIFIED {
		return runnerruntime.WakeResult{}, errAdapterNoKept
	}
	if kept == pb.StopKeeps_STOP_KEEPS_NOTHING && expected != kept {
		// The files are gone. Report the sandbox gone, so n8n creates a new one
		// instead of finding a blank one. The mark makes every later call repeat the
		// delete until it works: a later stop and start can report FILES for the
		// blank sandbox.
		r.markFilesLost(sandboxID)
		return runnerruntime.WakeResult{}, r.deleteLostSandbox(ctx, sandboxID)
	}
	// Less than expected is a crash recovery: the files are intact, the processes
	// gone. It counts even when the wake fails below, so the proxy records it.
	wake := runnerruntime.WakeResult{Recovered: kept < expected}
	endpoint, err := parseEndpoint(response.GetDaemonEndpoint())
	if err != nil {
		return wake, err
	}
	if err := r.waitForDaemon(ctx, endpoint); err != nil {
		return wake, err
	}
	return wake, r.cacheEndpoint(sandboxID, endpoint, current.stopGeneration)
}

// DeleteSandbox deletes a sandbox, within TransitionBudget and without the
// caller's cancellation, so a caller that hangs up cannot leave it half done.
func (r *Runtime) DeleteSandbox(ctx context.Context, sandboxID string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), runnerruntime.TransitionBudget)
	defer cancel()
	if err := r.deleteOnAdapter(ctx, sandboxID); err != nil {
		return err
	}
	r.forget(sandboxID)
	return nil
}

// deleteLostSandbox repeats the delete of a sandbox whose files are lost. It
// returns ErrSandboxNotFound when the delete worked, and the delete's error
// when it did not.
func (r *Runtime) deleteLostSandbox(ctx context.Context, sandboxID string) error {
	if err := r.DeleteSandbox(ctx, sandboxID); err != nil {
		return err
	}
	return runnerruntime.ErrSandboxNotFound
}

// deleteOnAdapter deletes a sandbox; the adapter succeeds for an unknown one.
func (r *Runtime) deleteOnAdapter(ctx context.Context, sandboxID string) error {
	if _, err := callWithRetry(ctx, r, transitionAttemptTimeout, r.client.DeleteSandbox, &pb.DeleteSandboxRequest{SandboxId: sandboxID}); err != nil {
		return fmt.Errorf("delete sandbox: %w", err)
	}
	return nil
}

// Shutdown deletes the runner's sandboxes: it keeps no record of them after a restart.
func (r *Runtime) Shutdown(ctx context.Context) {
	if err := r.deleteOwnSandboxes(ctx); err != nil {
		slog.WarnContext(ctx, "remote runtime: delete sandboxes at shutdown", "error", err)
	}
	if r.connection != nil {
		_ = r.connection.Close()
	}
}

// FindEndpointHeaders returns the headers of the cached endpoint only while its
// URL is baseURL: a wake replaces the endpoint, and its headers must not reach
// the URL of an older one.
func (r *Runtime) FindEndpointHeaders(sandboxID, baseURL string) map[string]string {
	current, found := r.lookup(sandboxID)
	if !found || current.filesLost || current.endpoint == nil || current.endpoint.baseURL != baseURL {
		return nil
	}
	return current.endpoint.headers
}

// tryStartCreating marks the create of sandboxID as in flight. It fails for an
// ID that exists or is being created: a second create would reach a sandbox
// that already exists.
func (r *Runtime) tryStartCreating(sandboxID string) bool {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	_, exists := r.sandboxesByID[sandboxID]
	_, creating := r.creatingIDs[sandboxID]
	if exists || creating {
		return false
	}
	r.creatingIDs[sandboxID] = struct{}{}
	return true
}

// finishCreating ends the in-flight create of sandboxID, whatever its result.
func (r *Runtime) finishCreating(sandboxID string) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	delete(r.creatingIDs, sandboxID)
}

// markStopped drops the endpoint and advances stopGeneration.
func (r *Runtime) markStopped(sandboxID string) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	if current, found := r.sandboxesByID[sandboxID]; found {
		current.endpoint = nil
		current.stopGeneration++
		r.sandboxesByID[sandboxID] = current
	}
}

// markFilesLost marks a sandbox whose files a stop lost; see sandbox.filesLost.
func (r *Runtime) markFilesLost(sandboxID string) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	if current, found := r.sandboxesByID[sandboxID]; found {
		current.filesLost = true
		r.sandboxesByID[sandboxID] = current
	}
}

// cacheEndpoint keeps the endpoint of a start, unless the sandbox was forgotten
// or stopped since the start began, when stopGeneration was startStopGeneration.
func (r *Runtime) cacheEndpoint(sandboxID string, endpoint *daemonEndpoint, startStopGeneration int) error {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	current, found := r.sandboxesByID[sandboxID]
	if !found {
		return runnerruntime.ErrSandboxNotFound
	}
	if current.stopGeneration != startStopGeneration {
		return errStoppedDuringStart
	}
	current.endpoint = endpoint
	r.sandboxesByID[sandboxID] = current
	return nil
}

func (r *Runtime) forget(sandboxID string) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	delete(r.sandboxesByID, sandboxID)
}

func (r *Runtime) lookup(sandboxID string) (sandbox, bool) {
	r.mutex.RLock()
	defer r.mutex.RUnlock()
	current, found := r.sandboxesByID[sandboxID]
	return current, found
}
