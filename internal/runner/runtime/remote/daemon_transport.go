// Build the HTTP transport for the daemon endpoint when the runner presents a
// client certificate to it.

package remote

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/n8n-io/sandbox-service/internal/grpctls"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
)

// errDaemonNotHTTPS ends a create or a wake at once: retrying cannot make the
// endpoint https.
var errDaemonNotHTTPS = errors.New("the daemon endpoint must be https, because the runner's daemon TLS is configured")

// daemonTLSTransport refuses a request that is not https, so none goes out in clear text.
type daemonTLSTransport struct {
	*http.Transport
}

func (daemon daemonTLSTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.Scheme != "https" {
		// A RoundTripper must close the body of a request it refuses.
		if request.Body != nil {
			_ = request.Body.Close()
		}
		return nil, errDaemonNotHTTPS
	}
	return daemon.Transport.RoundTrip(request)
}

// newDaemonTransport returns NoProxyTransport without the daemon TLS settings,
// and a clone of it with them, so it still ignores the environment's proxy.
func (cfg Config) newDaemonTransport() (http.RoundTripper, error) {
	if cfg.DaemonCAFile == "" {
		return runnerruntime.NoProxyTransport, nil
	}
	tlsConfig, err := grpctls.NewClientTLSConfig(cfg.DaemonCAFile, cfg.DaemonCertFile, cfg.DaemonKeyFile, "")
	if err != nil {
		return nil, fmt.Errorf("load the daemon TLS settings: %w", err)
	}
	transport := runnerruntime.NoProxyTransport.Clone()
	transport.TLSClientConfig = tlsConfig
	return daemonTLSTransport{transport}, nil
}
