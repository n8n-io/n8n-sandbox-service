// Build the host firewall rule that lets only the runner's user connect to the
// sandbox daemon proxy ports.

package network

import (
	"fmt"
	"net"
)

// RestrictProxyPortsScript returns a script that rejects a local connection to
// ports firstPort to lastPort of the loopback address listenIP from every user
// but runnerUID. Insert-if-absent, so it can run again.
func RestrictProxyPortsScript(listenIP net.IP, firstPort, lastPort, runnerUID int) string {
	command := "iptables"
	if listenIP.To4() == nil {
		command = "ip6tables"
	}
	// --syn: the kernel sends some packets of a closing connection without an
	// owner, and the negated owner match would reject the runner's own.
	rule := fmt.Sprintf("OUTPUT -p tcp -d %s --dport %d:%d --syn -m owner ! --uid-owner %d -j REJECT --reject-with tcp-reset",
		listenIP, firstPort, lastPort, runnerUID)
	return fmt.Sprintf(`set -eu
%[1]s -w 5 -C %[2]s 2>/dev/null \
  || %[1]s -w 5 -I %[2]s
`, command, rule)
}
