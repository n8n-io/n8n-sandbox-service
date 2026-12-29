package firecracker

// Random operation sequences against the runtime's per-sandbox lifecycle
// (create, stop, wake, delete, guest death), with host and Firecracker API
// failures injected. The fakes below also play the host: they know which
// microVMs are alive in which slot, which proxy ports are bound, and which
// snapshots still match their rootfs. After each step checkInvariants compares
// that with what the runtime believes. Each check names the code or comment it
// comes from.
//
// Everything runs on one goroutine. Concurrent steps are left out on purpose:
// beginTransition polls on a 50 ms ticker and the exit watcher runs on its own
// goroutine, so the interleavings would not be reproducible for a given input.
// Process exits are therefore delivered by the test: a runner kill queues its
// exit and a later step delivers it, which is how an old incarnation's exit
// arrives after a new one has started.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/n8n-io/sandbox-service/internal/metrics"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
	fcnetwork "github.com/n8n-io/sandbox-service/internal/runner/runtime/firecracker.ee/network"
)

const (
	lifecycleSlots = 2
	// Three sandboxes on two slots, so capacity runs out and slots change hands.
	lifecycleSandboxCount = 3
	// Each step is four bytes: operation, sandbox, two faults.
	lifecycleStepBytes = 4
	lifecycleMaxSteps  = 48
)

var lifecycleSandboxIDs = [lifecycleSandboxCount]string{"sandbox-aaaaaaaa", "sandbox-bbbbbbbb", "sandbox-cccccccc"}

var errInjectedFault = errors.New("injected fault")

type lifecycleOp uint8

const (
	opCreate lifecycleOp = iota
	opCreateWithoutEgress
	opStop
	opWake
	opDelete
	opGuestDeath
	opDeliverExits
	opPrewireSlot
	lifecycleOpKinds
)

var lifecycleOpNames = [lifecycleOpKinds]string{"create", "create(egress none)", "stop", "wake", "delete", "guest death", "deliver exits of killed microVMs", "prewire slot"}

// lifecycleFault makes every call of one kind fail for the duration of one step.
type lifecycleFault uint8

const (
	faultNone lifecycleFault = iota
	faultPrepareJail
	faultSetupNetwork
	faultBlockEgress
	faultCleanupHost
	faultClearSlotNetwork
	faultHostNAT
	faultStartJailer
	faultSocketMissing
	faultCloneRootfs
	faultCloneGoldenSnapshot
	faultLoadSnapshot
	faultColdBoot
	faultStartProxy
	faultProbeDaemon
	faultPauseVM
	faultCreateSnapshot
	faultResumeVM
	faultCheckTemplateKernel
	faultLoadBootParams
	lifecycleFaultKinds
)

var lifecycleFaultNames = [lifecycleFaultKinds]string{
	"none", "prepare jail", "setup network", "block egress", "cleanup host", "clear slot network", "host NAT",
	"start jailer", "socket missing", "clone rootfs", "clone golden snapshot", "load snapshot", "cold boot",
	"start proxy", "probe daemon", "pause vm", "create snapshot", "resume vm", "check template kernel", "load boot params",
}

type lifecycleStep struct {
	op      lifecycleOp
	sandbox int
	faults  [2]lifecycleFault
}

func (step lifecycleStep) String() string {
	text := fmt.Sprintf("%s sandbox %d", lifecycleOpNames[step.op], step.sandbox)
	for _, fault := range step.faults {
		if fault != faultNone {
			text += " [fail: " + lifecycleFaultNames[fault] + "]"
		}
	}
	return text
}

func decodeLifecycleSteps(data []byte) []lifecycleStep {
	var steps []lifecycleStep
	for len(data) >= lifecycleStepBytes && len(steps) < lifecycleMaxSteps {
		steps = append(steps, lifecycleStep{
			op:      lifecycleOp(data[0] % uint8(lifecycleOpKinds)),
			sandbox: int(data[1]) % lifecycleSandboxCount,
			faults:  [2]lifecycleFault{decodeLifecycleFault(data[2]), decodeLifecycleFault(data[3])},
		})
		data = data[lifecycleStepBytes:]
	}
	return steps
}

// decodeLifecycleFault leaves most bytes without a fault, so sequences make
// progress between the failures.
func decodeLifecycleFault(value byte) lifecycleFault {
	kind := int(value) % (3 * int(lifecycleFaultKinds))
	if kind >= int(lifecycleFaultKinds) {
		return faultNone
	}
	return lifecycleFault(kind)
}

func encodeLifecycleSteps(steps ...lifecycleStep) []byte {
	var data []byte
	for _, step := range steps {
		data = append(data, byte(step.op), byte(step.sandbox), byte(step.faults[0]), byte(step.faults[1]))
	}
	return data
}

func stepOf(op lifecycleOp, sandbox int, faults ...lifecycleFault) lifecycleStep {
	step := lifecycleStep{op: op, sandbox: sandbox}
	copy(step.faults[:], faults)
	return step
}

type scriptKind struct {
	fault lifecycleFault
	slot  int
}

