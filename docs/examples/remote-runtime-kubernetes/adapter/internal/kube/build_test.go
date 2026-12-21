// Tests how a request becomes a Sandbox: the image, the limits and the egress rules.

package kube

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/n8n-io/sandbox-service/internal/runner/runtime/remote/pb"
)

const digest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func TestImageReferenceRunsExactlyTheDigest(t *testing.T) {
	tests := []struct {
		name      string
		reference string
		digest    string
		want      string
		invalid   bool
	}{
		{name: "name only", reference: "ghcr.io/n8n-io/sandbox", digest: digest, want: "ghcr.io/n8n-io/sandbox@" + digest},
		{name: "name and tag", reference: "ghcr.io/n8n-io/sandbox:1.19.0", digest: digest, want: "ghcr.io/n8n-io/sandbox:1.19.0@" + digest},
		{name: "the same digest already in it", reference: "ghcr.io/n8n-io/sandbox@" + digest, digest: digest, want: "ghcr.io/n8n-io/sandbox@" + digest},
		{name: "another digest in it", reference: "ghcr.io/n8n-io/sandbox@sha256:" + strings.Repeat("b", 64), digest: digest, invalid: true},
		{name: "no digest", reference: "ghcr.io/n8n-io/sandbox", invalid: true},
		{name: "digest in capitals", reference: "ghcr.io/n8n-io/sandbox", digest: "sha256:" + strings.Repeat("A", 64), invalid: true},
		{name: "other algorithm", reference: "ghcr.io/n8n-io/sandbox", digest: "sha512:" + strings.Repeat("a", 64), invalid: true},
		{name: "empty reference", reference: "", digest: digest, invalid: true},
		{name: "white space in the reference", reference: "a b", digest: digest, invalid: true},
	}
	for _, test := range tests {
		got, err := imageReference(&pb.Image{Reference: test.reference, Digest: test.digest})
		if test.invalid != (err != nil) || got != test.want {
			t.Errorf("%s: got %q, %v", test.name, got, err)
		}
	}
}

func TestEgressRules(t *testing.T) {
	rules, err := egressRules(&pb.CreateSandboxRequest{Egress: pb.Egress_EGRESS_PUBLIC, BlockedCidrs: []string{"10.1.2.3/8", "169.254.0.0/16"}})
	if err != nil || len(rules) != 1 {
		t.Fatalf("rules = %v, err = %v", rules, err)
	}
	block := rules[0].To[0].IPBlock
	if block.CIDR != "0.0.0.0/0" || strings.Join(block.Except, " ") != "10.0.0.0/8 169.254.0.0/16" {
		t.Errorf("block = %+v, want every blocked range, as a network", block)
	}

	if rules, err := egressRules(&pb.CreateSandboxRequest{Egress: pb.Egress_EGRESS_NONE}); err != nil || len(rules) != 0 {
		t.Errorf("none: rules = %v, err = %v", rules, err)
	}
	if rules, err := egressRules(&pb.CreateSandboxRequest{Egress: pb.Egress_EGRESS_PUBLIC}); err != nil || len(rules) != 1 || len(rules[0].To[0].IPBlock.Except) != 0 {
		t.Errorf("public without blocked ranges: rules = %v, err = %v", rules, err)
	}
	// An IPv4-mapped address is IPv6 for Kubernetes, and the contract has IPv4 only.
	for _, cidr := range []string{"::ffff:10.0.0.0/104", "2001:db8::/32", "10.0.0.0/33", "bad"} {
		if _, err := egressRules(&pb.CreateSandboxRequest{Egress: pb.Egress_EGRESS_PUBLIC, BlockedCidrs: []string{cidr}}); err == nil {
			t.Errorf("blocked CIDR %q was accepted", cidr)
		}
	}
}

func TestSandboxResources(t *testing.T) {
	settings := Settings{StateSize: resource.MustParse("2Gi"), EphemeralStorage: resource.MustParse("1Gi")}
	limits, size, err := sandboxResources(settings, &pb.Resources{MemoryBytes: 256 << 20, CpuPercent: 150, DiskBytes: 3 << 30, PidsLimit: 256}) // 256 MiB, 3 GiB
	if err != nil {
		t.Fatal(err)
	}
	if limits.Memory().Cmp(resource.MustParse("256Mi")) != 0 || limits.Cpu().MilliValue() != 1500 || size.Cmp(resource.MustParse("3Gi")) != 0 {
		t.Errorf("limits = %v, state size = %v", limits, size)
	}
	if _, found := limits[corev1.ResourceName("pids")]; found {
		t.Error("a pod has no per-pod limit for processes")
	}

	limits, size, err = sandboxResources(settings, nil)
	if err != nil || len(limits) != 1 || size.Cmp(resource.MustParse("2Gi")) != 0 {
		t.Errorf("no limits: %v, %v, %v", limits, size, err)
	}
	for _, request := range []*pb.Resources{{MemoryBytes: -1}, {CpuPercent: -1}, {DiskBytes: -1}} {
		if _, _, err := sandboxResources(settings, request); err == nil {
			t.Errorf("%v was accepted", request)
		}
	}
}

func TestEnvironmentIsSortedAndValidated(t *testing.T) {
	env, err := environment(map[string]string{"B": "2", "A": "1", "CODE_DAEMON_RUNTIMES_FILE": "/mnt/code-runtime/runtimes.json"})
	if err != nil || len(env) != 3 || env[0].Name != "A" || env[1].Name != "B" || env[2].Name != "CODE_DAEMON_RUNTIMES_FILE" {
		t.Errorf("env = %v, err = %v", env, err)
	}
	for _, name := range []string{"", "1A", "A B", "A=B"} {
		if _, err := environment(map[string]string{name: "x"}); err == nil {
			t.Errorf("env name %q was accepted", name)
		}
	}
}

func TestCheckVolumeMounts(t *testing.T) {
	if err := CheckVolumeMounts([]string{"/mnt/a", "/mnt/code-runtime", "/mnt/a/b"}); err != nil {
		t.Errorf("valid paths: %v", err)
	}
	for _, mountPath := range []string{"", "mnt/a", "/mnt", "/mnt/", "/etc", "/home/user", "/mnt/../etc", "/mnt//a", "/mnt/a/"} {
		if err := CheckVolumeMounts([]string{mountPath}); err == nil {
			t.Errorf("mount path %q was accepted", mountPath)
		}
	}
	if err := CheckVolumeMounts([]string{"/mnt/a", "/mnt/a"}); err == nil {
		t.Error("a path used twice was accepted")
	}
}
