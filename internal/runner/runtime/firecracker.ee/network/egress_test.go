package network

import (
	"strings"
	"testing"

	"github.com/n8n-io/sandbox-service/internal/runner/runtime/netpolicy"
)

func TestForwardEgressRulesIncludesPrivateRanges(t *testing.T) {
	lines := forwardEgressRules("fc-sb-0", "fc-tap-0", "172.16.0.10")
	joined := strings.Join(lines, "\n")
	for _, cidr := range netpolicy.PrivateRangesV4 {
		if !strings.Contains(joined, cidr) {
			t.Fatalf("egress rules missing %s: %s", cidr, joined)
		}
	}
	if strings.Contains(joined, "MASQUERADE") {
		t.Fatalf("forward policy should not configure NAT: %s", joined)
	}
}

func TestForwardEgressRulesAllowsOnlyTheConfiguredGuest(t *testing.T) {
	lines := forwardEgressRules("fc-sb-0", "fc-tap-0", "192.0.2.10")
	if got, want := lines[0], "ip netns exec 'fc-sb-0' iptables -w 5 -A FORWARD -i 'fc-tap-0' ! -s '192.0.2.10' -j DROP"; got != want {
		t.Errorf("first rule = %q, want %q", got, want)
	}
	if got, want := lines[len(lines)-2], "ip netns exec 'fc-sb-0' iptables -w 5 -A FORWARD -i 'fc-tap-0' -j ACCEPT"; got != want {
		t.Errorf("penultimate rule = %q, want the TAP accept after every destination drop %q", got, want)
	}
	if got, want := lines[len(lines)-1], "ip netns exec 'fc-sb-0' iptables -w 5 -A FORWARD -i 'fc-uplink' -m conntrack --ctstate NEW -j DROP"; got != want {
		t.Errorf("last rule = %q, want %q", got, want)
	}
	if joined := strings.Join(lines, "\n"); strings.Contains(joined, "ESTABLISHED,RELATED") {
		t.Errorf("TAP rules must apply the source and destination drops to every connection state: %s", joined)
	}
}

// The block goes ahead of everything SetupScript appended, is keyed on the TAP
// like the rest of the policy, and is inserted only if absent.
func TestBlockEgressScriptInsertsATapKeyedDropFirst(t *testing.T) {
	script := BlockEgressScript(3, "fc-tap-0")
	for _, want := range []string{
		"set -eu",
		"ip netns exec 'fc-sb-3' iptables -w 5 -C FORWARD -i 'fc-tap-0' -j DROP",
		"|| ip netns exec 'fc-sb-3' iptables -w 5 -I FORWARD 1 -i 'fc-tap-0' -j DROP",
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("block egress script missing %q:\n%s", want, script)
		}
	}
	if strings.Contains(script, "-s ") || strings.Contains(script, "-d ") {
		t.Fatalf("block egress script must not match on addresses:\n%s", script)
	}
	if !strings.Contains(BlockEgressScript(0, ""), "'fc-tap-0'") {
		t.Fatal("empty tap device should fall back to the default")
	}
}
