// Tests PutVolume, and a create with volumes, against a registry in memory.

package server

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/registry"
	"google.golang.org/grpc/codes"

	"github.com/n8n-io/sandbox-service/docs/examples/remote-runtime-kubernetes/adapter/internal/volume"
	"github.com/n8n-io/sandbox-service/internal/runner/runtime/remote/pb"
)

func newTestRegistry(t *testing.T, handler http.Handler) *volume.Registry {
	t.Helper()
	httpServer := httptest.NewServer(handler)
	t.Cleanup(httpServer.Close)
	testRegistry, err := volume.NewRegistry(strings.TrimPrefix(httpServer.URL, "http://")+"/volumes/volume", "linux/amd64", authn.NewMultiKeychain())
	if err != nil {
		t.Fatal(err)
	}
	return testRegistry
}

// volumeTar returns a tar with one file, and what PutVolume says about it.
func volumeTar(t *testing.T, name string) ([]byte, *pb.PutVolumeMetadata) {
	t.Helper()
	var buffer bytes.Buffer
	writer := tar.NewWriter(&buffer)
	content := []byte("content of " + name)
	if err := writer.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o4755, Size: int64(len(content))}); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buffer.Bytes())
	return buffer.Bytes(), &pb.PutVolumeMetadata{
		Sha256: hex.EncodeToString(sum[:]), SizeBytes: int64(buffer.Len()),
		TarCounts: &pb.TarCounts{Entries: 10, ContentBytes: 1000, DecompressedBytes: 100000},
	}
}

// putVolume sends the volume in chunks of 700 bytes, as the runner would send chunks.
func putVolume(t *testing.T, service pb.RemoteRuntimeClient, data []byte, metadata *pb.PutVolumeMetadata) error {
	t.Helper()
	stream, err := service.PutVolume(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	sendErr := stream.Send(&pb.PutVolumeRequest{Part: &pb.PutVolumeRequest_Metadata{Metadata: metadata}})
	for len(data) > 0 && sendErr == nil {
		chunk := data[:min(700, len(data))]
		data = data[len(chunk):]
		sendErr = stream.Send(&pb.PutVolumeRequest{Part: &pb.PutVolumeRequest_Chunk{Chunk: chunk}})
	}
	_, err = stream.CloseAndRecv()
	if err == nil && sendErr != nil && !errors.Is(sendErr, io.EOF) {
		t.Fatal(sendErr)
	}
	return err
}

func TestCreateSandboxReportsTheVolumesThatTheAdapterLacks(t *testing.T) {
	cluster := newFakeCluster(t)
	service := startService(t, cluster, newTestRegistry(t, registry.New()), testConfig())
	request := createRequest()
	request.Volumes = []*pb.VolumeMount{
		{Sha256: strings.Repeat("a", 64), MountPath: "/mnt/a"},
		{Sha256: strings.Repeat("b", 64), MountPath: "/mnt/b", Optional: true},
		{Sha256: strings.Repeat("a", 64), MountPath: "/mnt/c"},
	}
	_, err := service.CreateSandbox(t.Context(), request)
	wantCode(t, err, codes.FailedPrecondition)
	info := errorInfo(t, err)
	if info.GetReason() != "VOLUMES_MISSING" || info.GetDomain() != "remote-runtime.n8n.io" ||
		info.GetMetadata()["missing_volumes"] != strings.Repeat("a", 64)+","+strings.Repeat("b", 64) {
		t.Errorf("info = %v: want the missing volumes, optional ones too, each once", info)
	}
	if cluster.sandboxExists(testName) {
		t.Error("nothing is created while volumes are missing")
	}
}

func TestPutVolumeThenCreateSandboxMountsItReadOnly(t *testing.T) {
	cluster := newFakeCluster(t)
	testRegistry := newTestRegistry(t, registry.New())
	service := startService(t, cluster, testRegistry, testConfig())
	data, metadata := volumeTar(t, "data.txt")
	if err := putVolume(t, service, data, metadata); err != nil {
		t.Fatal(err)
	}
	if err := putVolume(t, service, data, metadata); err != nil {
		t.Fatalf("a volume that the adapter has: %v", err)
	}

	info, err := service.GetInfo(t.Context(), &pb.GetInfoRequest{})
	if err != nil || !info.GetMountsVolumes() {
		t.Fatalf("info = %v, err = %v", info, err)
	}
	request := createRequest()
	request.Volumes = []*pb.VolumeMount{{Sha256: metadata.GetSha256(), MountPath: "/mnt/data"}}
	response, err := service.CreateSandbox(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	if len(response.GetVolumesAttached()) != 1 || !response.GetVolumesAttached()[0] {
		t.Errorf("volumes_attached = %v", response.GetVolumesAttached())
	}

	reference, found, err := testRegistry.Lookup(t.Context(), metadata.GetSha256())
	if err != nil || !found {
		t.Fatalf("found = %v, err = %v", found, err)
	}
	pod := cluster.sandbox(t, testName).Spec.PodTemplate.Spec
	image := pod.Volumes[0].Image
	if image == nil || image.Reference != reference || !strings.Contains(image.Reference, "@sha256:") {
		t.Errorf("volume = %+v, want the image %s by its digest", pod.Volumes[0], reference)
	}
	var mount string
	for _, candidate := range pod.Containers[0].VolumeMounts {
		if candidate.MountPath == "/mnt/data" {
			mount = candidate.Name
			if !candidate.ReadOnly || candidate.Name != pod.Volumes[0].Name {
				t.Errorf("mount = %+v, want read-only and the volume", candidate)
			}
		}
	}
	if mount == "" {
		t.Error("the volume is not mounted")
	}
}

func TestPutVolumeRefuses(t *testing.T) {
	data, metadata := volumeTar(t, "data.txt")
	unsafeData, unsafeMetadata := volumeTar(t, "../escape")

	tests := []struct {
		name     string
		data     []byte
		metadata *pb.PutVolumeMetadata
		want     codes.Code
	}{
		{"other bytes than the SHA-256", append(append([]byte{}, data[:len(data)-1]...), 9), metadata, codes.DataLoss},
		{"other size", data, &pb.PutVolumeMetadata{Sha256: metadata.GetSha256(), SizeBytes: metadata.GetSizeBytes() + 1, TarCounts: metadata.GetTarCounts()}, codes.DataLoss},
		{"path traversal", unsafeData, unsafeMetadata, codes.InvalidArgument},
		{"counts too small", data, &pb.PutVolumeMetadata{Sha256: metadata.GetSha256(), SizeBytes: metadata.GetSizeBytes(), TarCounts: &pb.TarCounts{Entries: 0, ContentBytes: 1000, DecompressedBytes: 100000}}, codes.InvalidArgument},
		{"no counts", data, &pb.PutVolumeMetadata{Sha256: metadata.GetSha256(), SizeBytes: metadata.GetSizeBytes()}, codes.InvalidArgument},
		{"SHA-256 in capitals", data, &pb.PutVolumeMetadata{Sha256: strings.ToUpper(metadata.GetSha256()), SizeBytes: metadata.GetSizeBytes(), TarCounts: metadata.GetTarCounts()}, codes.InvalidArgument},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			testRegistry := newTestRegistry(t, registry.New())
			service := startService(t, newFakeCluster(t), testRegistry, testConfig())
			wantCode(t, putVolume(t, service, test.data, test.metadata), test.want)
			if _, found, err := testRegistry.Lookup(t.Context(), test.metadata.GetSha256()); err != nil || found {
				t.Errorf("found = %v, err = %v: a refused volume must not be kept", found, err)
			}
		})
	}
}

