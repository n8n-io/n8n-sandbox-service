// Define the API metrics for code requests and sandbox creation.

package metrics

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

func buildCodeMetrics(registry *prometheus.Registry) (*prometheus.CounterVec, *prometheus.HistogramVec) {
	requests := prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   Namespace,
		Name:        "code_requests_total",
		Help:        "Code requests by scope type, operation and outcome.",
		ConstLabels: prometheus.Labels{"role": RoleAPI},
	}, []string{"scope_type", "operation", "outcome"})
	createTime := prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace:   Namespace,
		Name:        "code_sandbox_create_duration_seconds",
		Help:        "Time to create a code sandbox in seconds, by scope type.",
		Buckets:     containerOpBuckets,
		ConstLabels: prometheus.Labels{"role": RoleAPI},
	}, []string{"scope_type"})
	registry.MustRegister(requests, createTime)
	return requests, createTime
}

// ObserveCodeRequest records a code request. Pass fixed labels, not scope IDs.
func (r *APIRecorder) ObserveCodeRequest(scopeType, operation, outcome string) {
	if r == nil || r.reg == nil {
		return
	}
	r.codeRequests.WithLabelValues(scopeType, operation, outcome).Inc()
}

// ObserveCodeCreate records how long a code sandbox creation took.
func (r *APIRecorder) ObserveCodeCreate(scopeType string, duration time.Duration) {
	if r == nil || r.reg == nil {
		return
	}
	r.codeCreateTime.WithLabelValues(scopeType).Observe(duration.Seconds())
}
