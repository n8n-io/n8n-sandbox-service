// Record code requests at the API, including refusals before sandbox lookup.

package api

import (
	"log/slog"
	"net/http"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/n8n-io/sandbox-service/internal/api/store"
	"github.com/n8n-io/sandbox-service/internal/metrics"
)

// RegisterCodeSandboxCounts reads the shared store once per scrape.
func RegisterCodeSandboxCounts(recorder *metrics.APIRecorder, sandboxStore store.SandboxStore) {
	if !recorder.Enabled() {
		return
	}
	recorder.Registry().MustRegister(&codeSandboxCollector{
		store: sandboxStore,
		desc: prometheus.NewDesc(
			prometheus.BuildFQName(metrics.Namespace, "", "code_sandboxes"),
			"Current number of code sandboxes by scope type and state.",
			[]string{"scope_type", "state"}, prometheus.Labels{"role": metrics.RoleAPI},
		),
	})
}

type codeSandboxCollector struct {
	store store.SandboxStore
	desc  *prometheus.Desc
}

func (c *codeSandboxCollector) Describe(descriptions chan<- *prometheus.Desc) {
	descriptions <- c.desc
}

func (c *codeSandboxCollector) Collect(samples chan<- prometheus.Metric) {
	countsByGroup, err := c.store.CodeSandboxCounts()
	if err != nil {
		slog.Warn("metrics: count code sandboxes", "error", err)
		return
	}
	for group, count := range countsByGroup {
		samples <- prometheus.MustNewConstMetric(c.desc, prometheus.GaugeValue, float64(count), group.ScopeType, group.State)
	}
}

type codeResponseWriter struct {
	*statusWriter
	scopeType string // Empty until the handler has a group, even if the group is unknown.
}

func setCodeScope(writer http.ResponseWriter, group string) {
	if response, ok := writer.(*codeResponseWriter); ok {
		response.scopeType = store.CodeScopeType(group)
	}
}

func codeRequests(recorder *metrics.APIRecorder, operation string, next http.HandlerFunc) http.HandlerFunc {
	if !recorder.Enabled() {
		return next
	}
	return func(writer http.ResponseWriter, request *http.Request) {
		tracked := &recoveryResponseWriter{ResponseWriter: writer}
		response := &codeResponseWriter{statusWriter: &statusWriter{ResponseWriter: tracked, status: http.StatusOK}}
		defer func() {
			recovered := recover()
			outcome := response.outcome(operation)
			if recovered != nil {
				// RecoveryMiddleware can only send a 500 before the response starts.
				outcome = "5xx"
				if tracked.wroteHeader || recovered == http.ErrAbortHandler { //nolint:errorlint // net/http compares the panic value by identity.
					outcome = "aborted"
				}
			}
			if response.scopeType == "" {
				response.scopeType = "unknown"
			}
			recorder.ObserveCodeRequest(response.scopeType, operation, outcome)
			if recovered != nil {
				panic(recovered)
			}
		}()
		next(response, request)
	}
}

func (r *codeResponseWriter) outcome(operation string) string {
	switch {
	case r.status == http.StatusTooManyRequests:
		// Tenant limits run before body decoding or access to the sandbox.
		if r.scopeType == "" {
			return "tenant_429"
		}
		return "upstream_429"
	case r.status >= 500:
		return "5xx"
	case r.status >= 400:
		return "4xx"
	case r.status >= 300:
		return "3xx"
	case operation == "create" && r.status == http.StatusCreated:
		return "created"
	case operation == "create":
		return "reused"
	default:
		return "success"
	}
}
