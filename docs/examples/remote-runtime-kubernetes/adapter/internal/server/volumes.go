// The volumes: PutVolume keeps one in the registry, and a create finds the ones
// that its request names.

package server

import (
	"context"
	"log/slog"
	"slices"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/n8n-io/sandbox-service/docs/examples/remote-runtime-kubernetes/adapter/internal/kube"
	"github.com/n8n-io/sandbox-service/docs/examples/remote-runtime-kubernetes/adapter/internal/volume"
	"github.com/n8n-io/sandbox-service/internal/runner/runtime/remote/pb"
)

// PutVolume keeps a volume under its SHA-256, only when the registry has the
// bytes that the request names. It succeeds at once for a volume that it has.
func (server *Server) PutVolume(stream pb.RemoteRuntime_PutVolumeServer) error {
	if server.registry == nil {
		return status.Error(codes.Unimplemented, "this adapter keeps no volumes")
	}
	first, err := stream.Recv()
	if err != nil {
		return grpcError(err)
	}
	metadata, counts := first.GetMetadata(), first.GetMetadata().GetTarCounts()
	if metadata == nil || !volume.IsSHA256(metadata.GetSha256()) || metadata.GetSizeBytes() < 0 || counts == nil {
		return status.Error(codes.InvalidArgument, "the first message must be the metadata, with a lower-case hex sha256, a size and tar counts")
	}
	expected := volume.Expected{
		SHA256: metadata.GetSha256(), SizeBytes: metadata.GetSizeBytes(),
		MaxEntries: counts.GetEntries(), MaxContentBytes: counts.GetContentBytes(), MaxDecompressedBytes: counts.GetDecompressedBytes(),
	}
	if err := server.registry.Put(stream.Context(), &chunkReader{stream: stream}, expected); err != nil {
		return grpcError(err)
	}
	return stream.SendAndClose(&pb.PutVolumeResponse{})
}

// chunkReader reads the chunks of a PutVolume stream as one stream of bytes.
type chunkReader struct {
	stream  pb.RemoteRuntime_PutVolumeServer
	pending []byte
}

func (reader *chunkReader) Read(buffer []byte) (int, error) {
	for len(reader.pending) == 0 {
		message, err := reader.stream.Recv()
		if err != nil {
			return 0, err // io.EOF when the runner has sent everything.
		}
		if message.GetMetadata() != nil {
			return 0, status.Error(codes.InvalidArgument, "only the first message holds the metadata")
		}
		reader.pending = message.GetChunk()
	}
	count := copy(buffer, reader.pending)
	reader.pending = reader.pending[count:]
	return count, nil
}

// findVolumes returns the volumes of a request that the nodes can mount. A volume
// that the registry lacks is reported to the runner, required or not, so that it
// sends it. An optional volume that cannot be looked up is left out.
func (server *Server) findVolumes(ctx context.Context, requested []*pb.VolumeMount) ([]kube.ImageVolume, error) {
	mountPaths := make([]string, 0, len(requested))
	for _, mount := range requested {
		if !volume.IsSHA256(mount.GetSha256()) {
			return nil, status.Errorf(codes.InvalidArgument, "volume sha256 %q must be lower-case hex", mount.GetSha256())
		}
		mountPaths = append(mountPaths, mount.GetMountPath())
	}
	if err := kube.CheckVolumeMounts(mountPaths); err != nil {
		return nil, err
	}

	var found []kube.ImageVolume
	var missing []string
	for _, mount := range requested {
		reference, exists, err := server.lookupVolume(ctx, mount.GetSha256())
		switch {
		case err != nil && mount.GetOptional():
			slog.Warn("leave out an optional volume that cannot be looked up", "sha256", mount.GetSha256(), "error", err)
		case err != nil:
			return nil, err
		case !exists:
			if !slices.Contains(missing, mount.GetSha256()) {
				missing = append(missing, mount.GetSha256())
			}
		default:
			found = append(found, kube.ImageVolume{Reference: reference, MountPath: mount.GetMountPath()})
		}
	}
	if len(missing) > 0 {
		return nil, volumesMissing(missing)
	}
	return found, nil
}

func (server *Server) lookupVolume(ctx context.Context, sha256 string) (reference string, exists bool, err error) {
	if server.registry == nil {
		return "", false, status.Error(codes.InvalidArgument, "this adapter keeps no volumes")
	}
	return server.registry.Lookup(ctx, sha256)
}
