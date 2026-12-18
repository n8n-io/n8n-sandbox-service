// Build the client TLS configuration and gRPC credentials for a connection with
// mutual TLS.

package grpctls

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"

	"google.golang.org/grpc/credentials"
)

var errNoPEMCertificates = errors.New("grpctls: no PEM certificates")

// NewClientTLSConfig builds an mTLS client config that presents clientCertFile
// and verifies the server against serverCAFile.
// serverName is used for certificate verification (SNI / hostname); may be empty to use the dial target host.
func NewClientTLSConfig(serverCAFile, clientCertFile, clientKeyFile, serverName string) (*tls.Config, error) {
	caPEM, err := os.ReadFile(serverCAFile) //nolint:gosec // Every non-test caller passes the operator-set CA file path.
	if err != nil {
		return nil, fmt.Errorf("grpctls: read server CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("%w in %s", errNoPEMCertificates, serverCAFile)
	}

	reloader, err := reloaderFor(clientCertFile, clientKeyFile)
	if err != nil {
		return nil, fmt.Errorf("grpctls: load client key pair: %w", err)
	}

	return &tls.Config{
		RootCAs:              pool,
		ServerName:           serverName,
		GetClientCertificate: reloader.GetClientCertificate,
		MinVersion:           tls.VersionTLS13,
	}, nil
}

// NewClientTransportCredentials builds mTLS client credentials for a gRPC channel
// (runner → API registration, API → runner SandboxControl).
// serverCAFile must contain PEM certificate(s) for the CA that signed the peer's server certificate.
// serverName is used for certificate verification (SNI / hostname); may be empty to use the dial target host.
func NewClientTransportCredentials(serverCAFile, clientCertFile, clientKeyFile, serverName string) (credentials.TransportCredentials, error) {
	tlsConf, err := NewClientTLSConfig(serverCAFile, clientCertFile, clientKeyFile, serverName)
	if err != nil {
		return nil, err
	}
	return credentials.NewTLS(tlsConf), nil
}
