// Package runnerctl dials a runner's SandboxControl gRPC (create, stop and delete sandbox,
// cordon, and volume image builds).
package runnerctl

import (
	"context"
	"fmt"
	"net"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"github.com/n8n-io/sandbox-service/internal/api/grpc/pb"
	"github.com/n8n-io/sandbox-service/internal/grpctls"
	"github.com/n8n-io/sandbox-service/internal/obs"
)

// TLS holds required mTLS material for the API dialing a runner.
type TLS struct {
	CAFile, CertFile, KeyFile string
	ServerName                string // optional; defaults to dial host
}

func dialOpts(target string, tlsCfg *TLS) ([]grpc.DialOption, error) {
	if tlsCfg == nil || tlsCfg.CAFile == "" || tlsCfg.CertFile == "" || tlsCfg.KeyFile == "" {
		return nil, fmt.Errorf("runnerctl: CA, cert, and key must all be set for control-plane mTLS")
	}
	serverName := strings.TrimSpace(tlsCfg.ServerName)
	if serverName == "" {
		host, _, err := net.SplitHostPort(target)
		if err != nil {
			return nil, fmt.Errorf("runnerctl: parse target %q: %w", target, err)
		}
		serverName = host
	}
	creds, err := grpctls.NewClientTransportCredentials(tlsCfg.CAFile, tlsCfg.CertFile, tlsCfg.KeyFile, serverName)
	if err != nil {
		return nil, err
	}
	return []grpc.DialOption{
		grpc.WithTransportCredentials(creds),
		grpc.WithUnaryInterceptor(grpctls.NotePeerUnaryClientInterceptor),
	}, nil
}

// withCallMetadata attaches the runner API key and, when the caller is inside a
// traced request, the trace context so the runner's events join ours.
func withCallMetadata(ctx context.Context, apiKey string) context.Context {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey != "" {
		ctx = metadata.AppendToOutgoingContext(ctx, "x-api-key", apiKey)
	}
	if tp := obs.Traceparent(ctx); tp != "" {
		ctx = metadata.AppendToOutgoingContext(ctx, obs.HeaderTraceparent, tp)
	}
	return ctx
}

// CreateSandbox calls SandboxControl.CreateSandbox and closes the connection.
func CreateSandbox(ctx context.Context, target, apiKey string, tlsCfg *TLS, sandboxID, createOptionsJSON string) (*pb.CreateSandboxResponse, error) {
	opts, err := dialOpts(target, tlsCfg)
	if err != nil {
		return nil, err
	}
	conn, err := grpc.NewClient(target, opts...)
	if err != nil {
		return nil, fmt.Errorf("runnerctl dial: %w", err)
	}
	defer conn.Close()

	cli := pb.NewSandboxControlClient(conn)
	return cli.CreateSandbox(withCallMetadata(ctx, apiKey), &pb.CreateSandboxRequest{
		SandboxId:         sandboxID,
		CreateOptionsJson: createOptionsJSON,
	})
}

// StopSandbox calls SandboxControl.StopSandbox and closes the connection.
func StopSandbox(ctx context.Context, target, apiKey string, tlsCfg *TLS, sandboxID string) error {
	opts, err := dialOpts(target, tlsCfg)
	if err != nil {
		return err
	}
	conn, err := grpc.NewClient(target, opts...)
	if err != nil {
		return fmt.Errorf("runnerctl dial: %w", err)
	}
	defer conn.Close()

	cli := pb.NewSandboxControlClient(conn)
	_, err = cli.StopSandbox(withCallMetadata(ctx, apiKey), &pb.StopSandboxRequest{SandboxId: sandboxID})
	return err
}

// DeleteSandbox calls SandboxControl.DeleteSandbox and closes the connection.
func DeleteSandbox(ctx context.Context, target, apiKey string, tlsCfg *TLS, sandboxID string) error {
	_, err := DeleteSandboxAfterGracePeriod(ctx, target, apiKey, tlsCfg, sandboxID, 0)
	return err
}

// DeleteSandboxAfterGracePeriod calls SandboxControl.DeleteSandbox with a
// grace period and closes the connection. The runner gives the tasks of a
// code sandbox gracePeriodSeconds to end, then removes the sandbox. The call
// lasts that long at most, plus the removal. It reports whether the call
// stopped no task. A gracePeriodSeconds of 0 removes the sandbox at once.
func DeleteSandboxAfterGracePeriod(ctx context.Context, target, apiKey string, tlsCfg *TLS, sandboxID string, gracePeriodSeconds uint32) (bool, error) {
	opts, err := dialOpts(target, tlsCfg)
	if err != nil {
		return false, err
	}
	conn, err := grpc.NewClient(target, opts...)
	if err != nil {
		return false, fmt.Errorf("runnerctl dial: %w", err)
	}
	defer conn.Close()

	cli := pb.NewSandboxControlClient(conn)
	resp, err := cli.DeleteSandbox(withCallMetadata(ctx, apiKey), &pb.DeleteSandboxRequest{SandboxId: sandboxID, GracePeriodSeconds: gracePeriodSeconds})
	return resp.GetDrained(), err
}

// GetCordon calls SandboxControl.GetCordon and closes the connection.
func GetCordon(ctx context.Context, target, apiKey string, tlsCfg *TLS) (bool, error) {
	opts, err := dialOpts(target, tlsCfg)
	if err != nil {
		return false, err
	}
	conn, err := grpc.NewClient(target, opts...)
	if err != nil {
		return false, fmt.Errorf("runnerctl dial: %w", err)
	}
	defer conn.Close()

	resp, err := pb.NewSandboxControlClient(conn).GetCordon(withCallMetadata(ctx, apiKey), &pb.GetCordonRequest{})
	return resp.GetCordoned(), err
}

// SetCordon calls SandboxControl.SetCordon, closes the connection and returns
// the state after the call. A non-empty runnerID makes any other runner refuse.
func SetCordon(ctx context.Context, target, apiKey string, tlsCfg *TLS, runnerID string, cordoned bool) (bool, error) {
	opts, err := dialOpts(target, tlsCfg)
	if err != nil {
		return false, err
	}
	conn, err := grpc.NewClient(target, opts...)
	if err != nil {
		return false, fmt.Errorf("runnerctl dial: %w", err)
	}
	defer conn.Close()

	resp, err := pb.NewSandboxControlClient(conn).SetCordon(withCallMetadata(ctx, apiKey), &pb.SetCordonRequest{Cordoned: cordoned, RunnerId: runnerID})
	return resp.GetCordoned(), err
}