// lifecycleVM is the fake microVM. It implements process.
type lifecycleVM struct {
	harness *lifecycleHarness
	state   *sandboxState
	slot    int
	onExit  func(error)
	// startGeneration is the generation the runtime captured for its exit callback.
	startGeneration uint64
	paused          bool
	killed          bool
	exited          bool
}

func (vm *lifecycleVM) Kill() error {
	harness := vm.harness
	if vm.exited {
		return os.ErrProcessDone
	}
	// crash.go and teardownRunningVM: whoever takes the handles owns the kill.
	harness.expect(!vm.killed, "microVM of %s killed twice", vm.state.id)
	// teardownRunningVM: the generation is bumped before the process is killed.
	harness.rt.mu.Lock()
	generation := vm.state.generation
	harness.rt.mu.Unlock()
	harness.expect(generation != vm.startGeneration, "microVM of %s killed without raising the generation first", vm.state.id)
	vm.killed = true
	delete(harness.liveVMsBySlot, vm.slot)
	harness.pendingExits = append(harness.pendingExits, vm.onExit)
	return nil
}

type lifecycleProxy struct {
	harness *lifecycleHarness
	address string
}

func (proxy *lifecycleProxy) Stop() error {
	delete(proxy.harness.boundProxiesByAddress, proxy.address)
	return nil
}

type lifecycleHarness struct {
	t   *testing.T
	rt  *Runtime
	rec *metrics.RunnerRecorder

	armed [2]lifecycleFault
	// violations are recorded by the fakes while the runtime runs and reported after the step.
	violations []string
	history    []string

	scriptKindsByText     map[string]scriptKind
	liveVMsBySlot         map[int]*lifecycleVM
	boundProxiesByAddress map[string]string
	pendingExits          []func(error)
	// snapshotMatchesRootfsByID is true from the moment a snapshot is taken of a
	// paused guest (or cloned from the golden one) until a guest runs again.
	snapshotMatchesRootfsByID map[string]bool
	injectedDeaths            int
	restores, coldBoots       int
	pauses                    int
	// deleteFailedByID marks a sandbox whose delete failed since it was created.
	deleteFailedByID map[string]bool
}

func newLifecycleHarness(t *testing.T) *lifecycleHarness {
	t.Helper()
	rt := testRuntimeT(t, lifecycleSlots)
	stubCreateDeps(rt)
	rec := metrics.NewRunnerRecorder(true)
	rt.SetMetricsRecorder(rec)
	harness := &lifecycleHarness{
		t:                         t,
		rt:                        rt,
		rec:                       rec,
		scriptKindsByText:         make(map[string]scriptKind),
		liveVMsBySlot:             make(map[int]*lifecycleVM),
		boundProxiesByAddress:     make(map[string]string),
		snapshotMatchesRootfsByID: make(map[string]bool),
		deleteFailedByID:          make(map[string]bool),
	}
	for slot := range lifecycleSlots {
		harness.scriptKindsByText[fcnetwork.SetupScript(slot, rt.config.HostTapDeviceName, rt.config.HostTapIPCIDR, rt.config.GuestIP, strconv.Itoa(slotJailerID(slot)))] = scriptKind{faultSetupNetwork, slot}
		harness.scriptKindsByText[fcnetwork.BlockEgressScript(slot, rt.config.HostTapDeviceName)] = scriptKind{faultBlockEgress, slot}
		harness.scriptKindsByText[fcnetwork.CleanupScript(slot)] = scriptKind{faultClearSlotNetwork, slot}
	}
	_ = fcnetwork.EnsureHostNAT(context.Background(), func(_ context.Context, _ string, args ...string) error {
		harness.scriptKindsByText[args[len(args)-1]] = scriptKind{fault: faultHostNAT, slot: -1}
		return nil
	})
	harness.installFakes()
	return harness
}

func (h *lifecycleHarness) expect(condition bool, format string, args ...any) { //nolint:revive // An assertion: the condition is the value checked.
	if !condition {
		h.violations = append(h.violations, fmt.Sprintf(format, args...))
	}
}

func (h *lifecycleHarness) failing(fault lifecycleFault) bool {
	return h.armed[0] == fault || h.armed[1] == fault
}

// sandboxIDNamedIn finds the sandbox whose jail an API socket path or a host
// script names.
func (h *lifecycleHarness) sandboxIDNamedIn(socketPathOrScript string) (string, bool) {
	for _, sandboxID := range lifecycleSandboxIDs {
		if strings.Contains(socketPathOrScript, "sandbox-"+shortID(sandboxID)) {
			return sandboxID, true
		}
	}
	return "", false
}

func (h *lifecycleHarness) liveVMOf(sandboxID string) *lifecycleVM {
	for _, vm := range h.liveVMsBySlot {
		if vm.state.id == sandboxID {
			return vm
		}
	}
	return nil
}

