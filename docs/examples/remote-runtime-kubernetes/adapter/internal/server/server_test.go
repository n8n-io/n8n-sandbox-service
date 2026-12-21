// Tests each RPC through a gRPC client against a fake cluster.

package server

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clienttesting "k8s.io/client-go/testing"

	"github.com/n8n-io/sandbox-service/internal/runner/runtime/remote/pb"
)

func wantCode(t *testing.T, err error, want codes.Code) {
	t.Helper()
	if status.Code(err) != want {
		t.Fatalf("code = %v (%v), want %v", status.Code(err), err, want)
	}
}

// errorInfo returns the ErrorInfo detail of an error, as the runner reads it.
func errorInfo(t *testing.T, err error) *errdetails.ErrorInfo {
	t.Helper()
	for _, detail := range status.Convert(err).Details() {
		if info, ok := detail.(*errdetails.ErrorInfo); ok {
			return info
		}
	}
	t.Fatalf("no ErrorInfo in %v", err)
	return nil
}

func TestGetInfoDescribesTheAdapterAndChecksTheCluster(t *testing.T) {
	cluster := newFakeCluster(t)
	service := startService(t, cluster, nil, testConfig())

	info, err := service.GetInfo(t.Context(), &pb.GetInfoRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if info.GetProtocolVersion() != 1 || info.GetStopKeeps() != pb.StopKeeps_STOP_KEEPS_FILES || info.GetMountsVolumes() || info.GetCodeSandboxes() || info.GetCapacityTotal() != 7 {
		t.Errorf("info = %v", info)
	}

	for _, policy := range []string{"sandbox-default-deny-egress", "sandbox-ingress-from-runner"} {
		t.Run("without "+policy, func(t *testing.T) {
			cluster := newFakeCluster(t)
			if err := cluster.client.Tracker().Delete(networkPolicyResource, testNamespace, policy); err != nil {
				t.Fatal(err)
			}
			_, err := startService(t, cluster, nil, testConfig()).GetInfo(t.Context(), &pb.GetInfoRequest{})
			wantCode(t, err, codes.Unavailable)
			if !strings.Contains(err.Error(), policy) {
				t.Errorf("err = %v, want the name of the policy", err)
			}
		})
	}
}

func TestCreateSandboxMakesTheObjectsOfTheContract(t *testing.T) {
	cluster := newFakeCluster(t)
	service := startService(t, cluster, nil, testConfig())
	request := createRequest()
	request.Env = map[string]string{"B": "2", "A": "1"}

	response, err := service.CreateSandbox(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	wantURL := "http://" + testName + "." + testNamespace + ".svc.cluster.local:8081"
	if response.GetDaemonEndpoint().GetBaseUrl() != wantURL || len(response.GetDaemonEndpoint().GetHeaders()) != 0 || len(response.GetVolumesAttached()) != 0 {
		t.Errorf("response = %v, want the URL %s", response, wantURL)
	}

	sandbox := cluster.sandbox(t, testName)
	if sandbox.Labels["app.kubernetes.io/managed-by"] == "" || sandbox.Labels["label.sandbox.n8n.io/runner_id"] != "runner-0" || sandbox.Labels["sandbox.n8n.io/kind"] != "workspace" {
		t.Errorf("labels = %v", sandbox.Labels)
	}
	spec := sandbox.Spec
	if !spec.Service || spec.OperatingMode != "Running" || spec.FailedPodPolicy != "Retain" {
		t.Errorf("spec = %+v", spec)
	}
	if spec.PodTemplate.Metadata.Labels["sandbox.n8n.io/role"] != "sandbox" || spec.PodTemplate.Metadata.Labels["sandbox.n8n.io/id"] != testName {
		t.Errorf("pod labels = %v", spec.PodTemplate.Metadata.Labels)
	}
	claim := spec.VolumeClaimTemplates
	if len(claim) != 1 || claim[0].Metadata.Name != "state" || claim[0].Spec.Resources.Requests.Storage().Cmp(resource.MustParse("2Gi")) != 0 || claim[0].Spec.StorageClassName != nil {
		t.Errorf("state volume = %+v", claim)
	}

	pod := spec.PodTemplate.Spec
	if *pod.RuntimeClassName != "gvisor" || pod.RestartPolicy != corev1.RestartPolicyNever || *pod.AutomountServiceAccountToken || *pod.EnableServiceLinks {
		t.Errorf("pod = %+v", pod)
	}
	if pod.DNSPolicy != corev1.DNSNone || strings.Join(pod.DNSConfig.Nameservers, ",") != "1.1.1.1,8.8.8.8" {
		t.Errorf("dns = %v %+v", pod.DNSPolicy, pod.DNSConfig)
	}
	user := pod.SecurityContext
	if !*user.RunAsNonRoot || *user.RunAsUser != 1000 || *user.RunAsGroup != 1000 || user.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Errorf("security context = %+v", user)
	}
	wantImage := "ghcr.io/n8n-io/sandbox:1.19.0@" + testDigest
	main, seed := pod.Containers[0], pod.InitContainers[0]
	if len(pod.Containers) != 1 || main.Image != wantImage || seed.Image != wantImage || main.Command != nil || main.Args != nil {
		t.Errorf("containers = %+v, init = %+v", pod.Containers, seed)
	}
	for _, container := range []corev1.Container{main, seed} {
		if *container.SecurityContext.AllowPrivilegeEscalation || container.SecurityContext.Capabilities.Drop[0] != "ALL" || len(container.SecurityContext.Capabilities.Add) != 0 {
			t.Errorf("%s: security context = %+v", container.Name, container.SecurityContext)
		}
		if len(container.Resources.Limits) == 0 || container.Resources.Requests.Cpu().Cmp(*container.Resources.Limits.Cpu()) != 0 {
			t.Errorf("%s: resources = %+v", container.Name, container.Resources)
		}
	}
	if got := main.Resources.Limits; got.Memory().Cmp(resource.MustParse("512Mi")) != 0 || got.Cpu().Cmp(resource.MustParse("500m")) != 0 || got.StorageEphemeral().Cmp(resource.MustParse("1Gi")) != 0 {
		t.Errorf("limits = %v", got)
	}
	if len(main.Env) != 2 || main.Env[0].Name != "A" || main.Env[1].Value != "2" {
		t.Errorf("env = %v", main.Env)
	}
	mounts := map[string]string{}
	for _, mount := range main.VolumeMounts {
		mounts[mount.MountPath] = mount.Name + "/" + mount.SubPath
	}
	if fmt.Sprint(mounts) != "map[/home/user:state/home /tmp:state/tmp /work:state/work]" {
		t.Errorf("mounts = %v", mounts)
	}

	policy := cluster.networkPolicy(t, testName+"-egress")
	owner := policy.OwnerReferences
	if len(owner) != 1 || owner[0].Kind != "Sandbox" || owner[0].Name != testName || owner[0].UID != "uid-"+testName {
		t.Errorf("owner = %+v", owner)
	}
	if policy.Spec.PodSelector.MatchLabels["sandbox.n8n.io/id"] != testName || len(policy.Spec.PolicyTypes) != 1 || policy.Spec.PolicyTypes[0] != networkingv1.PolicyTypeEgress {
		t.Errorf("policy spec = %+v", policy.Spec)
	}
	if len(policy.Spec.Egress) != 1 || policy.Spec.Egress[0].To[0].IPBlock.CIDR != "0.0.0.0/0" || fmt.Sprint(policy.Spec.Egress[0].To[0].IPBlock.Except) != "[10.0.0.0/8 169.254.0.0/16]" {
		t.Errorf("egress = %+v", policy.Spec.Egress)
	}
}

func TestCreateSandboxWithoutEgressDeniesEverything(t *testing.T) {
	cluster := newFakeCluster(t)
	service := startService(t, cluster, nil, testConfig())
	request := createRequest()
	request.Egress, request.BlockedCidrs = pb.Egress_EGRESS_NONE, []string{"10.0.0.0/8"}
	if _, err := service.CreateSandbox(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	policy := cluster.networkPolicy(t, testName+"-egress")
	if len(policy.Spec.Egress) != 0 || len(policy.Spec.PolicyTypes) != 1 {
		t.Errorf("policy = %+v: no egress rule denies all egress, DNS included", policy.Spec)
	}
}

func TestCreateSandboxMapsTheResources(t *testing.T) {
	cluster := newFakeCluster(t)
	cfg := testConfig()
	cfg.Settings.StorageClass = "fast"
	service := startService(t, cluster, nil, cfg)
	request := createRequest()
	request.Resources = &pb.Resources{DiskBytes: 5 << 30} // 5 GiB, with no memory or CPU limit
	if _, err := service.CreateSandbox(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	spec := cluster.sandbox(t, testName).Spec
	limits := spec.PodTemplate.Spec.Containers[0].Resources.Limits
	if _, found := limits[corev1.ResourceMemory]; found {
		t.Errorf("limits = %v, want no memory limit for 0", limits)
	}
	claim := spec.VolumeClaimTemplates[0]
	if claim.Spec.Resources.Requests.Storage().Cmp(resource.MustParse("5Gi")) != 0 || *claim.Spec.StorageClassName != "fast" {
		t.Errorf("state volume = %+v", claim.Spec)
	}
}

func TestCreateSandboxRefusesWhatThePlatformCannotHonour(t *testing.T) {
	tests := map[string]func(*pb.CreateSandboxRequest){
		"unspecified kind":       func(request *pb.CreateSandboxRequest) { request.Kind = pb.SandboxKind_SANDBOX_KIND_UNSPECIFIED },
		"code sandbox":           func(request *pb.CreateSandboxRequest) { request.Kind = pb.SandboxKind_SANDBOX_KIND_CODE },
		"unspecified egress":     func(request *pb.CreateSandboxRequest) { request.Egress = pb.Egress_EGRESS_UNSPECIFIED },
		"IPv6 CIDR":              func(request *pb.CreateSandboxRequest) { request.BlockedCidrs = []string{"fd00::/8"} },
		"not a CIDR":             func(request *pb.CreateSandboxRequest) { request.BlockedCidrs = []string{"10.0.0.0"} },
		"image without a digest": func(request *pb.CreateSandboxRequest) { request.Image.Digest = "" },
		"digest of another image": func(request *pb.CreateSandboxRequest) {
			request.Image.Reference += "@sha256:" + strings.Repeat("b", 64)
		},
		"short digest":           func(request *pb.CreateSandboxRequest) { request.Image.Digest = "sha256:abc" },
		"empty image":            func(request *pb.CreateSandboxRequest) { request.Image.Reference = "" },
		"negative memory":        func(request *pb.CreateSandboxRequest) { request.Resources.MemoryBytes = -1 },
		"env name with a space":  func(request *pb.CreateSandboxRequest) { request.Env = map[string]string{"A B": "x"} },
		"label key with a slash": func(request *pb.CreateSandboxRequest) { request.Labels = map[string]string{"a/b": "x"} },
		"label value too long": func(request *pb.CreateSandboxRequest) {
			request.Labels = map[string]string{"a": strings.Repeat("x", 64)}
		},
		"sandbox ID with capitals":  func(request *pb.CreateSandboxRequest) { request.SandboxId = "ABC" },
		"sandbox ID with a dot":     func(request *pb.CreateSandboxRequest) { request.SandboxId = "a.b" },
		"empty sandbox ID":          func(request *pb.CreateSandboxRequest) { request.SandboxId = "" },
		"sandbox ID of 60 letters":  func(request *pb.CreateSandboxRequest) { request.SandboxId = strings.Repeat("a", 60) },
		"volume path outside /mnt/": func(request *pb.CreateSandboxRequest) { request.Volumes = volumeAt("/etc") },
		"volume path with ..":       func(request *pb.CreateSandboxRequest) { request.Volumes = volumeAt("/mnt/../etc") },
		"volume path twice": func(request *pb.CreateSandboxRequest) {
			request.Volumes = append(volumeAt("/mnt/a"), volumeAt("/mnt/a")...)
		},
		"volume SHA-256 in capitals": func(request *pb.CreateSandboxRequest) {
			request.Volumes = []*pb.VolumeMount{{Sha256: strings.Repeat("A", 64), MountPath: "/mnt/a"}}
		},
	}
	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			cluster := newFakeCluster(t)
			service := startService(t, cluster, nil, testConfig())
			request := createRequest()
			change(request)
			_, err := service.CreateSandbox(t.Context(), request)
			wantCode(t, err, codes.InvalidArgument)
			if cluster.sandboxExists(testName) || cluster.networkPolicyExists(testName+"-egress") {
				t.Error("a refused request must create nothing")
			}
		})
	}
}

