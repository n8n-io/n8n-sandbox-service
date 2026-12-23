// Package httperror defines the error body shared by the API, runner and task daemon.
package httperror

// Body carries the HTTP status and an optional machine-readable reason.
type Body struct {
	Error  string `json:"error"`
	Code   int    `json:"code"`
	Reason string `json:"reason,omitempty"`
}