func (h *lifecycleHarness) installFakes() {
	deps := &h.rt.deps
	deps.run = func(_ context.Context, _ string, args ...string) error {
		script := args[len(args)-1]
		kind, known := h.scriptKindsByText[script]
		switch {
		case known:
		case strings.Contains(script, "mount --bind"):
			kind.fault = faultPrepareJail
			// mount --bind fails on a missing source, as after a failed delete.
			sandboxID, _ := h.sandboxIDNamedIn(script)
			if _, err := os.Stat(sandboxSnapshotMemPath(sandboxDataDir(h.rt.runnerConfig.DataDir, sandboxID))); err != nil {
				return err
			}
		case strings.Contains(script, "umount -l"):
			kind.fault = faultCleanupHost
		}
		if kind.fault != faultNone && h.failing(kind.fault) {
			return errInjectedFault
		}
		// slotState: the wired flag goes false only when a teardown deletes the
		// namespace, "so nothing rebuilds a namespace a live microVM is still in".
		// A teardown kills the microVM before it clears the namespace.
		if kind.fault == faultSetupNetwork || kind.fault == faultClearSlotNetwork {
			h.expect(h.liveVMsBySlot[kind.slot] == nil, "slot %d namespace rebuilt or deleted under a live microVM (script kind %q)", kind.slot, lifecycleFaultNames[kind.fault])
		}
		return nil
	}
	deps.start = func(_ context.Context, onExit func(error), _ string, args ...string) (process, error) {
		if h.failing(faultStartJailer) {
			return nil, errInjectedFault
		}
		vmID, netnsPath := argAfter(args, "--id"), argAfter(args, "--netns")
		slot := -1
		for candidate := range lifecycleSlots {
			if fcnetwork.NetnsName(candidate) == filepath.Base(netnsPath) {
				slot = candidate
			}
		}
		var state *sandboxState
		h.rt.mu.Lock()
		for _, sandboxID := range lifecycleSandboxIDs {
			if tracked := h.rt.sandboxes[sandboxID]; tracked != nil && tracked.vmID == vmID {
				state = tracked
			}
		}
		h.rt.mu.Unlock()
		if state == nil || slot < 0 {
			h.expect(false, "microVM %s started for no tracked sandbox or no slot (%s)", vmID, netnsPath)
			return nil, errInjectedFault
		}
		// A slot has one owner at most.
		h.expect(h.liveVMsBySlot[slot] == nil, "slot %d already has a live microVM when one starts for %s", slot, state.id)
		h.rt.mu.Lock()
		generation := state.generation
		h.rt.mu.Unlock()
		vm := &lifecycleVM{harness: h, state: state, slot: slot, onExit: onExit, startGeneration: generation}
		h.liveVMsBySlot[slot] = vm
		return vm, nil
	}
	deps.pathExists = func(path string) bool {
		return !h.failing(faultSocketMissing) || !strings.HasSuffix(path, "firecracker.socket")
	}
	deps.cloneRootfs = func(context.Context, string, string) error {
		if h.failing(faultCloneRootfs) {
			return errInjectedFault
		}
		return nil
	}
	cloneGolden := deps.cloneGoldenSnapshot
	deps.cloneGoldenSnapshot = func(ctx context.Context, memPath, statePath, dataDir string) error {
		if h.failing(faultCloneGoldenSnapshot) {
			return errInjectedFault
		}
		h.snapshotMatchesRootfsByID[filepath.Base(dataDir)] = true
		return cloneGolden(ctx, memPath, statePath, dataDir)
	}
	// withVM is what Firecracker would answer on an API socket whose microVM is gone.
	withVM := func(socketPath string) (*lifecycleVM, string, error) {
		sandboxID, _ := h.sandboxIDNamedIn(socketPath)
		vm := h.liveVMOf(sandboxID)
		if vm == nil {
			return nil, sandboxID, errors.New("no microVM behind the API socket")
		}
		return vm, sandboxID, nil
	}
	deps.pauseVM = func(_ context.Context, socketPath string) error {
		vm, _, err := withVM(socketPath)
		if err != nil || h.failing(faultPauseVM) {
			return errors.Join(err, errInjectedFault)
		}
		vm.paused = true
		h.pauses++
		return nil
	}
	deps.resumeVM = func(_ context.Context, socketPath string) error {
		vm, _, err := withVM(socketPath)
		if err != nil || h.failing(faultResumeVM) {
			return errors.Join(err, errInjectedFault)
		}
		vm.paused = false
		return nil
	}
	deps.createSnapshot = func(_ context.Context, socketPath string) error {
		vm, sandboxID, err := withVM(socketPath)
		if err != nil || h.failing(faultCreateSnapshot) {
			return errors.Join(err, errInjectedFault)
		}
		// StopSandbox: "Taken from a paused guest, so this snapshot and the rootfs
		// describe the same moment."
		h.expect(vm.paused, "snapshot of %s taken from a guest that was not paused", sandboxID)
		h.snapshotMatchesRootfsByID[sandboxID] = true
		return nil
	}
	deps.loadSnapshot = func(_ context.Context, socketPath string, _ Config) error {
		_, sandboxID, err := withVM(socketPath)
		if err != nil {
			return err
		}
		// sandboxState.mustColdBoot: restoring a snapshot that no longer matches
		// the rootfs "corrupts it silently".
		h.expect(h.snapshotMatchesRootfsByID[sandboxID], "%s restored from a snapshot that does not match its rootfs", sandboxID)
		// The guest may have resumed even when the call reports a failure.
		h.snapshotMatchesRootfsByID[sandboxID] = false
		h.restores++
		if h.failing(faultLoadSnapshot) {
			return errInjectedFault
		}
		return nil
	}
	deps.coldBoot = func(_ context.Context, socketPath string, _ *bootParams) error {
		_, sandboxID, err := withVM(socketPath)
		if err != nil {
			return err
		}
		h.snapshotMatchesRootfsByID[sandboxID] = false
		h.coldBoots++
		if h.failing(faultColdBoot) {
			return errInjectedFault
		}
		return nil
	}
	deps.checkTemplateKernel = func(string) error {
		if h.failing(faultCheckTemplateKernel) {
			return errInjectedFault
		}
		return nil
	}
	deps.loadBootParams = func(string) (*bootParams, error) {
		if h.failing(faultLoadBootParams) {
			return nil, errInjectedFault
		}
		params := testBootParams(h.rt.config)
		return &params, nil
	}
	deps.newProxy = func(_ context.Context, sandboxID, listenAddr, _, _ string) (daemonProxy, error) {
		if h.failing(faultStartProxy) {
			return nil, errInjectedFault
		}
		// runtime.go cleanupOnError: the proxy port "is per-slot and freed by the Stop
		// that teardown performs on every handle it claims".
		owner, bound := h.boundProxiesByAddress[listenAddr]
		h.expect(!bound, "proxy address %s of %s is still bound by %s", listenAddr, sandboxID, owner)
		h.boundProxiesByAddress[listenAddr] = sandboxID
		return &lifecycleProxy{harness: h, address: listenAddr}, nil
	}
	deps.probeDaemon = func(context.Context, string) error {
		if h.failing(faultProbeDaemon) {
			return errInjectedFault
		}
		return nil
	}
}

