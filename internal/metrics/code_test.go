package metrics

import (
	"strings"
	"testing"
	"time"
)

func TestAPIRecorderCodeRequestsAndCreates(t *testing.T) {
	recorder := NewAPIRecorder(true)
	recorder.ObserveCodeRequest("workflow", "submit", "success")
	recorder.ObserveCodeRequest("workflow", "submit", "success")
	recorder.ObserveCodeRequest("workflow", "submit", "5xx")
	recorder.ObserveCodeCreate("workflow", 250*time.Millisecond)

	body := scrape(t, recorder.Registry())
	for _, want := range []string{
		`sandbox_code_requests_total{operation="submit",outcome="success",role="api",scope_type="workflow"} 2`,
		`sandbox_code_requests_total{operation="submit",outcome="5xx",role="api",scope_type="workflow"} 1`,
		`sandbox_code_sandbox_create_duration_seconds_count{role="api",scope_type="workflow"} 1`,
		`sandbox_code_sandbox_create_duration_seconds_sum{role="api",scope_type="workflow"} 0.25`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("scrape body missing %q", want)
		}
	}
}

func TestCodeMetricsDisabled(t *testing.T) {
	for _, recorder := range []*APIRecorder{nil, NewAPIRecorder(false)} {
		recorder.ObserveCodeRequest("project", "submit", "success")
		recorder.ObserveCodeCreate("project", time.Second)
	}
}
