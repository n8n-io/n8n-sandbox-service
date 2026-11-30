// Sandbox images: the pull of the image of each sandbox profile, retried until
// it succeeds. The runtime is ready only when every image is pulled.
package docker

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

// profiles returns every sandbox profile the runner serves.
func (m *Runtime) profiles() []sandboxProfile {
	profiles := []sandboxProfile{m.generalSandboxes}
	if m.codeSandboxes != nil {
		profiles = append(profiles, m.codeSandboxes)
	}
	return profiles
}

// pullImages pulls the image of every profile at the same time, with retries,
// and marks the images ready when every pull succeeded.
func (m *Runtime) pullImages(ctx context.Context) {
	var images []string
	for _, profile := range m.profiles() {
		images = append(images, profile.image())
	}
	var wg sync.WaitGroup
	var failed atomic.Bool
	for _, image := range images {
		wg.Go(func() {
			if !pullImageWithRetry(ctx, m.docker, image) {
				failed.Store(true)
			}
		})
	}
	wg.Wait()
	if failed.Load() {
		return
	}
	m.imagesReady.Store(true)
	close(m.imagesReadyCh)
	slog.Info("sandbox images ready", "images", images)
}

// pullImageWithRetry pulls name until it succeeds or ctx ends. It reports
// whether the pull succeeded.
func pullImageWithRetry(ctx context.Context, docker dockerBackend, name string) bool {
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			slog.Error("image pull canceled", "image", name, "error", err)
			return false
		}

		if err := docker.pullImage(ctx, name); err != nil {
			backoff := min(time.Duration(attempt)*5*time.Second, 60*time.Second)
			slog.Warn("sandbox image pull failed, retrying",
				"image", name, "attempt", attempt, "retry_in", backoff, "error", err)
			select {
			case <-ctx.Done():
				return false
			case <-time.After(backoff):
				continue
			}
		}
		return true
	}
}