func argAfter(args []string, flag string) string {
	index := slices.Index(args, flag)
	if index < 0 || index+1 >= len(args) {
		return ""
	}
	return args[index+1]
}

type sandboxView struct {
	state                          *sandboxState
	running, stopped, mustColdBoot bool
	slot                           int
	transition                     sandboxTransition
	hasProcess, hasProxy           bool
	netnsName, daemonURL           string
}

func (h *lifecycleHarness) view(sandboxID string) (sandboxView, bool) {
	h.rt.mu.Lock()
	defer h.rt.mu.Unlock()
	state, tracked := h.rt.sandboxes[sandboxID]
	if !tracked {
		return sandboxView{}, false
	}
	return sandboxView{
		state: state, running: state.running, stopped: state.stopped, mustColdBoot: state.mustColdBoot,
		slot: state.slot, transition: state.transition, hasProcess: state.process != nil, hasProxy: state.proxy != nil,
		netnsName: state.netnsName, daemonURL: state.daemonURL,
	}, true
}

func (h *lifecycleHarness) slotOwners() [lifecycleSlots]string {
	h.rt.mu.Lock()
	defer h.rt.mu.Unlock()
	var owners [lifecycleSlots]string
	for slot := range h.rt.slots {
		owners[slot] = h.rt.slots[slot].sandboxID
	}
	return owners
}

func (h *lifecycleHarness) occupiedSlots() int {
	occupied := 0
	for _, owner := range h.slotOwners() {
		if owner != "" {
			occupied++
		}
	}
	return occupied
}