func volumeAt(mountPath string) []*pb.VolumeMount {
	return []*pb.VolumeMount{{Sha256: strings.Repeat("c", 64), MountPath: mountPath}}
}

func TestCreateSandboxWaitsForTheDaemon(t *testing.T) {
	cluster := newFakeCluster(t)
	cluster.behave(testName, podStarts)
	service := startService(t, cluster, nil, testConfig())

	done := make(chan error, 1)
	go func() {
		_, err := service.CreateSandbox(t.Context(), createRequest())
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("returned before the pod was ready: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	cluster.behave(testName, podRuns)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("did not return after the pod was ready")
	}
}

func TestCreateSandboxIsIdempotent(t *testing.T) {
	cluster := newFakeCluster(t)
	cluster.behave(testName, podStarts)
	service := startService(t, cluster, nil, testConfig())

	// The first call runs out of time. The create goes on, and a repeat waits for it.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	_, err := service.CreateSandbox(ctx, createRequest())
	wantCode(t, err, codes.DeadlineExceeded)
	if !cluster.sandboxExists(testName) {
		t.Fatal("the create must go on after its call ended")
	}

	cluster.behave(testName, podRuns)
	first, err := service.CreateSandbox(t.Context(), createRequest())
	if err != nil {
		t.Fatal(err)
	}
	second, err := service.CreateSandbox(t.Context(), createRequest())
	if err != nil {
		t.Fatal(err)
	}
	if first.GetDaemonEndpoint().GetBaseUrl() != second.GetDaemonEndpoint().GetBaseUrl() {
		t.Errorf("endpoints differ: %v, %v", first, second)
	}
	if count := cluster.sandboxCount(t); count != 1 {
		t.Errorf("sandboxes = %d, want 1", count)
	}

	other := createRequest()
	other.Egress = pb.Egress_EGRESS_NONE
	_, err = service.CreateSandbox(t.Context(), other)
	wantCode(t, err, codes.AlreadyExists)
}

func TestCreateSandboxRefusesForCapacityWhenNoNodeHasRoom(t *testing.T) {
	cluster := newFakeCluster(t)
	cluster.behave(testName, podFindsNoNode)
	service := startService(t, cluster, nil, testConfig())

	_, err := service.CreateSandbox(t.Context(), createRequest())
	wantCode(t, err, codes.ResourceExhausted)
	if info := errorInfo(t, err); info.GetReason() != "CAPACITY_EXHAUSTED" || info.GetDomain() != "remote-runtime.n8n.io" {
		t.Errorf("info = %v", info)
	}
	if cluster.sandboxExists(testName) {
		t.Error("a refusal must create nothing")
	}
}

func TestCreateSandboxRefusesForCapacityWhenTheQuotaIsUsed(t *testing.T) {
	cluster := newFakeCluster(t)
	cluster.client.PrependReactor("create", "sandboxes", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "sandboxes"}, testName, fmt.Errorf("exceeded quota: sandboxes"))
	})
	_, err := startService(t, cluster, nil, testConfig()).CreateSandbox(t.Context(), createRequest())
	wantCode(t, err, codes.ResourceExhausted)
	if errorInfo(t, err).GetReason() != "CAPACITY_EXHAUSTED" {
		t.Errorf("err = %v", err)
	}
}

