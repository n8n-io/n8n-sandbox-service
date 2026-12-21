// Tests the bearer token and TLS the way runner-remote connects: TLS 1.3 against
// its own CA, and "authorization: Bearer <token>" on each call.

package server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"

	"github.com/n8n-io/sandbox-service/internal/runner/runtime/remote/pb"
)

// bearerCredentials is what runner-remote sets on its connection.
type bearerCredentials struct{ token string }

func (bearer bearerCredentials) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{"authorization": "Bearer " + bearer.token}, nil
}

func (bearerCredentials) RequireTransportSecurity() bool { return true }

func TestCallsNeedTheBearerToken(t *testing.T) {
	const token = "adapter-secret-token"
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "adapter"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certificate := x509.NewCertPool()
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	certificate.AddCert(parsed)

	cluster := newFakeCluster(t)
	options := append(Interceptors(token), grpc.Creds(credentials.NewTLS(&tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}, MinVersion: tls.VersionTLS13,
	})))
	grpcServer := grpc.NewServer(options...)
	pb.RegisterRemoteRuntimeServer(grpcServer, New(newTestKubeClient(cluster), nil, testConfig()))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = grpcServer.Serve(listener) }()
	t.Cleanup(grpcServer.Stop)

	for name, test := range map[string]struct {
		options []grpc.DialOption
		want    codes.Code
	}{
		"right token":  {[]grpc.DialOption{grpc.WithPerRPCCredentials(bearerCredentials{token})}, codes.OK},
		"wrong token":  {[]grpc.DialOption{grpc.WithPerRPCCredentials(bearerCredentials{"other"})}, codes.Unauthenticated},
		"longer token": {[]grpc.DialOption{grpc.WithPerRPCCredentials(bearerCredentials{token + "x"})}, codes.Unauthenticated},
		"no token":     {nil, codes.Unauthenticated},
		"empty token":  {[]grpc.DialOption{grpc.WithPerRPCCredentials(bearerCredentials{""})}, codes.Unauthenticated},
	} {
		t.Run(name, func(t *testing.T) {
			connection, err := grpc.NewClient(listener.Addr().String(), append(test.options,
				grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{RootCAs: certificate, MinVersion: tls.VersionTLS13})))...)
			if err != nil {
				t.Fatal(err)
			}
			defer connection.Close()
			client := pb.NewRemoteRuntimeClient(connection)

			_, err = client.GetInfo(t.Context(), &pb.GetInfoRequest{})
			wantCode(t, err, test.want)

			stream, err := client.PutVolume(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			_, err = stream.CloseAndRecv()
			if test.want == codes.Unauthenticated {
				wantCode(t, err, codes.Unauthenticated)
			} else {
				wantCode(t, err, codes.Unimplemented) // The service got through: it keeps no volumes.
			}
		})
	}
}
