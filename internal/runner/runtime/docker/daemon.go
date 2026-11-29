// Daemon readiness: the /healthz poll that every sandbox profile waits on.
package docker

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"

	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
)

// pollDaemon polls the daemon's /healthz until it answers 200 and ready
// reports true. An error from ready ends the wait.
func pollDaemon(ctx context.Context, baseURL string, ready func(httpClient *http.Client) (bool, error)) error {
	httpClient := &http.Client{Transport: runnerruntime.NoProxyTransport, Timeout: 3 * time.Second, CheckRedirect: runnerruntime.RefuseRedirect}
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	deadline := time.After(60 * time.Second)

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline:
			return fmt.Errorf("timeout waiting for daemon health at %s/healthz", baseURL)
		case <-ticker.C:
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/healthz", nil)
			if err != nil {
				return err
			}
			resp, err := httpClient.Do(req)
			if err != nil {
				continue
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				continue
			}
			ok, err := ready(httpClient)
			if err != nil {
				return err
			}
			if ok {
				return nil
			}
		}
	}
}
