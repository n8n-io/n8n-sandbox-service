// Send PUT and PATCH requests with JSON bodies to the API socket of one
// Firecracker process.

package firecracker

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"

	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
)

const maxFirecrackerAPIResponseBodyBytes int64 = 64 << 10 // 64 KiB

// firecrackerAPIClient talks to one Firecracker VMM API socket.
type firecrackerAPIClient struct {
	client *http.Client
}

func newFirecrackerAPIClient(socketPath string) *firecrackerAPIClient {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "unix", socketPath)
		},
		// Callers build a client per use and never close it; the VMM accepts few connections.
		DisableKeepAlives: true,
	}
	return &firecrackerAPIClient{client: &http.Client{Transport: transport, CheckRedirect: runnerruntime.RefuseRedirect}}
}

func (c *firecrackerAPIClient) patchJSON(ctx context.Context, path string, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, "http://firecracker"+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxFirecrackerAPIResponseBodyBytes))
		return fmt.Errorf("firecracker API PATCH %s returned status %d: %s", path, resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	if _, err := io.Copy(io.Discard, io.LimitReader(resp.Body, maxFirecrackerAPIResponseBodyBytes)); err != nil {
		return fmt.Errorf("firecracker API PATCH %s drain response body: %w", path, err)
	}
	return nil
}

func (c *firecrackerAPIClient) putJSON(ctx context.Context, path string, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, "http://firecracker"+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxFirecrackerAPIResponseBodyBytes))
		return fmt.Errorf("firecracker API PUT %s returned status %d: %s", path, resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	if _, err := io.Copy(io.Discard, io.LimitReader(resp.Body, maxFirecrackerAPIResponseBodyBytes)); err != nil {
		return fmt.Errorf("firecracker API PUT %s drain response body: %w", path, err)
	}
	return nil
}