func TestPutVolumeNeedsTheMetadataFirst(t *testing.T) {
	service := startService(t, newFakeCluster(t), newTestRegistry(t, registry.New()), testConfig())
	stream, err := service.PutVolume(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_ = stream.Send(&pb.PutVolumeRequest{Part: &pb.PutVolumeRequest_Chunk{Chunk: []byte("data")}})
	_, err = stream.CloseAndRecv()
	wantCode(t, err, codes.InvalidArgument)
}

func TestAdapterWithoutVolumes(t *testing.T) {
	cluster := newFakeCluster(t)
	service := startService(t, cluster, nil, testConfig())
	data, metadata := volumeTar(t, "data.txt")
	wantCode(t, putVolume(t, service, data, metadata), codes.Unimplemented)

	request := createRequest()
	request.Volumes = []*pb.VolumeMount{{Sha256: metadata.GetSha256(), MountPath: "/mnt/data"}}
	_, err := service.CreateSandbox(t.Context(), request)
	wantCode(t, err, codes.InvalidArgument)

	request.Volumes[0].Optional = true
	response, err := service.CreateSandbox(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	if len(response.GetVolumesAttached()) != 1 || response.GetVolumesAttached()[0] {
		t.Errorf("volumes_attached = %v, want an optional volume left out", response.GetVolumesAttached())
	}
}

func TestCreateSandboxWhenTheRegistryIsDown(t *testing.T) {
	httpServer := httptest.NewServer(http.NotFoundHandler())
	testRegistry, err := volume.NewRegistry(strings.TrimPrefix(httpServer.URL, "http://")+"/volumes/volume", "linux/amd64", authn.NewMultiKeychain())
	if err != nil {
		t.Fatal(err)
	}
	httpServer.Close()
	service := startService(t, newFakeCluster(t), testRegistry, testConfig())

	request := createRequest()
	request.Volumes = []*pb.VolumeMount{{Sha256: strings.Repeat("a", 64), MountPath: "/mnt/data"}}
	_, err = service.CreateSandbox(t.Context(), request)
	wantCode(t, err, codes.Unavailable)

	request.Volumes[0].Optional = true
	response, err := service.CreateSandbox(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	if len(response.GetVolumesAttached()) != 1 || response.GetVolumesAttached()[0] {
		t.Errorf("volumes_attached = %v, want an optional volume left out", response.GetVolumesAttached())
	}
}
