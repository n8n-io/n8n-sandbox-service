// Build the host firewall rule that lets only the runner's user connect to the
// sandbox daemon proxy ports.

package network

import (
	"fmt"
	"net"
)

// proxyPortsChain is the runner's own iptables chain. OUTPUT jumps to it.
const proxyPortsChain = "FC-PROXY-PORTS"

// RestrictProxyPortsScript returns a script that rejects a local connection to
// ports firstPort to lastPort of the IPv4 loopback address listenIP from every
// user but runnerUID.
//
// iptables-restore replaces the chain in one commit. This removes a rule for an
// earlier port range, and the ports stay restricted during the change. It runs
// only when the rule or the jump is missing, because concurrent nf_tables
// commits queue up.
func RestrictProxyPortsScript(listenIP net.IP, firstPort, lastPort, runnerUID int) string {
	// --syn: the kernel sends some packets of a closing connection without an
	// owner, and the negated owner match would reject the runner's own.
	rule := fmt.Sprintf("%s -p tcp -d %s --dport %d:%d --syn -m owner ! --uid-owner %d -j REJECT --reject-with tcp-reset",
		proxyPortsChain, listenIP, firstPort, lastPort, runnerUID)
	return fmt.Sprintf(`set -eu
iptables -w 5 -C %[2]s 2>/dev/null && iptables -w 5 -C OUTPUT -j %[1]s 2>/dev/null && exit 0
iptables-restore -w 5 --noflush <<'EOF'
*filter
:%[1]s - [0:0]
-A %[2]s
COMMIT
EOF
iptables -w 5 -C OUTPUT -j %[1]s 2>/dev/null \
  || iptables -w 5 -I OUTPUT -j %[1]s
`, proxyPortsChain, rule)
}
