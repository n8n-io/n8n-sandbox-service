package network

import (
	"net"
	"testing"
)

func TestRestrictProxyPortsScript(t *testing.T) {
	want := `set -eu
iptables -w 5 -C FC-PROXY-PORTS -p tcp -d 127.0.0.1 --dport 18081:18180 --syn -m owner ! --uid-owner 990 -j REJECT --reject-with tcp-reset 2>/dev/null && iptables -w 5 -C OUTPUT -j FC-PROXY-PORTS 2>/dev/null && exit 0
iptables-restore -w 5 --noflush <<'EOF'
*filter
:FC-PROXY-PORTS - [0:0]
-A FC-PROXY-PORTS -p tcp -d 127.0.0.1 --dport 18081:18180 --syn -m owner ! --uid-owner 990 -j REJECT --reject-with tcp-reset
COMMIT
EOF
iptables -w 5 -C OUTPUT -j FC-PROXY-PORTS 2>/dev/null \
  || iptables -w 5 -I OUTPUT -j FC-PROXY-PORTS
`
	if got := RestrictProxyPortsScript(net.ParseIP("127.0.0.1"), 18081, 18180, 990); got != want {
		t.Errorf("RestrictProxyPortsScript() =\n%s\nwant\n%s", got, want)
	}
}
