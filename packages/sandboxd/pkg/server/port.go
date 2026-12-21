// Copyright 2026 The Kubernetes Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strconv"
	"time"

	"github.com/go-logr/logr"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	portv1 "sigs.k8s.io/agent-sandbox/packages/sandboxd/spec/port/v1"
)

const (
	// portDialTimeout bounds each connection attempt to a sandbox port.
	portDialTimeout = 5 * time.Second
	// portCopyBufferSize is the largest chunk sent in one ConnectResponse.
	portCopyBufferSize = 32 * 1024
)

// loopbackHosts are the only addresses Connect dials, so the API cannot reach
// other hosts. Servers bound only to ::1 are reachable through the second one.
var loopbackHosts = []string{"127.0.0.1", "::1"}

// PortServer implements the PortService gRPC API.
type PortServer struct {
	portv1.UnimplementedPortServiceServer
	log logr.Logger
}

// NewPortServer builds a PortServer.
func NewPortServer(log logr.Logger) *PortServer {
	if log.GetSink() == nil {
		log = logr.Discard()
	}
	return &PortServer{log: log}
}

// Connect implements PortService.Connect.
func (s *PortServer) Connect(stream portv1.PortService_ConnectServer) error {
	first, err := stream.Recv()
	if errors.Is(err, io.EOF) {
		return status.Error(codes.InvalidArgument, "first message must set port")
	}
	if err != nil {
		return err
	}
	port := first.GetPort()
	if port < 1 || port > 65535 {
		return status.Errorf(codes.InvalidArgument, "first message must set a port in 1-65535, got %d", port)
	}

	conn, err := dialLoopback(stream.Context(), int(port))
	if err != nil {
		return status.Errorf(codes.Unavailable, "connect to port %d: %v", port, err)
	}
	defer func() { _ = conn.Close() }()
	// Unblock reads on cancel or shutdown, even after the client half-closed.
	defer context.AfterFunc(stream.Context(), func() { _ = conn.Close() })()

	recvErr := make(chan error, 1)
	go func() {
		err := relayToConn(stream, conn)
		recvErr <- err
		if err != nil {
			// Unblock relayFromConn only after recording err, so it is the error reported.
			_ = conn.Close()
		}
	}()

	err = relayFromConn(stream, conn)
	select {
	case rerr := <-recvErr:
		if rerr != nil {
			err = rerr
		}
	default:
	}
	if err != nil {
		s.log.V(4).Info("port connection ended with error", "port", port, "error", err.Error())
	}
	return err
}

// dialLoopback connects to port on the first loopback address that accepts it.
func dialLoopback(ctx context.Context, port int) (*net.TCPConn, error) {
	ctx, cancel := context.WithTimeout(ctx, portDialTimeout)
	defer cancel()
	var errs []error
	for _, host := range loopbackHosts {
		conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
		if err == nil {
			return conn.(*net.TCPConn), nil
		}
		errs = append(errs, err)
	}
	return nil, errors.Join(errs...)
}

// relayToConn writes the client's data messages to conn. When the client
// closes its send side it half-closes conn.
func relayToConn(stream portv1.PortService_ConnectServer, conn *net.TCPConn) error {
	for {
		req, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return conn.CloseWrite()
		}
		if err == nil {
			if _, ok := req.GetMessage().(*portv1.ConnectRequest_Data); !ok {
				err = status.Error(codes.InvalidArgument, "messages after the first must set data")
			} else if _, werr := conn.Write(req.GetData()); werr != nil {
				err = status.Errorf(codes.Unavailable, "write to port: %v", werr)
			}
		}
		if err != nil {
			return err
		}
	}
}

// relayFromConn sends what conn reads to the client until conn stops sending.
func relayFromConn(stream portv1.PortService_ConnectServer, conn net.Conn) error {
	buf := make([]byte, portCopyBufferSize)
	for {
		n, err := conn.Read(buf)
		if n > 0 {
			// Send may read the message lazily, so don't reuse buf.
			if serr := stream.Send(&portv1.ConnectResponse{Data: bytes.Clone(buf[:n])}); serr != nil {
				return serr
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			if cerr := stream.Context().Err(); cerr != nil {
				return status.FromContextError(cerr).Err()
			}
			return status.Errorf(codes.Unavailable, "read from port: %v", err)
		}
	}
}