func TestACreateThatDoesNotFindANodeIsNotRefusedOnARepeat(t *testing.T) {
	cluster := newFakeCluster(t)
	cluster.behave(testName, podStarts)
	service := startService(t, cluster, nil, testConfig())
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	_, err := service.CreateSandbox(ctx, createRequest())
	wantCode(t, err, codes.DeadlineExceeded)

	cluster.behave(testName, podFindsNoNode)
	ctx, cancel = context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	_, err = service.CreateSandbox(ctx, createRequest())
	wantCode(t, err, codes.DeadlineExceeded)
	if !cluster.sandboxExists(testName) {
		t.Error("a repeat must not delete the sandbox")
	}
}

func TestCreateSandboxWithoutGraceTimeWaitsForANode(t *testing.T) {
	cluster := newFakeCluster(t)
	cluster.behave(testName, podFindsNoNode)
	cfg := testConfig()
	cfg.UnschedulableGrace = 0
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	_, err := startService(t, cluster, nil, cfg).CreateSandbox(ctx, createRequest())
	wantCode(t, err, codes.DeadlineExceeded)
}

func TestCreateSandboxFailsAndDeletesASandboxThatEndedWhileItStarted(t *testing.T) {
	cluster := newFakeCluster(t)
	cluster.behave(testName, podEnds)
	_, err := startService(t, cluster, nil, testConfig()).CreateSandbox(t.Context(), createRequest())
	wantCode(t, err, codes.Internal)
	if cluster.sandboxExists(testName) {
		t.Error("a sandbox that ended must be deleted")
	}
}

