// Tests the real gRPC connection: TLS against the configured CA and the bearer token.

package remote

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/n8n-io/sandbox-service/internal/runner/config"
	"github.com/n8n-io/sandbox-service/internal/runner/runtime/remote/pb"
)

// testCA makes a self-signed CA for 127.0.0.1 and writes its certificate file.
// The server presents the same certificate.
func testCA(t *testing.T, dir, name string) (pair tls.Certificate, caFile string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	caFile = filepath.Join(dir, name+".pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, caFile
}

func TestConnectionUsesTLSAgainstTheConfiguredCAAndTheToken(t *testing.T) {
	const token = "adapter-secret-token"
	dir := t.TempDir()
	serverPair, caFile := testCA(t, dir, "adapter")
	_, otherCAFile := testCA(t, dir, "other")

	for name, cfg := range map[string]Config{
		"TLS and token":                          {AdapterCAFile: caFile, AdapterToken: token},
		"wrong token":                            {AdapterCAFile: caFile, AdapterToken: "other"},
		"server not signed by the configured CA": {AdapterCAFile: otherCAFile, AdapterToken: token},
	} {
		t.Run(name, func(t *testing.T) {
			server := grpc.NewServer(
				grpc.Creds(credentials.NewTLS(&tls.Config{Certificates: []tls.Certificate{serverPair}, MinVersion: tls.VersionTLS13})),
				grpc.UnaryInterceptor(func(ctx context.Context, request any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
					if values := metadata.ValueFromIncomingContext(ctx, "authorization"); len(values) != 1 || values[0] != "Bearer "+token {
						return nil, status.Error(codes.Unauthenticated, "bad token")
					}
					return handler(ctx, request)
				}))
			pb.RegisterRemoteRuntimeServer(server, newFakeAdapter("http://unused.invalid"))
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			go func() { _ = server.Serve(listener) }()
			t.Cleanup(server.Stop)

			cfg.AdapterAddr, cfg.SandboxImage = listener.Addr().String(), testImage
			runtime, err := New(&config.Config{RunnerID: testRunnerID}, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer runtime.Shutdown(context.Background())
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			runtime.Prepare(ctx)

			ready := runtime.Ready(context.Background()) == nil
			if ready != (name == "TLS and token") {
				t.Errorf("ready = %v", ready)
			}
		})
	}
}
