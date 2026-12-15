// The daemon endpoint of a sandbox, as an adapter reports it.

package remote

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/n8n-io/sandbox-service/internal/runner/runtime/remote/pb"
)

// refusedHeaders are headers that an endpoint must not set: the runner sets
// them itself, or they change how a request is framed or routed.
var refusedHeaders = map[string]struct{}{
	"Authorization": {}, "Host": {}, "Content-Type": {}, "Content-Length": {},
	"Connection": {}, "Keep-Alive": {}, "Proxy-Authenticate": {}, "Proxy-Authorization": {},
	"Proxy-Connection": {}, "Te": {}, "Trailer": {}, "Transfer-Encoding": {}, "Upgrade": {},
}

type daemonEndpoint struct {
	// baseURL has no trailing slash, query or fragment.
	baseURL string
	// headers are read-only.
	headers map[string]string
}

// parseEndpoint checks what an adapter reports. Its errors never include a
// header value, which can be a credential.
func parseEndpoint(endpoint *pb.DaemonEndpoint) (*daemonEndpoint, error) {
	if endpoint == nil {
		return nil, errors.New("adapter returned no daemon endpoint")
	}
	rawURL := endpoint.GetBaseUrl()
	baseURL, err := url.Parse(rawURL)
	if err != nil || (baseURL.Scheme != "http" && baseURL.Scheme != "https") || baseURL.Host == "" ||
		baseURL.User != nil || strings.ContainsAny(rawURL, "?#") {
		return nil, errors.New("adapter returned an invalid daemon base_url: want an absolute http or https URL without credentials, query or fragment")
	}
	// net/http refuses a name or value that is not valid when it sends the request.
	for name := range endpoint.GetHeaders() {
		if _, refused := refusedHeaders[http.CanonicalHeaderKey(name)]; refused {
			return nil, fmt.Errorf("adapter returned the daemon header %q, which the runner sets itself", name)
		}
	}
	return &daemonEndpoint{baseURL: strings.TrimSuffix(baseURL.String(), "/"), headers: endpoint.GetHeaders()}, nil
}
