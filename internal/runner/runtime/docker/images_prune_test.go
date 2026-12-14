package docker

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/n8n-io/sandbox-service/internal/runner/config"
)

func TestImageRepository(t *testing.T) {
	for ref, want := range map[string]string{
		"n8nio/sandbox:1.2.3":                    "n8nio/sandbox",
		"n8nio/sandbox@sha256:abc":               "n8nio/sandbox",
		"n8nio/sandbox:1.2.3@sha256:abc":         "n8nio/sandbox",
		"registry:5000/n8nio/sandbox:1.2.3":      "registry:5000/n8nio/sandbox",
		"registry:5000/n8nio/sandbox":            "registry:5000/n8nio/sandbox",
		"registry:5000/n8nio/sandbox@sha256:abc": "registry:5000/n8nio/sandbox",
		"n8nio/sandbox":                          "n8nio/sandbox",
		"sandbox-image":                          "sandbox-image",
		"docker.io/n8nio/sandbox:1.2.3":          "n8nio/sandbox",
		"index.docker.io/n8nio/sandbox:1.2.3":    "n8nio/sandbox",
		"docker.io/library/sandbox:1":            "sandbox",
		"docker.io/n8nio/sandbox@sha256:abc":     "n8nio/sandbox",
		"ghcr.io/n8n-io/sandbox:1":               "ghcr.io/n8n-io/sandbox",
	} {
		if got := imageRepository(ref); got != want {
			t.Errorf("imageRepository(%q) = %q, want %q", ref, got, want)
		}
	}
}

// pruneBackend scripts the docker CLI for a prune: idsByReference answers
// image inspect, referencesByRepository answers image ls, and rmiErrorsByReference
// fails a removal.
type pruneBackend struct {
	*pullRecorder
	idsByReference         map[string]string
	referencesByRepository map[string]string
	rmiErrorsByReference   map[string]error
	rmiReferences          []string
}

func (backend *pruneBackend) run(_ context.Context, args ...string) (string, error) {
	switch {
	case args[0] == "image" && args[1] == "inspect":
		if id, ok := backend.idsByReference[args[len(args)-1]]; ok {
			return id + "\n", nil
		}
	case args[0] == "image" && args[1] == "ls":
		for index, arg := range args {
			if arg == "--filter" {
				return backend.referencesByRepository[strings.TrimPrefix(args[index+1], "reference=")], nil
			}
		}
	case args[0] == "rmi" && len(args) == 2:
		backend.rmiReferences = append(backend.rmiReferences, args[1])
		return "", backend.rmiErrorsByReference[args[1]]
	}
	return "", errors.New("unexpected run " + strings.Join(args, " "))
}

func newPruneRuntime(backend *pruneBackend, pruneOldImages bool) *Runtime {
	backend.pullRecorder = &pullRecorder{fakeDockerBackend: &fakeDockerBackend{events: &[]string{}}}
	return newRuntime(&config.Config{SandboxKinds: generalCodeKind},
		Config{SandboxImage: "n8nio/sandbox:2.0.0", CodeImage: "registry:5000/code:2.0.0", PruneOldImages: pruneOldImages}, backend)
}

func newPruneBackend() *pruneBackend {
	return &pruneBackend{
		idsByReference: map[string]string{
			"n8nio/sandbox:2.0.0":      "sha256:new-sandbox",
			"n8nio/sandbox:latest":     "sha256:new-sandbox",
			"n8nio/sandbox:1.0.0":      "sha256:old-sandbox",
			"registry:5000/code:2.0.0": "sha256:new-code",
			"registry:5000/code:1.0.0": "sha256:old-code",
			"other/repo:1.0.0":         "sha256:other",
		},
		referencesByRepository: map[string]string{
			"n8nio/sandbox":      "n8nio/sandbox:2.0.0\nn8nio/sandbox:latest\nn8nio/sandbox:1.0.0\nn8nio/sandbox:<none>\n",
			"registry:5000/code": "registry:5000/code:2.0.0\nregistry:5000/code:1.0.0\n",
			"other/repo":         "other/repo:1.0.0\n",
		},
	}
}

func TestPruneOldImagesRemovesOldTagsOnly(t *testing.T) {
	backend := newPruneBackend()
	newPruneRuntime(backend, true).pruneOldImages(context.Background())

	slices.Sort(backend.rmiReferences)
	want := []string{"n8nio/sandbox:1.0.0", "registry:5000/code:1.0.0"}
	if !slices.Equal(backend.rmiReferences, want) {
		t.Fatalf("removed %v, want %v", backend.rmiReferences, want)
	}
}

func TestPruneOldImagesFailedRemovalDoesNotStopPrune(t *testing.T) {
	backend := newPruneBackend()
	backend.idsByReference["n8nio/sandbox:0.9.0"] = "sha256:older-sandbox"
	backend.referencesByRepository["n8nio/sandbox"] = "n8nio/sandbox:2.0.0\nn8nio/sandbox:1.0.0\nn8nio/sandbox:0.9.0\n"
	backend.rmiErrorsByReference = map[string]error{"n8nio/sandbox:1.0.0": errors.New("image is being used by container")}
	newPruneRuntime(backend, true).pruneOldImages(context.Background())

	if !slices.Contains(backend.rmiReferences, "n8nio/sandbox:0.9.0") {
		t.Fatalf("rmi of %v, want n8nio/sandbox:0.9.0 removed after the failed rmi of n8nio/sandbox:1.0.0", backend.rmiReferences)
	}
}

// Docker lists a Docker Hub image under its familiar name, so a configured
// docker.io/ image must be looked up without the host.
func TestPruneOldImagesFindsDockerHubImagesByFamiliarName(t *testing.T) {
	backend := newPruneBackend()
	backend.idsByReference["docker.io/n8nio/sandbox:2.0.0"] = "sha256:new-sandbox"
	runtime := newPruneRuntime(backend, true)
	runtime.config.SandboxImage = "docker.io/n8nio/sandbox:2.0.0"
	runtime.pruneOldImages(context.Background())

	if !slices.Contains(backend.rmiReferences, "n8nio/sandbox:1.0.0") {
		t.Fatalf("rmi of %v, want n8nio/sandbox:1.0.0 removed", backend.rmiReferences)
	}
}

func TestPreparePrunesOnlyWhenEnabled(t *testing.T) {
	for _, tc := range []struct {
		pruneOldImages bool
		wantRemovals   int
	}{{false, 0}, {true, 2}} {
		backend := newPruneBackend()
		runtime := newPruneRuntime(backend, tc.pruneOldImages)
		ctx, cancel := context.WithCancel(context.Background())
		runtime.Prepare(ctx)
		cancel()

		if got := len(backend.rmiReferences); got != tc.wantRemovals {
			t.Errorf("pruneOldImages = %v: rmi of %v, want %d removals", tc.pruneOldImages, backend.rmiReferences, tc.wantRemovals)
		}
	}
}
