// Tests the registry: a volume goes in as one layer, and nothing stays for bytes that do not match.

package volume

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

func newTestRegistry(t *testing.T, handler http.Handler) *Registry {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	repository := strings.TrimPrefix(server.URL, "http://") + "/volumes/volume"
	testRegistry, err := NewRegistry(repository, "linux/amd64", authn.NewMultiKeychain())
	if err != nil {
		t.Fatal(err)
	}
	return testRegistry
}

func TestPutKeepsTheVolumeAsOneLayerUnderItsSHA256(t *testing.T) {
	var uploads atomic.Int32
	inner := registry.New()
	testRegistry := newTestRegistry(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method == http.MethodPost {
			uploads.Add(1)
		}
		inner.ServeHTTP(writer, request)
	}))
	input := buildTar(t,
		entry{header: tar.Header{Typeflag: tar.TypeReg, Name: "bin/tool", Mode: 0o4755, Uid: 1000}, body: "content"},
		entry{header: tar.Header{Typeflag: tar.TypeSymlink, Name: "bin/link", Linkname: "tool"}},
	)
	expected := expectedFor(input)

	if _, found, err := testRegistry.Lookup(t.Context(), expected.SHA256); err != nil || found {
		t.Fatalf("before the push: found = %v, err = %v", found, err)
	}
	if err := testRegistry.Put(t.Context(), bytes.NewReader(input), expected); err != nil {
		t.Fatal(err)
	}

	reference, found, err := testRegistry.Lookup(t.Context(), expected.SHA256)
	if err != nil || !found {
		t.Fatalf("after the push: found = %v, err = %v", found, err)
	}
	digest, err := name.NewDigest(reference)
	if err != nil {
		t.Fatalf("reference %q is not a digest reference: %v", reference, err)
	}
	image, err := remote.Image(digest)
	if err != nil {
		t.Fatal(err)
	}
	layers, err := image.Layers()
	if err != nil || len(layers) != 1 {
		t.Fatalf("layers = %d, err = %v", len(layers), err)
	}
	config, err := image.ConfigFile()
	if err != nil || config.OS != "linux" || config.Architecture != "amd64" {
		t.Fatalf("config = %+v, err = %v", config, err)
	}
	layer, err := layers[0].Uncompressed()
	if err != nil {
		t.Fatal(err)
	}
	headers := readBack(t, mustReadAll(t, layer))
	if headers["bin/tool"].Mode != 0o755 || headers["bin/tool"].Uid != 0 || headers["bin/link"].Linkname != "tool" {
		t.Errorf("layer headers: %+v", headers)
	}

	uploadsBefore := uploads.Load()
	if err := testRegistry.Put(t.Context(), bytes.NewReader(nil), expected); err != nil {
		t.Errorf("a volume that the registry has: %v", err)
	}
	if uploads.Load() != uploadsBefore {
		t.Errorf("the second Put uploaded: %d uploads, was %d", uploads.Load(), uploadsBefore)
	}
}

func TestPutLeavesNothingForBytesThatDoNotMatch(t *testing.T) {
	testRegistry := newTestRegistry(t, registry.New())
	input := buildTar(t, entry{header: tar.Header{Typeflag: tar.TypeReg, Name: "file", Mode: 0o644}, body: "content"})
	expected := expectedFor(input)
	tests := []struct {
		name string
		data []byte
		want error
	}{
		{"other bytes", append(append([]byte{}, input[:len(input)-1]...), 1), ErrMismatch},
		{"unsafe tar", buildTar(t, entry{header: tar.Header{Typeflag: tar.TypeReg, Name: "../file"}}), ErrRefused},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			expectedHere := expected
			if errors.Is(test.want, ErrRefused) {
				expectedHere = expectedFor(test.data)
			}
			err := testRegistry.Put(t.Context(), bytes.NewReader(test.data), expectedHere)
			if !errors.Is(err, test.want) {
				t.Fatalf("err = %v, want %v", err, test.want)
			}
			if _, found, err := testRegistry.Lookup(t.Context(), expectedHere.SHA256); err != nil || found {
				t.Errorf("found = %v, err = %v: the registry must have no tag", found, err)
			}
		})
	}
}

func TestPutReportsAFullRegistry(t *testing.T) {
	inner := registry.New()
	testRegistry := newTestRegistry(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method == http.MethodPost {
			http.Error(writer, "no room", http.StatusInsufficientStorage)
			return
		}
		inner.ServeHTTP(writer, request)
	}))
	input := buildTar(t, entry{header: tar.Header{Typeflag: tar.TypeReg, Name: "file", Mode: 0o644}, body: "content"})
	if err := testRegistry.Put(context.Background(), bytes.NewReader(input), expectedFor(input)); !errors.Is(err, ErrStorageFull) {
		t.Errorf("err = %v, want ErrStorageFull", err)
	}
}

func TestNewRegistryRefusesAPlatformWithoutArchitecture(t *testing.T) {
	if _, err := NewRegistry("localhost:5000/volumes", "linux", authn.NewMultiKeychain()); err == nil {
		t.Error("want an error")
	}
}

func mustReadAll(t *testing.T, reader io.Reader) []byte {
	t.Helper()
	data, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
