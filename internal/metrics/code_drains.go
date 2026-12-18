// This file defines the metrics of code sandbox drains.

package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// Results of a code sandbox drain used with ObserveCodeDrainEnded.
const (
	// CodeDrainResultDrained is a sandbox that the code drainer deleted, after
	// its runner answered that the removal stopped no task.
	CodeDrainResultDrained = "drained"
	// CodeDrainResultTimeout is a sandbox that the code drainer deleted after
	// its runner removed it at the end of the grace period, or that the drain
	// timeout sweep deleted.
	CodeDrainResultTimeout = "timeout"
	// CodeDrainResultOther is a draining sandbox that a delete that is not
	// part of its drain removed.
	CodeDrainResultOther = "other"
)

// buildCodeDrainMetrics registers the counters of code sandbox drains.
func buildCodeDrainMetrics(reg *prometheus.Registry) (started prometheus.Counter, ended *prometheus.CounterVec) {
	started = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace:   Namespace,
		Name:        "code_sandbox_drains_started_total",
		Help:        "Code sandboxes that started to drain.",
		ConstLabels: prometheus.Labels{"role": RoleAPI},
	})
	ended = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace:   Namespace,
			Name:        "code_sandbox_drains_ended_total",
			Help:        "Draining code sandboxes that the API deleted, labeled by result: drained, timeout or other.",
			ConstLabels: prometheus.Labels{"role": RoleAPI},
		},
		[]string{"result"},
	)
	reg.MustRegister(started, ended)
	return started, ended
}

// ObserveCodeDrainsStarted records count code sandboxes that started to
// drain. A nil recorder records nothing.
func (r *APIRecorder) ObserveCodeDrainsStarted(count int) {
	if r == nil || r.reg == nil {
		return
	}
	r.codeDrainsStarted.Add(float64(count))
}

// CodeDrainsStartedCount returns the counter value for code sandboxes that
// started to drain. Intended for tests in other packages.
func (r *APIRecorder) CodeDrainsStartedCount() float64 {
	if r == nil || r.reg == nil {
		return 0
	}
	return testutil.ToFloat64(r.codeDrainsStarted)
}

// ObserveCodeDrainEnded records one draining code sandbox that the API
// deleted, with its result (CodeDrainResultDrained, CodeDrainResultTimeout,
// CodeDrainResultOther). A nil recorder records nothing.
func (r *APIRecorder) ObserveCodeDrainEnded(result string) {
	if r == nil || r.reg == nil {
		return
	}
	r.codeDrainsEnded.WithLabelValues(result).Inc()
}

// CodeDrainsEndedCount returns the counter value for drains with the result.
// Intended for tests in other packages.
func (r *APIRecorder) CodeDrainsEndedCount(result string) float64 {
	if r == nil || r.reg == nil {
		return 0
	}
	return testutil.ToFloat64(r.codeDrainsEnded.WithLabelValues(result))
}

// SetDrainingCodeSandboxes registers a scrape-time gauge that calls
// countDraining to read the number of code sandboxes that are draining. Safe
// to call exactly once per recorder.
func (r *APIRecorder) SetDrainingCodeSandboxes(countDraining func() float64) {
	if r == nil || r.reg == nil {
		return
	}
	r.reg.MustRegister(prometheus.NewGaugeFunc(
		prometheus.GaugeOpts{
			Namespace:   Namespace,
			Name:        "code_sandboxes_draining",
			Help:        "Current number of draining code sandboxes in the API store.",
			ConstLabels: prometheus.Labels{"role": RoleAPI},
		},
		countDraining,
	))
}
