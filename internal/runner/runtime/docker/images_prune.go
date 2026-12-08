// images_prune.go removes the images of older releases from the inner Docker
// daemon once the current images are pulled.
package docker

import (
	"context"
	"log/slog"
	"strings"
)

// imageNoTag is the tag `docker image ls` prints for an image without one.
const imageNoTag = "<none>"

// imageRepository returns ref without its tag and digest, in the familiar form
// that `docker image ls --filter reference=` matches: without the Docker Hub
// host and its `library/` namespace.
func imageRepository(ref string) string {
	ref, _, _ = strings.Cut(ref, "@")
	for _, hubHost := range []string{"docker.io/", "index.docker.io/"} {
		if familiar, found := strings.CutPrefix(ref, hubHost); found {
			ref = strings.TrimPrefix(familiar, "library/")
			break
		}
	}
	// A colon before the last slash is a registry port, not a tag.
	if colon := strings.LastIndex(ref, ":"); colon > strings.LastIndex(ref, "/") {
		ref = ref[:colon]
	}
	return ref
}

// pruneOldImages removes the tags of the configured repositories that do not
// point at a configured image. It never forces a removal, so Docker keeps an
// image that a container still uses. It is best effort: failures are logged.
func (m *Runtime) pruneOldImages(ctx context.Context) {
	images := m.images()
	currentImageIDs := make(map[string]struct{}, len(images))
	repositories := make(map[string]struct{}, len(images))
	for _, image := range images {
		id, err := m.docker.run(ctx, "image", "inspect", "--format", "{{.Id}}", image)
		if err != nil {
			slog.Warn("prune old images skipped: cannot inspect current image", "image", image, "error", err)
			return
		}
		currentImageIDs[strings.TrimSpace(id)] = struct{}{}
		repositories[imageRepository(image)] = struct{}{}
	}

	removed := 0
	for repository := range repositories {
		listing, err := m.docker.run(ctx, "image", "ls",
			"--filter", "reference="+repository, "--format", "{{.Repository}}:{{.Tag}}")
		if err != nil {
			slog.Warn("prune old images: list failed", "repository", repository, "error", err)
			continue
		}
		for reference := range strings.FieldsSeq(listing) {
			if strings.HasSuffix(reference, ":"+imageNoTag) {
				continue
			}
			// Same command as for the current images, so the IDs are comparable.
			id, err := m.docker.run(ctx, "image", "inspect", "--format", "{{.Id}}", reference)
			if err != nil {
				slog.Warn("prune old images: cannot inspect image", "image", reference, "error", err)
				continue
			}
			if _, current := currentImageIDs[strings.TrimSpace(id)]; current {
				continue
			}
			if _, err := m.docker.run(ctx, "rmi", reference); err != nil {
				slog.Warn("remove old sandbox image failed", "image", reference, "error", err)
				continue
			}
			removed++
			slog.Info("removed old sandbox image", "image", reference)
		}
	}
	slog.Info("old sandbox images pruned", "removed", removed)
}
