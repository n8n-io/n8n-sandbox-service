// Tests what the status of a Sandbox says: lost, ready, stopped.

package kube

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/n8n-io/sandbox-service/internal/runner/runtime/remote/pb"
)

func condition(conditionType string, status metav1.ConditionStatus, reason string, generation int64) metav1.Condition {
	return metav1.Condition{Type: conditionType, Status: status, Reason: reason, ObservedGeneration: generation, LastTransitionTime: metav1.NewTime(time.Unix(1000, 0))}
}

func sandboxWith(mode string, generation int64, conditions ...metav1.Condition) *Sandbox {
	sandbox := &Sandbox{Spec: SandboxSpec{OperatingMode: mode}, Status: SandboxStatus{ServiceFQDN: "sbx-a.ns.svc.cluster.local", Conditions: conditions}}
	sandbox.Generation = generation
	return sandbox
}

func TestEverySandboxWithAFinishedPodIsLost(t *testing.T) {
	// A pod that the kubelet ends, an eviction for one, has the phase Succeeded.
	for _, reason := range []string{"PodSucceeded", "PodFailed", "SomethingNew"} {
		sandbox := sandboxWith("Running", 3, condition("Finished", metav1.ConditionTrue, reason, 1), condition("Ready", metav1.ConditionTrue, "DependenciesReady", 3))
		if !sandbox.Finished() {
			t.Errorf("Finished=True/%s is not lost", reason)
		}
	}
	for name, sandbox := range map[string]*Sandbox{
		"not finished": sandboxWith("Running", 1, condition("Finished", metav1.ConditionFalse, "NotFinished", 1)),
		"no condition": sandboxWith("Running", 1),
	} {
		if sandbox.Finished() {
			t.Errorf("%s: reported lost", name)
		}
	}
}

func TestReadyIgnoresAConditionFromBeforeTheLastChange(t *testing.T) {
	ready := condition("Ready", metav1.ConditionTrue, "DependenciesReady", 2)
	tests := []struct {
		name    string
		sandbox *Sandbox
		want    bool
	}{
		{"ready now", sandboxWith("Running", 2, ready), true},
		{"ready for a later generation", sandboxWith("Running", 1, ready), true},
		{"ready from before a stop and a start", sandboxWith("Running", 4, ready), false},
		{"not ready", sandboxWith("Running", 2, condition("Ready", metav1.ConditionFalse, "DependenciesNotReady", 2)), false},
		{"stopped, with a stale ready", sandboxWith("Suspended", 2, ready), false},
		{"no Service name yet", func() *Sandbox {
			sandbox := sandboxWith("Running", 2, ready)
			sandbox.Status.ServiceFQDN = ""
			return sandbox
		}(), false},
	}
	for _, test := range tests {
		if got := test.sandbox.Ready(); got != test.want {
			t.Errorf("%s: Ready = %v, want %v", test.name, got, test.want)
		}
	}
}

func TestPodGoneNeedsTheSuspendedConditionOfThisStop(t *testing.T) {
	suspended := condition("Suspended", metav1.ConditionTrue, "PodTerminated", 2)
	tests := []struct {
		name    string
		sandbox *Sandbox
		want    bool
	}{
		{"stopped", sandboxWith("Suspended", 2, suspended), true},
		{"pod still ending", sandboxWith("Suspended", 2, condition("Suspended", metav1.ConditionFalse, "PodTerminating", 2)), false},
		{"condition of an earlier stop", sandboxWith("Suspended", 3, suspended), false},
		{"running again, old condition", sandboxWith("Running", 2, suspended), false},
	}
	for _, test := range tests {
		if got := test.sandbox.PodGone(); got != test.want {
			t.Errorf("%s: PodGone = %v, want %v", test.name, got, test.want)
		}
	}
	if !sandboxWith("Suspended", 2).Suspended() || sandboxWith("Running", 2).Suspended() {
		t.Error("Suspended follows the operating mode, also while the pod ends")
	}
}

func TestUnschedulableSince(t *testing.T) {
	since, found := sandboxWith("Running", 1, condition("PodScheduled", metav1.ConditionFalse, "Unschedulable", 1)).UnschedulableSince()
	if !found || !since.Equal(time.Unix(1000, 0)) {
		t.Errorf("since = %v, %v", since, found)
	}
	for _, other := range []metav1.Condition{
		condition("PodScheduled", metav1.ConditionTrue, "PodScheduled", 1),
		condition("PodScheduled", metav1.ConditionFalse, "PodAbsent", 1),
		condition("PodScheduled", metav1.ConditionFalse, "SchedulingGated", 1),
	} {
		if _, found := sandboxWith("Running", 1, other).UnschedulableSince(); found {
			t.Errorf("%s/%s is not unschedulable", other.Status, other.Reason)
		}
	}
}

func TestDaemonURLIsTheServiceName(t *testing.T) {
	if got := sandboxWith("Running", 1).DaemonURL(); got != "http://sbx-a.ns.svc.cluster.local:8081" {
		t.Errorf("DaemonURL = %q", got)
	}
	if got := (&Sandbox{}).DaemonURL(); got != "" {
		t.Errorf("DaemonURL without a Service = %q", got)
	}
}

func TestKeptFollowsTheStartAndStopPatches(t *testing.T) {
	sandbox := &Sandbox{}
	if sandbox.Kept() {
		t.Error("a sandbox that was never stopped has not kept its files")
	}
	sandbox.Annotations = map[string]string{keptAnnotation: keptFiles}
	if !sandbox.Kept() {
		t.Error("the start annotation says the files were kept")
	}
	if StartPatch != `{"spec":{"operatingMode":"Running"},"metadata":{"annotations":{"sandbox.n8n.io/kept":"FILES"}}}` ||
		StopPatch != `{"spec":{"operatingMode":"Suspended"},"metadata":{"annotations":{"sandbox.n8n.io/kept":null}}}` {
		t.Errorf("patches: %s %s", StartPatch, StopPatch)
	}
}

func TestCreatedFromTellsARepeatFromAnotherRequest(t *testing.T) {
	request := &pb.CreateSandboxRequest{SandboxId: "a", Labels: map[string]string{"x": "1", "y": "2", "z": "3"}, Env: map[string]string{"A": "1", "B": "2"}}
	sandbox := &Sandbox{}
	sandbox.Annotations = map[string]string{specHashAnnotation: RequestHash(request)}
	for range 20 { // The order of a map changes between runs.
		if !sandbox.CreatedFrom(&pb.CreateSandboxRequest{SandboxId: "a", Labels: map[string]string{"z": "3", "y": "2", "x": "1"}, Env: map[string]string{"B": "2", "A": "1"}}) {
			t.Fatal("the same request has another hash")
		}
	}
	if sandbox.CreatedFrom(&pb.CreateSandboxRequest{SandboxId: "a", Egress: pb.Egress_EGRESS_NONE}) {
		t.Error("another request has the same hash")
	}
}