// apply runs one step and checks the result of the operation against the
// state it started from.
func (h *lifecycleHarness) apply(step lifecycleStep) {
	h.history = append(h.history, step.String())
	h.armed = step.faults
	defer func() { h.armed = [2]lifecycleFault{} }()

	ctx := context.Background()
	sandboxID := lifecycleSandboxIDs[step.sandbox]
	before, trackedBefore := h.view(sandboxID)
	faultFree := step.faults == [2]lifecycleFault{}
	hadFreeSlot := h.occupiedSlots() < lifecycleSlots

	switch step.op {
	case opCreate, opCreateWithoutEgress:
		var opts *runnerruntime.CreateOptions
		if step.op == opCreateWithoutEgress {
			opts = &runnerruntime.CreateOptions{Egress: runnerruntime.EgressNone}
		}
		info, err := h.rt.CreateSandbox(ctx, sandboxID, opts)
		after, trackedAfter := h.view(sandboxID)
		switch {
		case trackedBefore:
			// reserveSandbox: a sandbox this runner holds is refused and left alone.
			h.expect(err != nil && trackedAfter && after.state == before.state, "create of a tracked sandbox: err=%v, state replaced=%v", err, after.state != before.state)
		case err == nil:
			h.expect(info != nil && info.ID == sandboxID, "create returned info %+v", info)
			h.expect(trackedAfter && after.running && after.mustColdBoot, "created sandbox: running=%v mustColdBoot=%v (startGuest pins every activation)", after.running, after.mustColdBoot)
		default:
			// CreateSandbox: a failed create releases its slot even when cleanup fails.
			h.expect(!trackedAfter, "failed create (%v) left the sandbox tracked", err)
			if faultFree && hadFreeSlot {
				h.expect(false, "create failed without a fault and with a free slot: %v", err)
			}
			if faultFree && !hadFreeSlot {
				h.expect(errors.Is(err, runnerruntime.ErrCapacityExhausted), "create with no free slot failed with %v, want ErrCapacityExhausted", err)
			}
		}

	case opStop:
		err := h.rt.StopSandbox(ctx, sandboxID)
		after, _ := h.view(sandboxID)
		switch {
		case !trackedBefore:
			h.expect(errors.Is(err, runnerruntime.ErrSandboxNotFound), "stop of an untracked sandbox: %v", err)
		case before.stopped:
			// StopSandbox: a stopped sandbox is a no-op.
			pausesBefore := h.pauses
			h.expect(err == nil && after == before && h.pauses == pausesBefore, "stop of a stopped sandbox: err=%v", err)
		case !before.running:
			h.expect(errors.Is(err, runnerruntime.ErrSandboxNotRunning), "stop of a sandbox in failed delete: %v", err)
		default:
			h.expect(!faultFree || err == nil, "stop failed without a fault: %v", err)
			if err == nil {
				h.expect(after.stopped && !after.running && after.slot == -1 && !after.mustColdBoot, "clean stop left %+v (a clean stop clears the pin and frees the slot)", after)
			}
			h.expectReleasedSlotUnwired(before, after)
		}

	case opWake:
		restoresBefore, coldBootsBefore := h.restores, h.coldBoots
		result, err := h.rt.EnsureSandboxRunning(ctx, sandboxID)
		after, _ := h.view(sandboxID)
		switch {
		case !trackedBefore:
			h.expect(errors.Is(err, runnerruntime.ErrSandboxNotFound), "wake of an untracked sandbox: %v", err)
		case before.running:
			h.expect(err == nil && !result.Recovered && after == before, "wake of a running sandbox: err=%v recovered=%v", err, result.Recovered)
		case !before.stopped:
			h.expect(errors.Is(err, runnerruntime.ErrSandboxNotRunning), "wake of a sandbox in failed delete: %v", err)
		case !hadFreeSlot:
			h.expect(err != nil && after == before, "wake with no free slot: err=%v", err)
		default:
			// A failed delete removes the data dir, so the jail has nothing to mount.
			h.expect(!h.deleteFailedByID[sandboxID] || err != nil, "woke after a failed delete")
			h.expect(!faultFree || h.deleteFailedByID[sandboxID] || err == nil, "wake failed without a fault: %v", err)
			if err == nil {
				// ensureSandboxRunningOnce: a recovery is a cold boot, and only a pinned sandbox gets one.
				h.expect(result.Recovered == before.mustColdBoot, "recovered=%v, want mustColdBoot before the wake (%v)", result.Recovered, before.mustColdBoot)
				h.expect(after.running && !after.stopped && after.slot >= 0 && after.mustColdBoot, "woken sandbox: %+v", after)
			}
			// startGuest: the pin picks the cold boot; without it the snapshot is restored.
			h.expect(err != nil || (h.restores > restoresBefore) == !before.mustColdBoot, "wake restored=%v with mustColdBoot=%v", h.restores > restoresBefore, before.mustColdBoot)
			h.expect(err != nil || (h.coldBoots > coldBootsBefore) == before.mustColdBoot, "wake cold booted=%v with mustColdBoot=%v", h.coldBoots > coldBootsBefore, before.mustColdBoot)
		}

	case opDelete:
		err := h.rt.DeleteSandbox(ctx, sandboxID)
		after, trackedAfter := h.view(sandboxID)
		switch {
		case !trackedBefore:
			h.expect(errors.Is(err, runnerruntime.ErrSandboxNotFound), "delete of an untracked sandbox: %v", err)
		case err == nil:
			h.expect(!trackedAfter, "successful delete left the sandbox tracked")
		default:
			// deleteSandbox: a failed delete keeps the sandbox, and its slot, for a retry.
			h.deleteFailedByID[sandboxID] = true
			h.expect(trackedAfter && after.transition == transitionNone && after.slot == before.slot, "failed delete: tracked=%v transition=%d slot %d -> %d", trackedAfter, after.transition, before.slot, after.slot)
		}
		h.expect(!faultFree || err == nil || !trackedBefore, "delete failed without a fault: %v", err)
		h.expectReleasedSlotUnwired(before, after)

	case opGuestDeath:
		vm := h.liveVMOf(sandboxID)
		if vm == nil {
			h.history[len(h.history)-1] += " (no live microVM, skipped)"
			break
		}
		vm.exited = true
		delete(h.liveVMsBySlot, vm.slot)
		h.injectedDeaths++
		vm.onExit(errors.New("signal: killed"))
		after, _ := h.view(sandboxID)
		// crash.go: left "stopped, holding no slot, and still pinned to mustColdBoot",
		// "even when host cleanup leaves a mount or a netns behind".
		h.expect(after.stopped && !after.running && after.slot == -1 && after.mustColdBoot, "after a guest death: %+v", after)
		h.expectReleasedSlotUnwired(before, after)

	case opDeliverExits:
		pending := h.pendingExits
		h.pendingExits = nil
		for _, onExit := range pending {
			onExit(errors.New("signal: killed"))
		}
		after, trackedAfter := h.view(sandboxID)
		h.expect(trackedAfter == trackedBefore && after == before, "exits of killed microVMs changed %s", sandboxID)

	case opPrewireSlot:
		// What wireSlots does to a free slot: build it without a sandbox.
		slot := step.sandbox % lifecycleSlots
		if h.slotOwners()[slot] == "" {
			if err := h.rt.setupNetwork(ctx, slot, false); err == nil {
				h.expect(h.rt.slots[slot].wired.Load(), "slot %d built but not wired", slot)
			}
		}
	}
}