func TestDeleteSandboxEndsACreateThatWaits(t *testing.T) {
	cluster := newFakeCluster(t)
	cluster.behave(testName, podStarts)
	service := startService(t, cluster, nil, testConfig())
	done := make(chan error, 1)
	go func() {
		_, err := service.CreateSandbox(t.Context(), createRequest())
		done <- err
	}()
	for !cluster.sandboxExists(testName) {
		time.Sleep(time.Millisecond)
	}

	if _, err := service.DeleteSandbox(t.Context(), &pb.DeleteSandboxRequest{SandboxId: testID}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		wantCode(t, err, codes.Aborted)
	case <-time.After(5 * time.Second):
		t.Fatal("the create did not end")
	}
}

func TestDeleteSandboxComesBeforeACreateThatWasCanceled(t *testing.T) {
	cluster := newFakeCluster(t)
	service := startService(t, cluster, nil, testConfig())
	release := cluster.holdDeletes()

	deleted := make(chan error, 1)
	go func() {
		_, err := service.DeleteSandbox(t.Context(), &pb.DeleteSandboxRequest{SandboxId: testID})
		deleted <- err
	}()
	time.Sleep(20 * time.Millisecond) // The delete holds the lock of the sandbox.

	ctx, cancel := context.WithCancel(t.Context())
	created := make(chan error, 1)
	go func() {
		_, err := service.CreateSandbox(ctx, createRequest())
		created <- err
	}()
	time.Sleep(20 * time.Millisecond) // The create waits for the lock.
	cancel()
	wantCode(t, <-created, codes.Canceled)
	time.Sleep(20 * time.Millisecond) // The cancellation reaches the service.
	release()
	if err := <-deleted; err != nil {
		t.Fatal(err)
	}

	time.Sleep(100 * time.Millisecond) // The create has had the time to make its objects, if it would.
	if cluster.sandboxExists(testName) {
		t.Error("a create that was canceled before the delete ran made the sandbox after it")
	}
}

