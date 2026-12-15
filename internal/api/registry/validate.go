// This file checks that the HTTP base URL a runner registers is an absolute
// https URL.

package registry

import (
	"net/url"
	"strings"
)

// IsValidRunnerHTTPBaseURL reports whether rawURL is an absolute https URL suitable
// for the API to dial runners (scheme + host required).
//
// https is required, not merely preferred: http.Transport applies
// TLSClientConfig only to https URLs, so an http base would silently downgrade
// proxied traffic to plaintext and put the runner API key on the wire.
func IsValidRunnerHTTPBaseURL(rawURL string) bool {
	parsedURL, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	scheme := strings.ToLower(parsedURL.Scheme)
	if scheme != "https" {
		return false
	}
	if parsedURL.Host == "" {
		return false
	}
	// Require absolute form "scheme://host..." so relative paths like "/runner" are rejected.
	if !strings.HasPrefix(strings.ToLower(rawURL), scheme+"://") {
		return false
	}
	return true
}
