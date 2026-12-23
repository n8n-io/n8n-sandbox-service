// Build the iptables rules that block the egress of a sandbox: all of it for
// egress none, and private IPv4 ranges otherwise.

package network

import (
	"fmt"

	"github.com/n8n-io/sandbox-service/internal/runner/runtime/netpolicy"
	"github.com/n8n-io/sandbox-service/internal/shellquote"
)

// BlockEgressScript returns a script that inserts a DROP for the TAP ahead of
// the FORWARD rules SetupScript appended, keyed on the interface like those.
// Insert-if-absent, so a retried activation adds nothing. FORWARD is the only
// way out: the daemon proxy dials the guest from inside the namespace and never
// traverses it, and guest DNS goes to public resolvers, so the rule covers it.
// Teardown deletes the namespace, so there is nothing to undo.
func BlockEgressScript(slot int, tapDevice string) string {
	quote := shellquote.Quote
	if tapDevice == "" {
		tapDevice = defaultTapIface
	}
	netns, tap := quote(NetnsName(slot)), quote(tapDevice)
	return fmt.Sprintf(`set -eu
ip netns exec %s iptables -w 5 -C FORWARD -i %s -j DROP 2>/dev/null \
  || ip netns exec %s iptables -w 5 -I FORWARD 1 -i %s -j DROP
`, netns, tap, netns, tap)
}

// forwardEgressRules returns iptables FORWARD rules applied inside a sandbox
// netns to allow only the configured guest address, block private IPv4 ranges,
// and refuse new connections arriving through the uplink.
func forwardEgressRules(netns, tapIface, guestIP string) []string {
	quote := shellquote.Quote
	lines := []string{
		fmt.Sprintf("ip netns exec %s iptables -w 5 -A FORWARD -i %s ! -s %s -j DROP",
			quote(netns), quote(tapIface), quote(guestIP)),
	}
	for _, cidr := range netpolicy.PrivateRangesV4 {
		lines = append(lines, fmt.Sprintf("ip netns exec %s iptables -w 5 -A FORWARD -i %s -d %s -j DROP",
			quote(netns), quote(tapIface), quote(cidr)))
	}
	lines = append(lines,
		fmt.Sprintf("ip netns exec %s iptables -w 5 -A FORWARD -i %s -j ACCEPT",
			quote(netns), quote(tapIface)),
		fmt.Sprintf("ip netns exec %s iptables -w 5 -A FORWARD -i %s -m conntrack --ctstate NEW -j DROP",
			quote(netns), quote(uplinkIfaceName)),
	)
	return lines
}