func TestGetSandboxReportsTheState(t *testing.T) {
	cluster := newFakeCluster(t)
	service := startService(t, cluster, nil, testConfig())
	if _, err := service.CreateSandbox(t.Context(), createRequest()); err != nil {
		t.Fatal(err)
	}
	get := func(sandboxID string) *pb.GetSandboxResponse {
		t.Helper()
		response, err := service.GetSandbox(t.Context(), &pb.GetSandboxRequest{SandboxId: sandboxID})
		if err != nil {
			t.Fatal(err)
		}
		return response
	}

	running := get(testID)
	if running.GetState() != pb.SandboxState_SANDBOX_STATE_RUNNING || !strings.HasPrefix(running.GetDaemonEndpoint().GetBaseUrl(), "http://"+testName+".") {
		t.Errorf("running = %v", running)
	}
	if _, err := service.StopSandbox(t.Context(), &pb.StopSandboxRequest{SandboxId: testID}); err != nil {
		t.Fatal(err)
	}
	if stopped := get(testID); stopped.GetState() != pb.SandboxState_SANDBOX_STATE_STOPPED || stopped.GetDaemonEndpoint() != nil {
		t.Errorf("stopped = %v", stopped)
	}
	for _, unknown := range []string{"0a1b2c3d-0000-4000-8000-0000000000ff", "NOT VALID"} {
		if response := get(unknown); response.GetState() != pb.SandboxState_SANDBOX_STATE_GONE {
			t.Errorf("%q: %v, want GONE and no error", unknown, response)
		}
	}
}

