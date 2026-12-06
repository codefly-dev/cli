// Package grpcendpoint dials a gRPC endpoint with its declared transport.
package grpcendpoint

import (
	"crypto/tls"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
)

// Target is how this run reaches a running service's gRPC endpoint: the
// dial address of its recorded network instance and whether the endpoint
// declares itself secured.
type Target struct {
	Address string
	Secure  bool
}

// Dial opens a client connection to the target with the transport its
// declaration asks for, as readiness dials it. The connection is lazy; the
// caller closes it.
func (target Target) Dial() (*grpc.ClientConn, error) {
	return grpc.NewClient(target.Address, grpc.WithTransportCredentials(grpcTransport(target.Secure)))
}

// grpcTransport is the transport a gRPC endpoint's own `secured` declaration
// asks for: TLS when it declares it, plaintext otherwise. It is decided by the
// declaration, never guessed from an address: core writes no scheme into a
// gRPC endpoint's address.
func grpcTransport(secure bool) credentials.TransportCredentials {
	if secure {
		return credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12})
	}
	return insecure.NewCredentials()
}
