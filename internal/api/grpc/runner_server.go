// Package grpcapi serves the RunnerRegistry gRPC stream on which runners register
// and send heartbeats.
package grpcapi

import (
	"crypto/subtle"
	"errors"
	"io"
	"log/slog"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/n8n-io/sandbox-service/internal/api/grpc/pb"
	"github.com/n8n-io/sandbox-service/internal/api/registry"
	"github.com/n8n-io/sandbox-service/internal/grpctls"
)

// RunnerRegistryServer implements runner registration over gRPC.
type RunnerRegistryServer struct {
	pb.UnimplementedRunnerRegistryServer
	Token string
	Reg   registry.RunnerRegistry
}

var _ pb.RunnerRegistryServer = (*RunnerRegistryServer)(nil)

func validateBearer(md metadata.MD, token string) bool {
	if token == "" {
		return false
	}
	for _, authorization := range md.Get("authorization") {
		authorization = strings.TrimSpace(authorization)
		const prefix = "Bearer "
		if strings.HasPrefix(strings.ToLower(authorization), strings.ToLower(prefix)) {
			got := strings.TrimSpace(authorization[len(prefix):])
			return subtle.ConstantTimeCompare([]byte(got), []byte(token)) == 1
		}
	}
	return false
}

// Connect accepts bi-directional streams from runners.
func (s *RunnerRegistryServer) Connect(stream grpc.BidiStreamingServer[pb.RunnerHeartbeat, pb.ControlMessage]) error {
	md, ok := metadata.FromIncomingContext(stream.Context())
	if !ok || !validateBearer(md, s.Token) {
		slog.Warn("runner registration rejected", "reason", "missing_or_invalid_token")
		return status.Errorf(codes.Unauthenticated, "missing or invalid registration token")
	}

	// Bind to the first non-empty runner_id for this stream and reject changes so we
	// never leave an earlier ID registered when the client disconnects.
	var committedRunnerID, committedHTTPBase, committedControlGRPC string
	var registered, cordoned bool
	defer func() {
		if committedRunnerID != "" {
			s.Reg.Remove(committedRunnerID)
			slog.Info("runner registration removed", "runner_id", committedRunnerID)
		}
	}()

	for {
		hb, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			if committedRunnerID != "" {
				slog.Info("runner registration stream closed", "runner_id", committedRunnerID)
			}
			return nil
		}
		if err != nil {
			if committedRunnerID != "" {
				slog.Warn("runner registration stream receive failed", "runner_id", committedRunnerID, "error", err)
			} else {
				slog.Warn("runner registration stream receive failed", "error", err)
			}
			return err
		}
		id := strings.TrimSpace(hb.GetRunnerId())
		if committedRunnerID == "" {
			if id == "" {
				if err := stream.Send(&pb.ControlMessage{Ack: true}); err != nil {
					return err
				}
				continue
			}
			committedRunnerID = id
		} else {
			if id != "" && id != committedRunnerID {
				return status.Errorf(codes.InvalidArgument, "runner_id cannot change during connection")
			}
		}
		httpBase := strings.TrimRight(hb.GetHttpBaseUrl(), "/")
		if committedRunnerID != "" && httpBase == "" {
			httpBase = committedHTTPBase
		}
		if httpBase == "" || !registry.IsValidRunnerHTTPBaseURL(httpBase) {
			slog.Warn("runner registration rejected", "runner_id", committedRunnerID, "reason", "invalid_http_base_url", "http_base_url", httpBase)
			return status.Errorf(codes.InvalidArgument, "http_base_url must be an absolute https URL with a host")
		}
		controlGRPC := strings.TrimSpace(hb.GetControlGrpcAddr())
		if committedRunnerID != "" && controlGRPC == "" {
			controlGRPC = committedControlGRPC
		}
		if controlGRPC == "" {
			slog.Warn("runner registration rejected", "runner_id", committedRunnerID, "reason", "missing_control_grpc_addr")
			return status.Errorf(codes.InvalidArgument, "control_grpc_addr must be set")
		}
		committedHTTPBase = httpBase
		committedControlGRPC = controlGRPC
		s.Reg.Upsert(
			committedRunnerID,
			httpBase,
			controlGRPC,
			hb.GetHealthy(),
			hb.GetCordoned(),
			hb.GetCapacityTotal(),
			hb.GetCapacityUsed(),
			hb.GetCapacityStopped(),
		)
		if !registered {
			registered = true
			attrs := []any{
				"runner_id", committedRunnerID,
				"http_base_url", httpBase,
				"control_grpc_addr", controlGRPC,
				"healthy", hb.GetHealthy(),
				"cordoned", hb.GetCordoned(),
				"capacity_total", hb.GetCapacityTotal(),
				"capacity_used", hb.GetCapacityUsed(),
				"capacity_stopped", hb.GetCapacityStopped(),
			}
			// The certificate this stream authenticated with, so a renewal can be
			// traced to the runners that picked it up.
			if cert := grpctls.PeerCertificate(stream.Context()); cert != nil {
				attrs = append(attrs,
					"client_cert_serial", grpctls.CertSerial(cert),
					"client_cert_not_after", cert.NotAfter.UTC().Format(time.RFC3339))
			}
			slog.Info("runner registered", attrs...)
		} else if hb.GetCordoned() != cordoned {
			slog.Info("runner cordon changed", "runner_id", committedRunnerID, "cordoned", hb.GetCordoned())
		}
		cordoned = hb.GetCordoned()
		if err := stream.Send(&pb.ControlMessage{Ack: true}); err != nil {
			slog.Warn("runner registration ack failed", "runner_id", committedRunnerID, "error", err)
			return err
		}
	}
}
