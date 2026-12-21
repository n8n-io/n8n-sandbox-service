// The test harness: a fake cluster with a stand-in for the agent-sandbox
// controller, and a gRPC client in front of the service, as the runner has.

package server

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/n8n-io/sandbox-service/docs/examples/remote-runtime-kubernetes/adapter/internal/config"
	"github.com/n8n-io/sandbox-service/docs/examples/remote-runtime-kubernetes/adapter/internal/kube"
	"github.com/n8n-io/sandbox-service/docs/examples/remote-runtime-kubernetes/adapter/internal/volume"
	"github.com/n8n-io/sandbox-service/internal/runner/runtime/remote/pb"
)

const (
	testNamespace = "sandboxes"
	testImage     = "ghcr.io/n8n-io/sandbox"
	testDigest    = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testID        = "0a1b2c3d-0000-4000-8000-000000000001"
	testName      = "sbx-" + testID
)

var networkPolicyResource = schema.GroupVersionResource{Group: "networking.k8s.io", Version: "v1", Resource: "networkpolicies"}

// podBehavior is what the pod of a sandbox does.
type podBehavior int

const (
	podRuns podBehavior = iota
	// podStarts is a pod that is not ready yet.
	podStarts
	// podFindsNoNode is a pod that no node could take for a long time.
	podFindsNoNode
	// podEnds is a pod that ended by itself.
	podEnds
)

// fakeCluster stands in for the API server and the controller: it works out the
// status of a Sandbox from its spec each time that it is read.
type fakeCluster struct {
	client *dynamicfake.FakeDynamicClient

	mutex     sync.Mutex
	behaviors map[string]podBehavior
	// lingerReads is how many reads still find a Sandbox after its delete, and
	// deleting counts them down for a Sandbox that was deleted.
	lingerReads map[string]int
	deleting    map[string]int
	// holdDelete blocks the delete of a Sandbox until it is closed.
	holdDelete chan struct{}
}

func newFakeCluster(t *testing.T) *fakeCluster {
	t.Helper()
	baseline := []runtime.Object{}
	for _, name := range []string{kube.DefaultDenyEgressPolicy, kube.IngressFromRunnerPolicy} {
		baseline = append(baseline, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "networking.k8s.io/v1", "kind": "NetworkPolicy",
			"metadata": map[string]any{"name": name, "namespace": testNamespace},
		}})
	}
	cluster := &fakeCluster{
		client: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
			kube.SandboxResource: "SandboxList", networkPolicyResource: "NetworkPolicyList",
		}, baseline...),
		behaviors:   map[string]podBehavior{},
		lingerReads: map[string]int{},
		deleting:    map[string]int{},
	}
	cluster.client.PrependReactor("create", "sandboxes", func(action clienttesting.Action) (bool, runtime.Object, error) {
		object := action.(clienttesting.CreateAction).GetObject().(*unstructured.Unstructured)
		object.SetUID(types.UID("uid-" + object.GetName()))
		return false, nil, nil // The tracker stores it.
	})
	cluster.client.PrependReactor("get", "sandboxes", func(action clienttesting.Action) (bool, runtime.Object, error) {
		get := action.(clienttesting.GetAction)
		object, err := cluster.read(get.GetName())
		return true, object, err
	})
	cluster.client.PrependReactor("list", "sandboxes", func(clienttesting.Action) (bool, runtime.Object, error) {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(schema.GroupVersionKind{Group: "agents.x-k8s.io", Version: "v1beta1", Kind: "SandboxList"})
		stored, err := cluster.client.Tracker().List(kube.SandboxResource, schema.GroupVersionKind{Group: "agents.x-k8s.io", Version: "v1beta1", Kind: "Sandbox"}, testNamespace)
		if err != nil {
			return true, nil, err
		}
		for _, item := range stored.(*unstructured.UnstructuredList).Items {
			item.Object = cluster.withStatus(&item).Object
			list.Items = append(list.Items, item)
		}
		return true, list, nil
	})
	cluster.client.PrependReactor("delete", "sandboxes", func(action clienttesting.Action) (bool, runtime.Object, error) {
		cluster.mutex.Lock()
		hold := cluster.holdDelete
		cluster.mutex.Unlock()
		if hold != nil {
			<-hold
		}
		name := action.(clienttesting.DeleteAction).GetName()
		cluster.mutex.Lock()
		defer cluster.mutex.Unlock()
		if reads := cluster.lingerReads[name]; reads > 0 {
			cluster.deleting[name] = reads
			return true, nil, nil // The Sandbox stays for a few reads.
		}
		return false, nil, nil
	})
	return cluster
}

