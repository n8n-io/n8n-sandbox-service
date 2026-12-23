package network

import (
	"net"
	"testing"
)

func TestRestrictProxyPortsScript(t *testing.T) {
	const match = " --dport 18081:18180 --syn -m owner ! --uid-owner 990 -j REJECT --reject-with tcp-reset"
	for _, tc := range []struct {
		listenIP, command, address string
	}{
		{"127.0.0.1", "iptables", "127.0.0.1"},
		{"::ffff:127.0.0.2", "iptables", "127.0.0.2"},
		{"::1", "ip6tables", "::1"},
	} {
		rule := "OUTPUT -p tcp -d " + tc.address + match
		want := "set -eu\n" +
			tc.command + " -w 5 -C " + rule + " 2>/dev/null \\\n" +
			"  || " + tc.command + " -w 5 -I " + rule + "\n"
		if got := RestrictProxyPortsScript(net.ParseIP(tc.listenIP), 18081, 18180, 990); got != want {
			t.Errorf("RestrictProxyPortsScript(%s) =\n%s\nwant\n%s", tc.listenIP, got, want)
		}
	}
}