// expectReleasedSlotUnwired: network_wirer.go clearSlotNetwork, and the README:
// "Teardown marks its slot unwired". Nothing rebuilds a slot in the middle of a step.
func (h *lifecycleHarness) expectReleasedSlotUnwired(before, after sandboxView) {
	if before.slot < 0 || after.slot == before.slot {
		return
	}
	if h.slotOwners()[before.slot] == "" {
		h.expect(!h.rt.slots[before.slot].wired.Load(), "slot %d released by a teardown but still wired", before.slot)
	}
}

// checkInvariants compares the runtime's state with the fakes' view of the host.
func (h *lifecycleHarness) checkInvariants() {
	owners := h.slotOwners()
	capacity, err := h.rt.Capacity(context.Background())
	h.expect(err == nil, "Capacity() failed: %v", err)

	stopped, ownedSlots := int32(0), int32(0)
	for _, sandboxID := range lifecycleSandboxIDs {
		view, tracked := h.view(sandboxID)
		dataDir := sandboxDataDir(h.rt.runnerConfig.DataDir, sandboxID)
		_, statErr := os.Stat(dataDir)
		liveVM := h.liveVMOf(sandboxID)
		boundProxies := 0
		for _, owner := range h.boundProxiesByAddress {
			if owner == sandboxID {
				boundProxies++
			}
		}

		_, infoErr := h.rt.GetSandboxInfo(context.Background(), sandboxID)
		h.expect(tracked == (infoErr == nil), "GetSandboxInfo(%s) = %v with tracked=%v", sandboxID, infoErr, tracked)
		if !tracked {
			// untrackSandbox hands the slot back; deleteSandbox removes the data dir.
			h.expect(!slices.Contains(owners[:], sandboxID), "%s untracked but holds a slot", sandboxID)
			h.expect(liveVM == nil && boundProxies == 0, "%s untracked but has a live microVM or proxy", sandboxID)
			h.expect(errors.Is(statErr, os.ErrNotExist), "%s untracked but its data dir remains", sandboxID)
			delete(h.deleteFailedByID, sandboxID)
			continue
		}
		// beginTransition/endTransition: a claim is released when its operation returns, and
		// transitionDeleting is never left on a tracked sandbox.
		h.expect(view.transition == transitionNone, "%s still claimed (transition %d)", sandboxID, view.transition)
		if !h.deleteFailedByID[sandboxID] {
			// README, "Data volume": a sandbox keeps its data until it is deleted.
			h.expect(statErr == nil, "%s lost its data dir without a delete", sandboxID)
		}
		// sandboxState.mustColdBoot: only the snapshot of a paused guest clears the pin,
		// so an unpinned sandbox must have a snapshot that matches its rootfs.
		h.expect(view.mustColdBoot || h.snapshotMatchesRootfsByID[sandboxID], "%s is not pinned to a cold boot but its snapshot does not match its rootfs", sandboxID)

		switch {
		case view.running:
			ownedSlots++
			h.expect(!view.stopped && view.slot >= 0 && view.slot < lifecycleSlots, "%s running with stopped=%v slot=%d", sandboxID, view.stopped, view.slot)
			if view.slot < 0 || view.slot >= lifecycleSlots {
				continue
			}
			// startGuest: every activation leaves the sandbox pinned.
			h.expect(view.mustColdBoot, "%s running but not pinned", sandboxID)
			h.expect(owners[view.slot] == sandboxID, "%s running on slot %d owned by %q", sandboxID, view.slot, owners[view.slot])
			// reserveSandbox and reserveWakeSlot derive these from the slot.
			h.expect(view.netnsName == fcnetwork.NetnsName(view.slot), "%s netns %q on slot %d", sandboxID, view.netnsName, view.slot)
			wantURL := fmt.Sprintf("http://127.0.0.1:%d", h.rt.config.ProxyPortStart+view.slot)
			h.expect(view.daemonURL == wantURL, "%s daemon URL %q on slot %d", sandboxID, view.daemonURL, view.slot)
			h.expect(view.hasProcess && view.hasProxy, "%s running without its process or proxy handle", sandboxID)
			h.expect(liveVM != nil && liveVM.slot == view.slot, "%s running without a live microVM on its slot", sandboxID)
			h.expect(boundProxies == 1 && h.boundProxiesByAddress[strings.TrimPrefix(view.daemonURL, "http://")] == sandboxID, "%s runs with %d bound proxies", sandboxID, boundProxies)
			// resumeAfterFailedStop: a running guest is never left paused.
			h.expect(liveVM == nil || !liveVM.paused, "%s running but paused", sandboxID)
			// slotState: a slot under a live microVM stays wired.
			h.expect(h.rt.slots[view.slot].wired.Load(), "%s running on slot %d that is not wired", sandboxID, view.slot)
			daemonURL, err := h.rt.DaemonURL(context.Background(), sandboxID)
			h.expect(err == nil && daemonURL == view.daemonURL, "DaemonURL(%s) = %q, %v", sandboxID, daemonURL, err)
		case view.stopped:
			stopped++
			// stop_wake.go and crash.go: a stopped sandbox holds no slot, process or proxy.
			h.expect(view.slot == -1 && !view.hasProcess && !view.hasProxy, "%s stopped but slot=%d process=%v proxy=%v", sandboxID, view.slot, view.hasProcess, view.hasProxy)
			h.expect(liveVM == nil && boundProxies == 0, "%s stopped but has a live microVM or proxy", sandboxID)
			// crash.go: DaemonURL reports a stopped sandbox as not running.
			_, err := h.rt.DaemonURL(context.Background(), sandboxID)
			h.expect(errors.Is(err, runnerruntime.ErrSandboxNotRunning), "DaemonURL(%s) of a stopped sandbox: %v", sandboxID, err)
		default:
			// Not running and not stopped is what a failed delete leaves (deleteSandbox);
			// a failed stop, wake or guest death leaves an ordinary stopped sandbox.
			h.expect(h.deleteFailedByID[sandboxID], "%s is neither running nor stopped, but no delete failed", sandboxID)
			h.expect(!view.hasProcess && !view.hasProxy && liveVM == nil && boundProxies == 0, "%s left a microVM or proxy after a failed delete", sandboxID)
			// deleteSandbox: a failed delete keeps its slot for the retry.
			h.expect(view.slot < 0 || owners[view.slot] == sandboxID, "%s keeps slot %d owned by %q", sandboxID, view.slot, owners[max(view.slot, 0)])
			if view.slot >= 0 {
				ownedSlots++
			}
		}
		// A slot has one owner at most, and an owned slot names its sandbox back.
		if view.slot >= 0 && view.slot < lifecycleSlots {
			h.expect(owners[view.slot] == sandboxID, "%s claims slot %d owned by %q", sandboxID, view.slot, owners[view.slot])
		}
	}
	for slot, owner := range owners {
		if owner == "" {
			continue
		}
		view, tracked := h.view(owner)
		h.expect(tracked && view.slot == slot, "slot %d owned by %s, which tracks slot %d (tracked=%v)", slot, owner, view.slot, tracked)
	}
	for slot, vm := range h.liveVMsBySlot {
		view, tracked := h.view(vm.state.id)
		h.expect(tracked && view.state == vm.state && view.running && view.slot == slot, "live microVM on slot %d belongs to %s, which is not running there", slot, vm.state.id)
		h.expect(!vm.paused, "live microVM on slot %d is paused", slot)
	}
	// Capacity: "slot-blocking sandboxes (Used) and stopped snapshots (Stopped)".
	h.expect(capacity.Used == ownedSlots && capacity.Stopped == stopped && capacity.Total == lifecycleSlots, "Capacity() = %+v, want used %d stopped %d", capacity, ownedSlots, stopped)
	// recordGuestDeath: a kill the runner asked for is not a guest death.
	h.expect(h.rec.GuestDeathCount() == float64(h.injectedDeaths), "guest deaths counted %v, injected %d", h.rec.GuestDeathCount(), h.injectedDeaths)
}