func TestEverySandboxThatEndedIsGoneAndDeleted(t *testing.T) {
	for name, call := range map[string]func(pb.RemoteRuntimeClient) error{
		"get": func(service pb.RemoteRuntimeClient) error {
			response, err := service.GetSandbox(context.Background(), &pb.GetSandboxRequest{SandboxId: testID})
			if err == nil && response.GetState() != pb.SandboxState_SANDBOX_STATE_GONE {
				return fmt.Errorf("state = %v, want GONE", response.GetState())
			}
			return err
		},
		"stop": func(service pb.RemoteRuntimeClient) error {
			_, err := service.StopSandbox(context.Background(), &pb.StopSandboxRequest{SandboxId: testID})
			return expectNotFound(err)
		},
		"start": func(service pb.RemoteRuntimeClient) error {
			_, err := service.StartSandbox(context.Background(), &pb.StartSandboxRequest{SandboxId: testID})
			return expectNotFound(err)
		},
		"list": func(service pb.RemoteRuntimeClient) error {
			response, err := service.ListSandboxes(context.Background(), &pb.ListSandboxesRequest{})
			if err == nil && len(response.GetSandboxes()) != 0 {
				return fmt.Errorf("listed %v, want none", response.GetSandboxes())
			}
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			cluster := newFakeCluster(t)
			service := startService(t, cluster, nil, testConfig())
			if _, err := service.CreateSandbox(t.Context(), createRequest()); err != nil {
				t.Fatal(err)
			}
			// A pod that the kubelet ends has the phase Succeeded, as one that ended cleanly.
			cluster.behave(testName, podEnds)
			if err := call(service); err != nil {
				t.Fatal(err)
			}
			if cluster.sandboxExists(testName) {
				t.Error("the sandbox that ended must be deleted")
			}
		})
	}
}

func expectNotFound(err error) error {
	if status.Code(err) != codes.NotFound {
		return fmt.Errorf("err = %w, want NOT_FOUND", err)
	}
	return nil
}

