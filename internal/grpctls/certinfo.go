// Support logging the certificates this process sees. Format a certificate
// serial number, get the certificate of a gRPC peer, and log a peer certificate
// the first time this process sees it for its subject and issuer, so a renewal
// is logged too.

package grpctls

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
)

// CertSerial formats a certificate's serial number like `openssl x509 -serial`
// does, so log lines can be compared with what openssl shows for a file.
func CertSerial(certificate *x509.Certificate) string {
	if certificate == nil || certificate.SerialNumber == nil {
		return ""
	}
	return fmt.Sprintf("%X", certificate.SerialNumber.Bytes())
}

func fingerprint(certificate *x509.Certificate) string {
	sum := sha256.Sum256(certificate.Raw)
	return string(sum[:])
}

// PeerCertificate returns the leaf certificate the peer of a gRPC call presented
// in the TLS handshake, or nil.
func PeerCertificate(ctx context.Context) *x509.Certificate {
	peerInfo, ok := peer.FromContext(ctx)
	if !ok {
		return nil
	}
	info, ok := peerInfo.AuthInfo.(credentials.TLSInfo)
	if !ok || len(info.State.PeerCertificates) == 0 {
		return nil
	}
	return info.State.PeerCertificates[0]
}

// NotePeerUnaryClientInterceptor passes the server certificate of every call
// that got a stream on a TLS connection to NotePeer, whether or not the call
// succeeded: the handshake already authenticated the server. gRPC fills in the
// peer only once a stream exists, so a call that fails before that notes nothing.
func NotePeerUnaryClientInterceptor(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	var peerInfo peer.Peer
	err := invoker(ctx, method, req, reply, cc, append(opts, grpc.Peer(&peerInfo))...)
	if info, ok := peerInfo.AuthInfo.(credentials.TLSInfo); ok && len(info.State.PeerCertificates) > 0 {
		NotePeer(info.State.PeerCertificates[0])
	}
	return err
}

// maxSeenPeers bounds the peers remembered so far. A deployment has one entry
// per peer identity (one per runner at most), so it only fills up in a process
// that has seen thousands of identities; the set then starts over.
const maxSeenPeers = 4096

// seenPeers maps a peer identity (subject and issuer) to the fingerprint of the
// certificate last logged for it.
var seenPeers = struct {
	mu sync.Mutex
	fp map[string]string
}{fp: map[string]string{}}

// NotePeer logs certificate the first time this process sees it for its subject and issuer, and
// reports whether it did, so a renewal on the other side of a connection shows
// up in this process's log. Call it only with the certificate of a peer that
// completed the handshake and authenticated: tls.Config.VerifyConnection runs
// before the peer has proven it holds the key.
func NotePeer(certificate *x509.Certificate) bool {
	if certificate == nil {
		return false
	}
	id := certificate.Subject.String() + "\x00" + certificate.Issuer.String()
	fp := fingerprint(certificate)
	seenPeers.mu.Lock()
	if seenPeers.fp[id] == fp {
		seenPeers.mu.Unlock()
		return false
	}
	if len(seenPeers.fp) >= maxSeenPeers {
		clear(seenPeers.fp)
	}
	seenPeers.fp[id] = fp
	seenPeers.mu.Unlock()

	slog.Info("tls peer certificate first seen",
		"subject", certificate.Subject.CommonName,
		"serial", CertSerial(certificate),
		"not_after", certificate.NotAfter.UTC().Format(time.RFC3339))
	return true
}
