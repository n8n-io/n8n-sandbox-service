// The agent-sandbox Sandbox object, the part of it that the adapter reads and
// writes, and what its status says about a sandbox.

package kube

import (
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/n8n-io/sandbox-service/internal/runner/runtime/remote/pb"
)

const (
	sandboxAPIVersion = "agents.x-k8s.io/v1beta1"
	sandboxKind       = "Sandbox"

	operatingModeRunning   = "Running"
	operatingModeSuspended = "Suspended"

	conditionReady        = "Ready"
	conditionSuspended    = "Suspended"
	conditionFinished     = "Finished"
	conditionPodScheduled = "PodScheduled"
	reasonUnschedulable   = "Unschedulable"

	// DaemonPort is the port of the sandbox daemon.
	DaemonPort = 8081
)

// SandboxResource is the Sandbox custom resource.
var SandboxResource = schema.GroupVersionResource{Group: "agents.x-k8s.io", Version: "v1beta1", Resource: "sandboxes"}

// Sandbox is the subset of the agent-sandbox Sandbox that the adapter uses. The
// real type comes with controller-runtime, which the adapter does not need.
type Sandbox struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              SandboxSpec   `json:"spec"`
	Status            SandboxStatus `json:"status,omitempty"`
}

// SandboxSpec is the spec of a Sandbox.
type SandboxSpec struct {
	// Service asks for a headless Service with the name of the Sandbox.
	Service bool `json:"service"`
	// OperatingMode is Running, or Suspended: the controller deletes the pod and
	// keeps the Sandbox, its Service and its volume claims.
	OperatingMode string `json:"operatingMode"`
	// FailedPodPolicy Retain keeps a pod that failed, so Finished shows it.
	FailedPodPolicy      string                `json:"failedPodPolicy"`
	VolumeClaimTemplates []VolumeClaimTemplate `json:"volumeClaimTemplates,omitempty"`
	PodTemplate          PodTemplate           `json:"podTemplate"`
}

// VolumeClaimTemplate names a claim that the controller creates for the Sandbox.
type VolumeClaimTemplate struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Spec corev1.PersistentVolumeClaimSpec `json:"spec"`
}

// PodTemplate is the pod of the Sandbox.
type PodTemplate struct {
	Metadata struct {
		Labels map[string]string `json:"labels,omitempty"`
	} `json:"metadata"`
	Spec corev1.PodSpec `json:"spec"`
}

// SandboxStatus is what the controller reports.
type SandboxStatus struct {
	ServiceFQDN string             `json:"serviceFQDN,omitempty"`
	Conditions  []metav1.Condition `json:"conditions,omitempty"`
}

func (sandbox *Sandbox) toUnstructured() (*unstructured.Unstructured, error) {
	sandbox.APIVersion, sandbox.Kind = sandboxAPIVersion, sandboxKind
	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(sandbox)
	if err != nil {
		return nil, err
	}
	return &unstructured.Unstructured{Object: content}, nil
}

func sandboxFromUnstructured(object *unstructured.Unstructured) (*Sandbox, error) {
	sandbox := &Sandbox{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(object.Object, sandbox); err != nil {
		return nil, err
	}
	return sandbox, nil
}

// Finished reports whether the pod ended, whatever the reason. A pod that the
// kubelet ends (an eviction, for one) has the phase Succeeded, so a clean end
// and a loss look the same: every finished sandbox is lost. The pod never
// restarts in place (restartPolicy Never), so its processes would be gone
// without the runner noticing.
func (sandbox *Sandbox) Finished() bool {
	return meta.IsStatusConditionTrue(sandbox.Status.Conditions, conditionFinished)
}

// Suspended reports whether the sandbox is meant to be stopped. It does not wait
// for the pod to go: see PodGone.
func (sandbox *Sandbox) Suspended() bool {
	return sandbox.Spec.OperatingMode == operatingModeSuspended
}

// PodGone reports whether the controller has ended the pod after a stop.
func (sandbox *Sandbox) PodGone() bool {
	return sandbox.Suspended() && sandbox.conditionIsTrue(conditionSuspended)
}

// Ready reports whether the pod runs and its readiness probe, which is
// port 8081 of the daemon, passes.
func (sandbox *Sandbox) Ready() bool {
	return !sandbox.Suspended() && sandbox.conditionIsTrue(conditionReady) && sandbox.Status.ServiceFQDN != ""
}

// conditionIsTrue ignores a condition that the controller wrote for an older
// spec: a Ready that is left from before a stop is not a Ready now.
func (sandbox *Sandbox) conditionIsTrue(conditionType string) bool {
	condition := meta.FindStatusCondition(sandbox.Status.Conditions, conditionType)
	return condition != nil && condition.Status == metav1.ConditionTrue &&
		condition.ObservedGeneration >= sandbox.Generation
}

// UnschedulableSince returns when no node could take the pod, if that is so.
func (sandbox *Sandbox) UnschedulableSince() (time.Time, bool) {
	condition := meta.FindStatusCondition(sandbox.Status.Conditions, conditionPodScheduled)
	if condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != reasonUnschedulable {
		return time.Time{}, false
	}
	return condition.LastTransitionTime.Time, true
}

// Merge patches for a stop and a start. A start records that the files, and
// not the memory, came back, until the next stop.
var (
	StopPatch  = fmt.Sprintf(`{"spec":{"operatingMode":%q},"metadata":{"annotations":{%q:null}}}`, operatingModeSuspended, keptAnnotation)
	StartPatch = fmt.Sprintf(`{"spec":{"operatingMode":%q},"metadata":{"annotations":{%q:%q}}}`, operatingModeRunning, keptAnnotation, keptFiles)
)

// Kept reports whether the sandbox runs after a stop: its files are from before
// the stop, and its processes are new.
func (sandbox *Sandbox) Kept() bool {
	return sandbox.Annotations[keptAnnotation] == keptFiles
}

// CreatedFrom reports whether the Sandbox came from this request, so that a
// repeat of a create can be told from another sandbox with the same ID.
func (sandbox *Sandbox) CreatedFrom(request *pb.CreateSandboxRequest) bool {
	return sandbox.Annotations[specHashAnnotation] == RequestHash(request)
}

// DaemonURL is the address of the daemon: the name of the Service of the
// Sandbox, which stays the same when a stop and a start give the pod a new IP.
func (sandbox *Sandbox) DaemonURL() string {
	if sandbox.Status.ServiceFQDN == "" {
		return ""
	}
	return fmt.Sprintf("http://%s:%d", sandbox.Status.ServiceFQDN, DaemonPort)
}

// HasMount reports whether the sandbox container mounts something at mountPath.
func (sandbox *Sandbox) HasMount(mountPath string) bool {
	for _, container := range sandbox.Spec.PodTemplate.Spec.Containers {
		for _, mount := range container.VolumeMounts {
			if mount.MountPath == mountPath {
				return true
			}
		}
	}
	return false
}