func TestStopSandboxKeepsTheFilesAndIsIdempotent(t *testing.T) {
	cluster := newFakeCluster(t)
	service := startService(t, cluster, nil, testConfig())
	if _, err := service.CreateSandbox(t.Context(), createRequest()); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := service.StopSandbox(t.Context(), &pb.StopSandboxRequest{SandboxId: testID}); err != nil {
			t.Fatal(err)
		}
	}
	sandbox := cluster.sandbox(t, testName)
	if sandbox.Spec.OperatingMode != "Suspended" || len(sandbox.Spec.VolumeClaimTemplates) != 1 {
		t.Errorf("sandbox = %+v: the sandbox, and so its state volume, stays", sandbox.Spec)
	}

	_, err := service.StopSandbox(t.Context(), &pb.StopSandboxRequest{SandboxId: "0a1b2c3d-0000-4000-8000-0000000000ff"})
	wantCode(t, err, codes.NotFound)
}

func TestStartSandboxReportsWhatSurvived(t *testing.T) {
	cluster := newFakeCluster(t)
	service := startService(t, cluster, nil, testConfig())
	if _, err := service.CreateSandbox(t.Context(), createRequest()); err != nil {
		t.Fatal(err)
	}
	start := func() *pb.StartSandboxResponse {
		t.Helper()
		response, err := service.StartSandbox(t.Context(), &pb.StartSandboxRequest{SandboxId: testID})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(response.GetDaemonEndpoint().GetBaseUrl(), "http://"+testName+".") {
			t.Errorf("endpoint = %v", response.GetDaemonEndpoint())
		}
		return response
	}
	stop := func() {
		t.Helper()
		if _, err := service.StopSandbox(t.Context(), &pb.StopSandboxRequest{SandboxId: testID}); err != nil {
			t.Fatal(err)
		}
	}

	if kept := start().GetKept(); kept != pb.StopKeeps_STOP_KEEPS_MEMORY {
		t.Errorf("a sandbox that was running reports %v, want MEMORY", kept)
	}
	stop()
	for attempt := range 3 {
		if kept := start().GetKept(); kept != pb.StopKeeps_STOP_KEEPS_FILES {
			t.Errorf("start %d after a stop reports %v, want FILES: a repeat reports what the first start reported", attempt, kept)
		}
	}
	stop()
	if kept := start().GetKept(); kept != pb.StopKeeps_STOP_KEEPS_FILES {
		t.Errorf("the next stop and start report %v", kept)
	}

	_, err := service.StartSandbox(t.Context(), &pb.StartSandboxRequest{SandboxId: "0a1b2c3d-0000-4000-8000-0000000000ff"})
	wantCode(t, err, codes.NotFound)
}

func TestStartSandboxWaitsForTheDaemon(t *testing.T) {
	cluster := newFakeCluster(t)
	service := startService(t, cluster, nil, testConfig())
	if _, err := service.CreateSandbox(t.Context(), createRequest()); err != nil {
		t.Fatal(err)
	}
	if _, err := service.StopSandbox(t.Context(), &pb.StopSandboxRequest{SandboxId: testID}); err != nil {
		t.Fatal(err)
	}
	cluster.behave(testName, podStarts)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	_, err := service.StartSandbox(ctx, &pb.StartSandboxRequest{SandboxId: testID})
	wantCode(t, err, codes.DeadlineExceeded)

	cluster.behave(testName, podRuns)
	response, err := service.StartSandbox(t.Context(), &pb.StartSandboxRequest{SandboxId: testID})
	if err != nil || response.GetKept() != pb.StopKeeps_STOP_KEEPS_FILES {
		t.Errorf("the repeat of the start: %v, %v", response, err)
	}
}

