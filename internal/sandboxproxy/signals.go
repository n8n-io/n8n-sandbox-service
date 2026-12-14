// Package sandboxproxy holds what the API and runner proxies share across the
// two proxy hops: the response headers the runner uses to signal sandbox state
// to the API and the client, and the relay of early upload refusals.
package sandboxproxy

import "net/http"

// SandboxGoneHeader is set by the runner when a sandbox ID is no longer tracked.
const SandboxGoneHeader = "X-Sandbox-Gone"

// MarkSandboxGone sets the response header that tells the API to drop its store row.
func MarkSandboxGone(header http.Header) {
	header.Set(SandboxGoneHeader, "1")
}

// SandboxRestartedHeader is set by the runner on the request it refuses because
// the sandbox had to be restarted under it. It is the channel that survives both
// proxy hops unambiguously: the runner's error bodies and the API's do not have
// the same shape, and a proxied response passes the runner's body through
// untouched, so a client cannot rely on one JSON field appearing everywhere.
const SandboxRestartedHeader = "X-Sandbox-Restarted"

// MarkSandboxRestarted sets the response header that tells the client its sandbox
// came back without the state it had.
func MarkSandboxRestarted(header http.Header) {
	header.Set(SandboxRestartedHeader, "1")
}

// StripSignals removes every signal header from header. The runner applies it to
// daemon responses, which the guest controls.
func StripSignals(header http.Header) {
	header.Del(SandboxGoneHeader)
	header.Del(SandboxRestartedHeader)
}

// RunnerReportsSandboxGone reports whether a runner HTTP response means the sandbox
// was deleted or is otherwise unknown to that runner. Only the header
// counts, since the runner relays daemon bodies.
func RunnerReportsSandboxGone(resp *http.Response) bool {
	return resp != nil && resp.Header.Get(SandboxGoneHeader) == "1"
}
