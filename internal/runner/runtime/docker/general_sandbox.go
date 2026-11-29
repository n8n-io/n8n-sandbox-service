// General sandboxes: the sandbox profile of containers that run the sandbox
// daemon from the sandbox image.
package docker

import (
	"bytes"
	"context"
	"io"
	"net/http"
)

// generalProfile is the sandbox profile of general sandboxes.
type generalProfile struct {
	config Config
	// waitForDaemon is a field so that tests can replace it.
	waitForDaemon func(ctx context.Context, baseURL string) error
}

var _ sandboxProfile = (*generalProfile)(nil)

func newGeneralProfile(cfg Config) *generalProfile {
	return &generalProfile{
		config:        cfg,
		waitForDaemon: waitForDaemon,
	}
}

func (p *generalProfile) kind() sandboxKind { return sandboxKindGeneral }

func (p *generalProfile) image() string { return p.config.SandboxImage }

func (p *generalProfile) limits(*CreateOptions) *ResourceLimits { return defaultLimits(p.config) }

func (p *generalProfile) waitReady(ctx context.Context, baseURL string) error {
	return p.waitForDaemon(ctx, baseURL)
}

// defaultLimits returns the limits of a sandbox that sets none.
func defaultLimits(cfg Config) *ResourceLimits {
	var diskMB int64
	if cfg.DiskQuotaActive {
		diskMB = cfg.DefaultDiskQuotaMB
	}
	return &ResourceLimits{
		MemoryMB:   cfg.DefaultMemoryMB,
		CPUPercent: cfg.DefaultCPUPercent,
		PidsMax:    cfg.DefaultPidsMax,
		DiskMB:     diskMB,
	}
}

func waitForDaemon(ctx context.Context, baseURL string) error {
	return pollDaemon(ctx, baseURL, func(httpClient *http.Client) (bool, error) {
		// /healthz can become ready slightly before command execution is fully
		// usable under load; require a tiny exec round-trip before returning.
		execReq, err := http.NewRequestWithContext(
			ctx,
			http.MethodPost,
			baseURL+"/executions",
			bytes.NewBufferString(`{"command":"true","timeout_ms":2000}`),
		)
		if err != nil {
			return false, err
		}
		execReq.Header.Set("Content-Type", "application/json")
		execResp, err := httpClient.Do(execReq)
		if err != nil {
			return false, nil
		}
		body, _ := io.ReadAll(execResp.Body)
		execResp.Body.Close()
		// Daemon /executions streams NDJSON events; require a successful exit event.
		return execResp.StatusCode == http.StatusOK && isSuccessfulExit(body), nil
	})
}

func isSuccessfulExit(body []byte) bool {
	return bytes.Contains(body, []byte(`"type":"exit"`)) && bytes.Contains(body, []byte(`"exit_code":0`))
}
