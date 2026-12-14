// Package probes holds the health and metrics paths that the API and the runner
// serve without auth or an access-log line.
package probes

import "net/http"

// Paths is a set of such paths. Each one is served on a GET route, and
// ServeMux also serves HEAD on a GET route.
type Paths map[string]struct{}

// New returns a Paths holding paths.
func New(paths ...string) Paths {
	pathSet := make(Paths, len(paths))
	for _, path := range paths {
		pathSet[path] = struct{}{}
	}
	return pathSet
}

// Public reports whether request skips auth and the access log.
func (p Paths) Public(request *http.Request) bool {
	_, ok := p[request.URL.Path]
	return ok && isGetOrHead(request.Method)
}

// RejectOtherMethods answers any other method on p with the same 405 ServeMux
// sends. Placed between the logging and auth middleware, the 405 is logged and
// never reaches the metrics middleware, so the method cannot add a series.
func (p Paths) RejectOtherMethods(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if _, ok := p[request.URL.Path]; ok && !isGetOrHead(request.Method) {
			writer.Header().Set("Allow", "GET, HEAD")
			http.Error(writer, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}
		next.ServeHTTP(writer, request)
	})
}

func isGetOrHead(method string) bool {
	return method == http.MethodGet || method == http.MethodHead
}
