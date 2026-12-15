// The daemon endpoint of a sandbox, as an adapter reports it.

package remote

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"golang.org/x/net/http/httpguts"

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
	if err != nil || (baseURL.Scheme != "http" && baseURL.Scheme != "https") || baseURL.Hostname() == "" ||
		baseURL.User != nil || strings.ContainsAny(rawURL, "?#") {
		return nil, errors.New("adapter returned an invalid daemon base_url: want an absolute http or https URL without credentials, query or fragment")
	}
	canonicalNames := map[string]struct{}{}
	for name, value := range endpoint.GetHeaders() {
		if !httpguts.ValidHeaderFieldName(name) || !httpguts.ValidHeaderFieldValue(value) {
			return nil, fmt.Errorf("adapter returned an invalid daemon header %q", name)
		}
		canonicalName := http.CanonicalHeaderKey(name)
		if _, refused := refusedHeaders[canonicalName]; refused {
			return nil, fmt.Errorf("adapter returned the daemon header %q, which an endpoint must not set", name)
		}
		if _, duplicate := canonicalNames[canonicalName]; duplicate {
			return nil, fmt.Errorf("adapter returned the daemon header %q twice, with different capitalisation", name)
		}
		canonicalNames[canonicalName] = struct{}{}
	}
	return &daemonEndpoint{baseURL: strings.TrimRight(baseURL.String(), "/"), headers: endpoint.GetHeaders()}, nil
}
