// Tests the names and the labels of the objects of a sandbox.

package kube

import (
	"errors"
	"strings"
	"testing"
)

func TestSandboxNameIsValidForAServiceWhateverTheIDStartsWith(t *testing.T) {
	for _, sandboxID := range []string{
		"0a1b2c3d-0000-4000-8000-000000000001", // starts with a digit, as 10 of 16 UUIDs do
		"fa1b2c3d-0000-4000-8000-000000000001",
	} {
		name, err := SandboxName(sandboxID)
		if err != nil || name != "sbx-"+sandboxID || SandboxID(name) != sandboxID {
			t.Errorf("SandboxName(%q) = %q, %v", sandboxID, name, err)
		}
		if name[0] < 'a' || name[0] > 'z' {
			t.Errorf("name %q must start with a letter", name)
		}
	}
}

func TestSandboxNameRefusesAnIDThatNoObjectCanHave(t *testing.T) {
	for _, sandboxID := range []string{"", "ABC", "a.b", "a_b", "a b", "a/b", "-", strings.Repeat("a", 60), "../x"} {
		_, err := SandboxName(sandboxID)
		var invalid *InvalidArgumentError
		if !errors.As(err, &invalid) {
			t.Errorf("SandboxName(%q) err = %v, want InvalidArgumentError", sandboxID, err)
		}
	}
}

func TestContractLabelsRoundTrip(t *testing.T) {
	request := map[string]string{"runner_id": "runner-0", "tenant.id": "acme", "empty": ""}
	labels, err := sandboxLabels(request)
	if err != nil {
		t.Fatal(err)
	}
	sandbox := &Sandbox{}
	sandbox.Labels = labels
	got := sandbox.ContractLabels()
	if len(got) != len(request) {
		t.Fatalf("labels = %v, want %v: the labels of the adapter are not the labels of the request", got, request)
	}
	for key, value := range request {
		if got[key] != value {
			t.Errorf("label %s = %q, want %q", key, got[key], value)
		}
	}
	if labels[managedByLabel] != managedByValue {
		t.Errorf("labels = %v, want the label of the adapter", labels)
	}
}

func TestContractLabelSelector(t *testing.T) {
	selector, possible := ContractLabelSelector(map[string]string{"runner_id": "runner-0"})
	if !possible || !strings.Contains(selector, managedByLabel+"="+managedByValue) || !strings.Contains(selector, contractLabelPrefix+"runner_id=runner-0") {
		t.Errorf("selector = %q, %v", selector, possible)
	}
	selector, possible = ContractLabelSelector(nil)
	if !possible || selector != managedByLabel+"="+managedByValue {
		t.Errorf("no labels: selector = %q, %v", selector, possible)
	}
	for _, labels := range []map[string]string{
		{"a/b": "x"}, {"": "x"}, {"key": strings.Repeat("x", 64)}, {"key": "a,b=c"}, {"key": "!"},
	} {
		if _, possible := ContractLabelSelector(labels); possible {
			t.Errorf("labels %v cannot be on a sandbox, so no selector", labels)
		}
	}
}

func TestSandboxLabelsRefuseWhatKubernetesRefuses(t *testing.T) {
	for _, labels := range []map[string]string{{"a/b": "x"}, {"-a": "x"}, {"a": "-x"}, {"a": strings.Repeat("x", 64)}, {"a": "has space"}} {
		if _, err := sandboxLabels(labels); err == nil {
			t.Errorf("sandboxLabels(%v) = nil, want an error", labels)
		}
	}
}