func TestDeleteSandboxIsDoneWhenTheObjectIsGone(t *testing.T) {
	cluster := newFakeCluster(t)
	service := startService(t, cluster, nil, testConfig())
	if _, err := service.CreateSandbox(t.Context(), createRequest()); err != nil {
		t.Fatal(err)
	}
	cluster.lingerAfterDelete(testName, 3)

	if _, err := service.DeleteSandbox(t.Context(), &pb.DeleteSandboxRequest{SandboxId: testID}); err != nil {
		t.Fatal(err)
	}
	if cluster.sandboxExists(testName) {
		t.Error("the sandbox is still there after the delete returned")
	}
	for _, unknown := range []string{testID, "0a1b2c3d-0000-4000-8000-0000000000ff", "NOT VALID", ""} {
		if _, err := service.DeleteSandbox(t.Context(), &pb.DeleteSandboxRequest{SandboxId: unknown}); err != nil {
			t.Errorf("delete of %q: %v, want success", unknown, err)
		}
	}
}

func TestListSandboxesFiltersByLabel(t *testing.T) {
	cluster := newFakeCluster(t)
	service := startService(t, cluster, nil, testConfig())
	for index, runner := range []string{"runner-0", "runner-0", "runner-1"} {
		request := createRequest()
		request.SandboxId = fmt.Sprintf("0a1b2c3d-0000-4000-8000-00000000000%d", index+1)
		request.Labels = map[string]string{"runner_id": runner, "tenant": "acme"}
		if _, err := service.CreateSandbox(t.Context(), request); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := service.StopSandbox(t.Context(), &pb.StopSandboxRequest{SandboxId: "0a1b2c3d-0000-4000-8000-000000000002"}); err != nil {
		t.Fatal(err)
	}
	// A Sandbox of somebody else in the same namespace.
	foreign := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "agents.x-k8s.io/v1beta1", "kind": "Sandbox",
		"metadata": map[string]any{"name": "sbx-foreign", "namespace": testNamespace, "labels": map[string]any{"label.sandbox.n8n.io/runner_id": "runner-0"}},
	}}
	if err := cluster.client.Tracker().Add(foreign); err != nil {
		t.Fatal(err)
	}

	list := func(labels map[string]string) map[string]pb.SandboxState {
		t.Helper()
		response, err := service.ListSandboxes(t.Context(), &pb.ListSandboxesRequest{Labels: labels})
		if err != nil {
			t.Fatal(err)
		}
		states := map[string]pb.SandboxState{}
		for _, summary := range response.GetSandboxes() {
			states[summary.GetSandboxId()[len(summary.GetSandboxId())-1:]] = summary.GetState()
			if summary.GetLabels()["tenant"] != "acme" || summary.GetLabels()["runner_id"] == "" || len(summary.GetLabels()) != 2 {
				t.Errorf("labels = %v, want the labels of the request", summary.GetLabels())
			}
		}
		return states
	}
	running, stopped := pb.SandboxState_SANDBOX_STATE_RUNNING, pb.SandboxState_SANDBOX_STATE_STOPPED

	if got := list(map[string]string{"runner_id": "runner-0"}); fmt.Sprint(got) != fmt.Sprint(map[string]pb.SandboxState{"1": running, "2": stopped}) {
		t.Errorf("runner-0 = %v", got)
	}
	if got := list(map[string]string{"runner_id": "runner-1"}); fmt.Sprint(got) != fmt.Sprint(map[string]pb.SandboxState{"3": running}) {
		t.Errorf("runner-1 = %v", got)
	}
	if got := list(nil); len(got) != 3 {
		t.Errorf("no labels = %v, want the three sandboxes and not the foreign one", got)
	}
	if got := list(map[string]string{"runner_id": "runner-0", "tenant": "other"}); len(got) != 0 {
		t.Errorf("all labels must match: %v", got)
	}
	if got := list(map[string]string{"not a/valid key": "x"}); len(got) != 0 {
		t.Errorf("a label that is not valid matches nothing: %v", got)
	}
}
