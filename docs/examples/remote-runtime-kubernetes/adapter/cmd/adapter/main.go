// The runtime adapter: serves the RemoteRuntime gRPC service over TLS, and runs
// the sandboxes on the Kubernetes cluster of its kubeconfig or service account.

package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/v1/google"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/n8n-io/sandbox-service/docs/examples/remote-runtime-kubernetes/adapter/internal/config"
	"github.com/n8n-io/sandbox-service/docs/examples/remote-runtime-kubernetes/adapter/internal/kube"
	"github.com/n8n-io/sandbox-service/docs/examples/remote-runtime-kubernetes/adapter/internal/server"
	"github.com/n8n-io/sandbox-service/docs/examples/remote-runtime-kubernetes/adapter/internal/volume"
	"github.com/n8n-io/sandbox-service/internal/runner/runtime/remote/pb"
)

const (
	// pollInterval is how often a call that waits looks at its Sandbox. A create
	// or a start takes more than 20 s on GKE, so half a second adds little, and
	// 25 creates at once make 50 requests a second.
	pollInterval = 500 * time.Millisecond

	// The client-go defaults (5 and 10 requests a second) would slow the polls of
	// a burst of creates.
	kubeQueriesPerSecond = 50
	kubeBurst            = 100

	// shutdownTimeout is how long a call may take to end at shutdown. The runner
	// repeats a call that this cuts off.
	shutdownTimeout = 30 * time.Second
)

func main() {
	if err := run(); err != nil {
		slog.Error("the adapter stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load(os.LookupEnv)
	if err != nil {
		return err
	}
	kubeConfig, err := loadKubeConfig(cfg.Kubeconfig)
	if err != nil {
		return err
	}
	dynamicClient, err := dynamic.NewForConfig(kubeConfig)
	if err != nil {
		return fmt.Errorf("kubernetes client: %w", err)
	}

	var registry *volume.Registry
	if cfg.VolumeRepository != "" {
		keychain := authn.NewMultiKeychain(authn.DefaultKeychain, google.Keychain)
		if registry, err = volume.NewRegistry(cfg.VolumeRepository, cfg.VolumePlatform, keychain); err != nil {
			return err
		}
	}

	tlsConfig, err := loadTLSConfig(cfg)
	if err != nil {
		return err
	}
	options := append(server.Interceptors(cfg.Token), grpc.Creds(credentials.NewTLS(tlsConfig)))
	grpcServer := grpc.NewServer(options...)
	pb.RegisterRemoteRuntimeServer(grpcServer, server.New(kube.NewClient(dynamicClient, cfg.Namespace, pollInterval), registry, cfg))

	listener, err := net.Listen("tcp", cfg.ListenAddress)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		stopped := make(chan struct{})
		go func() {
			grpcServer.GracefulStop()
			close(stopped)
		}()
		select {
		case <-stopped:
		case <-time.After(shutdownTimeout):
			grpcServer.Stop()
		}
	}()

	// The cluster is in the log, so that a person sees which one the adapter changes.
	slog.Info("serving", "address", listener.Addr().String(), "kubernetes", kubeConfig.Host, "namespace", cfg.Namespace, "volumes", registry != nil)
	// Serve returns as soon as the shutdown starts, so wait for the calls to end.
	serveErr := grpcServer.Serve(listener)
	stop()
	<-shutdownDone
	return serveErr
}

// loadKubeConfig uses the file that the operator names, or else the service
// account of the pod. It never reads a default kubeconfig.
func loadKubeConfig(kubeconfigPath string) (*rest.Config, error) {
	var kubeConfig *rest.Config
	var err error
	if kubeconfigPath != "" {
		kubeConfig, err = clientcmd.BuildConfigFromFlags("", kubeconfigPath)
	} else {
		kubeConfig, err = rest.InClusterConfig()
	}
	if err != nil {
		return nil, fmt.Errorf("kubernetes configuration (set ADAPTER_KUBECONFIG outside a cluster): %w", err)
	}
	kubeConfig.QPS, kubeConfig.Burst = kubeQueriesPerSecond, kubeBurst
	return kubeConfig, nil
}

// loadTLSConfig asks for TLS 1.3, as runner-remote does, and for a client
// certificate when a client CA is set.
func loadTLSConfig(cfg config.Config) (*tls.Config, error) {
	certificate, err := tls.LoadX509KeyPair(cfg.TLSCertFile, cfg.TLSKeyFile)
	if err != nil {
		return nil, fmt.Errorf("load the TLS certificate: %w", err)
	}
	tlsConfig := &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS13}
	if cfg.TLSClientCAFile != "" {
		caPEM, err := os.ReadFile(cfg.TLSClientCAFile)
		if err != nil {
			return nil, fmt.Errorf("read the client CA: %w", err)
		}
		tlsConfig.ClientCAs = x509.NewCertPool()
		if !tlsConfig.ClientCAs.AppendCertsFromPEM(caPEM) {
			return nil, errors.New("the client CA file holds no PEM certificates")
		}
		tlsConfig.ClientAuth = tls.RequireAndVerifyClientCert
	}
	return tlsConfig, nil
}