// read returns the Sandbox with the status that the controller would show.
func (cluster *fakeCluster) read(name string) (*unstructured.Unstructured, error) {
	stored, err := cluster.client.Tracker().Get(kube.SandboxResource, testNamespace, name)
	if err != nil {
		return nil, err
	}
	cluster.mutex.Lock()
	defer cluster.mutex.Unlock()
	if remaining, deleted := cluster.deleting[name]; deleted {
		if remaining <= 0 {
			delete(cluster.deleting, name)
			_ = cluster.client.Tracker().Delete(kube.SandboxResource, testNamespace, name)
			return nil, apierrors.NewNotFound(kube.SandboxResource.GroupResource(), name)
		}
		cluster.deleting[name]--
	}
	return cluster.withStatusLocked(stored.(*unstructured.Unstructured)), nil
}

func (cluster *fakeCluster) withStatus(object *unstructured.Unstructured) *unstructured.Unstructured {
	cluster.mutex.Lock()
	defer cluster.mutex.Unlock()
	return cluster.withStatusLocked(object)
}

func (cluster *fakeCluster) withStatusLocked(object *unstructured.Unstructured) *unstructured.Unstructured {
	name := object.GetName()
	condition := func(conditionType string, status metav1.ConditionStatus, reason string, since time.Time) map[string]any {
		return map[string]any{
			"type": conditionType, "status": string(status), "reason": reason, "message": "",
			"observedGeneration": int64(0), "lastTransitionTime": since.UTC().Format(time.RFC3339),
		}
	}
	now := time.Now()
	mode, _, _ := unstructured.NestedString(object.Object, "spec", "operatingMode")
	var conditions []any
	switch {
	case cluster.behaviors[name] == podEnds:
		conditions = []any{condition("Finished", metav1.ConditionTrue, "PodSucceeded", now), condition("Ready", metav1.ConditionFalse, "PodTerminating", now)}
	case mode == "Suspended":
		conditions = []any{condition("Suspended", metav1.ConditionTrue, "PodTerminated", now), condition("Ready", metav1.ConditionFalse, "SandboxSuspended", now)}
	case cluster.behaviors[name] == podFindsNoNode:
		conditions = []any{condition("PodScheduled", metav1.ConditionFalse, "Unschedulable", now.Add(-time.Hour)), condition("Ready", metav1.ConditionFalse, "DependenciesNotReady", now)}
	case cluster.behaviors[name] == podStarts:
		conditions = []any{condition("PodScheduled", metav1.ConditionTrue, "PodScheduled", now), condition("Ready", metav1.ConditionFalse, "DependenciesNotReady", now)}
	default:
		conditions = []any{condition("Suspended", metav1.ConditionFalse, "NotSuspended", now), condition("Ready", metav1.ConditionTrue, "DependenciesReady", now)}
	}
	object = object.DeepCopy()
	_ = unstructured.SetNestedField(object.Object, name+"."+testNamespace+".svc.cluster.local", "status", "serviceFQDN")
	_ = unstructured.SetNestedSlice(object.Object, conditions, "status", "conditions")
	return object
}

// behave sets what the pod of a sandbox does, from now on.
func (cluster *fakeCluster) behave(sandboxName string, behavior podBehavior) {
	cluster.mutex.Lock()
	defer cluster.mutex.Unlock()
	cluster.behaviors[sandboxName] = behavior
}

func (cluster *fakeCluster) lingerAfterDelete(sandboxName string, reads int) {
	cluster.mutex.Lock()
	defer cluster.mutex.Unlock()
	cluster.lingerReads[sandboxName] = reads
}

