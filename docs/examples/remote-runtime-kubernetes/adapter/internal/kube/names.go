// How a sandbox of the contract is named, and labeled, in Kubernetes.

package kube

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	// namePrefix keeps a name valid for the Service of the sandbox, which must
	// start with a letter, when the sandbox ID is a UUID that starts with a digit.
	namePrefix = "sbx-"

	managedByLabel = "app.kubernetes.io/managed-by"
	managedByValue = "remote-runtime-kubernetes-adapter"

	// The labels of the pod. The network policies select it with them.
	roleLabel = "sandbox.n8n.io/role"
	roleValue = "sandbox"
	idLabel   = "sandbox.n8n.io/id"

	kindLabel = "sandbox.n8n.io/kind"
	// contractLabelPrefix keeps the labels of the contract apart from the
	// labels of the adapter.
	contractLabelPrefix = "label.sandbox.n8n.io/"

	specHashAnnotation = "sandbox.n8n.io/spec-hash"
	// keptAnnotation is set while a sandbox runs after a stop, so that a repeat
	// of the start reports what the first start did: the files, not the memory.
	keptAnnotation = "sandbox.n8n.io/kept"
	keptFiles      = "FILES"
)

// InvalidArgumentError is a request that the platform cannot honour.
type InvalidArgumentError struct {
	Reason string
}

func (err *InvalidArgumentError) Error() string { return err.Reason }

func invalidArgument(format string, arguments ...any) error {
	return &InvalidArgumentError{Reason: fmt.Sprintf(format, arguments...)}
}

// SandboxName returns the name of the Sandbox of a sandbox ID, or an
// InvalidArgumentError when no object can have that name.
func SandboxName(sandboxID string) (string, error) {
	name := namePrefix + sandboxID
	if problems := validation.IsDNS1123Label(name); len(problems) > 0 {
		return "", invalidArgument("sandbox_id %q is not valid in a name: %s", sandboxID, strings.Join(problems, ", "))
	}
	return name, nil
}

// SandboxID is the sandbox ID of a Sandbox name.
func SandboxID(name string) string {
	return strings.TrimPrefix(name, namePrefix)
}

// contractLabelKey returns the label key for a label of the contract.
func contractLabelKey(key string) (string, error) {
	labelKey := contractLabelPrefix + key
	if problems := validation.IsQualifiedName(labelKey); len(problems) > 0 {
		return "", invalidArgument("label key %q is not a valid Kubernetes label key: %s", key, strings.Join(problems, ", "))
	}
	return labelKey, nil
}

// ContractLabelSelector returns the label selector for the Sandboxes of this
// adapter that have all the labels. It is false when no sandbox can have them.
func ContractLabelSelector(labels map[string]string) (string, bool) {
	requirements := []string{managedByLabel + "=" + managedByValue}
	for key, value := range labels {
		labelKey, err := contractLabelKey(key)
		if err != nil || len(validation.IsValidLabelValue(value)) > 0 {
			return "", false
		}
		requirements = append(requirements, labelKey+"="+value)
	}
	return strings.Join(requirements, ","), true
}

// ContractLabels returns the labels that the request gave the sandbox.
func (sandbox *Sandbox) ContractLabels() map[string]string {
	labels := map[string]string{}
	for key, value := range sandbox.Labels {
		if original, found := strings.CutPrefix(key, contractLabelPrefix); found {
			labels[original] = value
		}
	}
	return labels
}
