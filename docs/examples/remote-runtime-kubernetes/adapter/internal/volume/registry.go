// Keeps volumes in a container registry: one single-layer image for each
// volume, tagged with the SHA-256 of the volume.

package volume

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/google/go-containerregistry/pkg/v1/stream"
)

// ErrStorageFull means the registry has no room for the volume.
var ErrStorageFull = errors.New("registry storage is full")

var sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// IsSHA256 reports whether value is 64 lower-case hex characters.
func IsSHA256(value string) bool {
	return sha256Pattern.MatchString(value)
}

// Registry keeps volumes in one repository. The nodes pull from the same
// repository that the adapter pushes to.
type Registry struct {
	repository name.Repository
	options    []remote.Option
	// platform is the os and architecture in the image config. containerd
	// refuses an image whose platform it does not run.
	platform v1.Platform
}

// NewRegistry returns a registry for repository (for example
// "europe-north1-docker.pkg.dev/project/volumes/volume") and platform, written
// as "linux/amd64". A registry on localhost is reached over http, any other
// over https.
func NewRegistry(repository, platform string, keychain authn.Keychain) (*Registry, error) {
	parsedRepository, err := name.NewRepository(repository)
	if err != nil {
		return nil, fmt.Errorf("volume repository: %w", err)
	}
	operatingSystem, architecture, found := strings.Cut(platform, "/")
	if !found || operatingSystem == "" || architecture == "" {
		return nil, fmt.Errorf("volume platform %q must be os/architecture", platform)
	}
	return &Registry{
		repository: parsedRepository,
		options:    []remote.Option{remote.WithAuthFromKeychain(keychain)},
		platform:   v1.Platform{OS: operatingSystem, Architecture: architecture},
	}, nil
}

func (registry *Registry) tag(sha256 string) name.Tag {
	return registry.repository.Tag("sha256-" + sha256)
}

// Lookup returns the reference of the image of a volume, by the digest of its
// manifest, so that the content of a sandbox cannot change later. found is
// false when the registry has no such volume.
func (registry *Registry) Lookup(ctx context.Context, sha256 string) (reference string, found bool, err error) {
	descriptor, err := remote.Head(registry.tag(sha256), append(registry.options, remote.WithContext(ctx))...)
	if isNotFound(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return registry.repository.Digest(descriptor.Digest.String()).String(), true, nil
}

// Put rewrites the volume from source and pushes it as an image with one
// layer. It pushes the manifest last, and only when the bytes match the
// request, so a volume that does not match leaves no tag. It returns at once
// when the registry has the volume.
func (registry *Registry) Put(ctx context.Context, source io.Reader, expected Expected) error {
	if _, found, err := registry.Lookup(ctx, expected.SHA256); err != nil || found {
		return err
	}

	pipeReader, pipeWriter := io.Pipe()
	rewriteDone := make(chan error, 1)
	go func() {
		err := Rewrite(pipeWriter, source, expected)
		pipeWriter.CloseWithError(err)
		rewriteDone <- err
	}()

	layer := stream.NewLayer(pipeReader, stream.WithCompressionLevel(1))
	image, err := mutate.ConfigFile(empty.Image, &v1.ConfigFile{
		Architecture: registry.platform.Architecture,
		OS:           registry.platform.OS,
		RootFS:       v1.RootFS{Type: "layers"},
	})
	if err == nil {
		image, err = mutate.AppendLayers(image, layer)
	}
	if err == nil {
		err = remote.Write(registry.tag(expected.SHA256), image, append(registry.options, remote.WithContext(ctx))...)
	}
	// Close the pipe so that Rewrite stops if the push failed first, then wait
	// for it: it reads the request stream, which must not be used after return.
	_ = pipeReader.CloseWithError(errors.New("push ended"))
	rewriteErr := <-rewriteDone
	// After a failed push, any other error of Rewrite is only the closed pipe.
	if errors.Is(rewriteErr, ErrRefused) || errors.Is(rewriteErr, ErrMismatch) || (err == nil && rewriteErr != nil) {
		return rewriteErr
	}
	return storageFullOr(err)
}

func isNotFound(err error) bool {
	var transportErr *transport.Error
	return errors.As(err, &transportErr) && transportErr.StatusCode == http.StatusNotFound
}

func storageFullOr(err error) error {
	var transportErr *transport.Error
	if errors.As(err, &transportErr) && transportErr.StatusCode == http.StatusInsufficientStorage {
		return fmt.Errorf("%w: %w", ErrStorageFull, err)
	}
	return err
}