func (h *lifecycleHarness) report(reason string, data []byte) {
	h.t.Helper()
	var lines []string
	for index, entry := range h.history {
		lines = append(lines, fmt.Sprintf("  %2d. %s", index+1, entry))
	}
	h.t.Fatalf("%s\n%s\nsequence:\n%s\ninput: %q", reason, strings.Join(h.violations, "\n"), strings.Join(lines, "\n"), data)
}

func (h *lifecycleHarness) run(steps []lifecycleStep, data []byte) {
	for _, step := range steps {
		h.apply(step)
		h.checkInvariants()
		if len(h.violations) > 0 {
			h.report("invariant violated at the last step of the sequence", data)
		}
	}
	// README, "Slots and lifecycle": a delete that failed is retried and reclaims
	// its slot, so deleting everything must leave the runtime empty.
	h.history = append(h.history, "finish: deliver exits, delete everything without faults")
	h.apply(stepOf(opDeliverExits, 0))
	for sandboxID := range lifecycleSandboxIDs {
		if _, tracked := h.view(lifecycleSandboxIDs[sandboxID]); tracked {
			h.apply(stepOf(opDelete, sandboxID))
		}
	}
	h.checkInvariants()
	h.expect(h.occupiedSlots() == 0 && len(h.liveVMsBySlot) == 0 && len(h.boundProxiesByAddress) == 0, "runtime not empty after deleting everything: owners %v, live microVMs %d, bound proxies %d", h.slotOwners(), len(h.liveVMsBySlot), len(h.boundProxiesByAddress))
	if len(h.violations) > 0 {
		h.report("invariant violated after deleting everything", data)
	}
}