func (cluster *fakeCluster) holdDeletes() (release func()) {
	hold := make(chan struct{})
	cluster.mutex.Lock()
	cluster.holdDelete = hold
	cluster.mutex.Unlock()
	return func() {
		cluster.mutex.Lock()
		cluster.holdDelete = nil
		cluster.mutex.Unlock()
		close(hold)
	}
}

func (cluster *fakeCluster) sandbox(t *testing.T, name string) *kube.Sandbox {
	t.Helper()
	object, err := cluster.client.Tracker().Get(kube.SandboxResource, testNamespace, name)
	if err != nil {
		t.Fatalf("sandbox %s: %v", name, err)
	}
	sandbox := &kube.Sandbox{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(object.(*unstructured.Unstructured).Object, sandbox); err != nil {
		t.Fatal(err)
	}
	return sandbox
}

func (cluster *fakeCluster) sandboxExists(name string) bool {
	_, err := cluster.client.Tracker().Get(kube.SandboxResource, testNamespace, name)
	return err == nil
}

func (cluster *fakeCluster) networkPolicyExists(name string) bool {
	_, err := cluster.client.Tracker().Get(networkPolicyResource, testNamespace, name)
	return err == nil
}

func testConfig() config.Config {
	return config.Config{
		Settings: kube.Settings{
			RuntimeClass: "gvisor", StateSize: resource.MustParse("2Gi"), EphemeralStorage: resource.MustParse("1Gi"),
			DNSServers: []string{"1.1.1.1", "8.8.8.8"},
		},
		CapacityTotal:      7,
		UnschedulableGrace: time.Minute,
	}
}

// startService serves a Server on a connection in memory, and returns a client
// that calls it the way the runner does.
func startService(t *testing.T, cluster *fakeCluster, registry *volume.Registry, cfg config.Config) pb.RemoteRuntimeClient {
	t.Helper()
	client := newTestKubeClient(cluster)
	listener := bufconn.Listen(1 << 20) // 1 MiB of buffer
	grpcServer := grpc.NewServer()
	pb.RegisterRemoteRuntimeServer(grpcServer, New(client, registry, cfg))
	go func() { _ = grpcServer.Serve(listener) }()
	t.Cleanup(grpcServer.Stop)

	connection, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = connection.Close() })
	return pb.NewRemoteRuntimeClient(connection)
}

func createRequest() *pb.CreateSandboxRequest {
	return &pb.CreateSandboxRequest{
		SandboxId:    testID,
		Kind:         pb.SandboxKind_SANDBOX_KIND_WORKSPACE,
		Image:        &pb.Image{Reference: testImage + ":1.19.0", Digest: testDigest},
		Resources:    &pb.Resources{MemoryBytes: 512 << 20, CpuPercent: 50, PidsLimit: 256}, // 512 MiB
		Egress:       pb.Egress_EGRESS_PUBLIC,
		BlockedCidrs: []string{"10.0.0.0/8", "169.254.0.0/16"},
		Labels:       map[string]string{"runner_id": "runner-0"},
	}
}

func (cluster *fakeCluster) networkPolicy(t *testing.T, name string) *networkingv1.NetworkPolicy {
	t.Helper()
	object, err := cluster.client.Tracker().Get(networkPolicyResource, testNamespace, name)
	if err != nil {
		t.Fatalf("network policy %s: %v", name, err)
	}
	policy := &networkingv1.NetworkPolicy{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(object.(*unstructured.Unstructured).Object, policy); err != nil {
		t.Fatal(err)
	}
	return policy
}

func (cluster *fakeCluster) sandboxCount(t *testing.T) int {
	t.Helper()
	list, err := cluster.client.Tracker().List(kube.SandboxResource, schema.GroupVersionKind{Group: "agents.x-k8s.io", Version: "v1beta1", Kind: "Sandbox"}, testNamespace)
	if err != nil {
		t.Fatal(err)
	}
	return len(list.(*unstructured.UnstructuredList).Items)
}

func newTestKubeClient(cluster *fakeCluster) *kube.Client {
	return kube.NewClient(cluster.client, testNamespace, time.Millisecond)
}