func FuzzSandboxLifecycle(fuzz *testing.F) {
	const first, second, third = 0, 1, 2
	fuzz.Add(encodeLifecycleSteps())
	// Create, stop, wake, delete.
	fuzz.Add(encodeLifecycleSteps(stepOf(opCreate, first), stepOf(opStop, first), stepOf(opWake, first), stepOf(opDelete, first)))
	// A guest death pins the sandbox to a cold boot; the stop after it clears the pin.
	fuzz.Add(encodeLifecycleSteps(stepOf(opCreate, first), stepOf(opGuestDeath, first), stepOf(opWake, first), stepOf(opStop, first), stepOf(opWake, first), stepOf(opStop, first)))
	// Capacity runs out, then a freed slot changes hands.
	fuzz.Add(encodeLifecycleSteps(stepOf(opCreate, first), stepOf(opCreate, second), stepOf(opCreate, third), stepOf(opStop, first), stepOf(opCreate, third),
		stepOf(opWake, first), stepOf(opDelete, third), stepOf(opWake, first), stepOf(opWake, second)))
	// A failed snapshot is resumed; a failed resume tears the guest down and pins it.
	fuzz.Add(encodeLifecycleSteps(stepOf(opCreate, first), stepOf(opStop, first, faultCreateSnapshot), stepOf(opStop, first, faultPauseVM),
		stepOf(opStop, first, faultCreateSnapshot, faultResumeVM), stepOf(opWake, first), stepOf(opWake, first)))
	// A failed delete keeps the slot and the sandbox; the retry reclaims them.
	fuzz.Add(encodeLifecycleSteps(stepOf(opCreate, first), stepOf(opDelete, first, faultCleanupHost), stepOf(opStop, first), stepOf(opWake, first),
		stepOf(opCreate, second), stepOf(opDelete, first), stepOf(opCreate, third)))
	// A failed create releases its slot, even when its own cleanup fails.
	fuzz.Add(encodeLifecycleSteps(stepOf(opCreate, first, faultCloneGoldenSnapshot, faultCleanupHost), stepOf(opCreate, second, faultProbeDaemon),
		stepOf(opCreate, third, faultStartProxy), stepOf(opCreate, first), stepOf(opCreate, second)))
	// A restore that fails after it may have resumed the guest pins the sandbox.
	fuzz.Add(encodeLifecycleSteps(stepOf(opCreate, first), stepOf(opStop, first), stepOf(opWake, first, faultLoadSnapshot), stepOf(opWake, first, faultColdBoot),
		stepOf(opWake, first, faultCheckTemplateKernel), stepOf(opWake, first), stepOf(opStop, first), stepOf(opWake, first)))
	// A stop whose host cleanup fails still frees the slot.
	fuzz.Add(encodeLifecycleSteps(stepOf(opCreate, first), stepOf(opStop, first, faultCleanupHost, faultClearSlotNetwork), stepOf(opCreate, second), stepOf(opCreate, third),
		stepOf(opWake, first, faultPrepareJail), stepOf(opWake, first, faultStartJailer), stepOf(opWake, first, faultSocketMissing)))
	// Exits of killed microVMs arrive after the sandbox has started a new one.
	fuzz.Add(encodeLifecycleSteps(stepOf(opCreate, first), stepOf(opStop, first), stepOf(opWake, first), stepOf(opDeliverExits, first), stepOf(opGuestDeath, first),
		stepOf(opStop, first), stepOf(opWake, first), stepOf(opDelete, first), stepOf(opDeliverExits, first), stepOf(opCreate, first)))
	// Pre-wired slots, egress none, and failing network builds.
	fuzz.Add(encodeLifecycleSteps(stepOf(opPrewireSlot, first), stepOf(opCreateWithoutEgress, first), stepOf(opCreateWithoutEgress, second, faultBlockEgress),
		stepOf(opPrewireSlot, second, faultSetupNetwork), stepOf(opCreate, second, faultHostNAT), stepOf(opStop, first), stepOf(opPrewireSlot, first), stepOf(opWake, first)))

	fuzz.Fuzz(func(t *testing.T, data []byte) {
		newLifecycleHarness(t).run(decodeLifecycleSteps(data), data)
	})
}
