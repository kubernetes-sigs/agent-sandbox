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
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	portv1 "sigs.k8s.io/agent-sandbox/packages/sandboxd/spec/port/v1"
)

// newPortClient hosts a PortServer on an in-memory gRPC server.
func newPortClient(t *testing.T) portv1.PortServiceClient {
	t.Helper()
	client, _ := newPortClientServer(t)
	return client
}

func newPortClientServer(t *testing.T, opts ...grpc.ServerOption) (portv1.PortServiceClient, *grpc.Server) {
	t.Helper()
	lis := bufconn.Listen(1024 * 1024)
	grpcServer := grpc.NewServer(opts...)
	portv1.RegisterPortServiceServer(grpcServer, NewPortServer(logr.Discard()))
	go func() { _ = grpcServer.Serve(lis) }()

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, conn.Close())
		grpcServer.GracefulStop()
		_ = lis.Close()
	})
	return portv1.NewPortServiceClient(conn), grpcServer
}

func portRequest(port uint32) *portv1.ConnectRequest {
	return &portv1.ConnectRequest{Message: &portv1.ConnectRequest_Port{Port: port}}
}

func dataRequest(data string) *portv1.ConnectRequest {
	return &portv1.ConnectRequest{Message: &portv1.ConnectRequest_Data{Data: []byte(data)}}
}

// listenLoopback returns a listener on a free loopback port.
func listenLoopback(t *testing.T) *net.TCPListener {
	t.Helper()
	lis, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = lis.Close() })
	return lis
}

func recvAll(t *testing.T, stream portv1.PortService_ConnectClient) string {
	t.Helper()
	var got []byte
	for {
		resp, err := stream.Recv()
		if err == io.EOF {
			return string(got)
		}
		require.NoError(t, err)
		got = append(got, resp.GetData()...)
	}
}

// TestPortConnectRelaysBothWays checks that the client's half-close reaches
// the TCP peer, which then answers and closes the call.
func TestPortConnectRelaysBothWays(t *testing.T) {
	lis := listenLoopback(t)
	served := make(chan string, 1)
	go func() {
		conn, err := lis.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		got, _ := io.ReadAll(conn)
		served <- string(got)
		_, _ = conn.Write([]byte("pong:" + string(got)))
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stream, err := newPortClient(t).Connect(ctx)
	require.NoError(t, err)
	require.NoError(t, stream.Send(portRequest(uint32(lis.Addr().(*net.TCPAddr).Port))))
	require.NoError(t, stream.Send(dataRequest("ping")))
	require.NoError(t, stream.CloseSend())

	require.Equal(t, "pong:ping", recvAll(t, stream))
	require.Equal(t, "ping", <-served)
}

// TestPortConnectCancelAfterHalfClose checks that cancelling a half-closed
// call against a silent peer ends the handler.
func TestPortConnectCancelAfterHalfClose(t *testing.T) {
	lis := listenLoopback(t)
	halfClosed := make(chan struct{})
	go func() {
		conn, err := lis.Accept()
		if err != nil {
			return
		}
		t.Cleanup(func() { _ = conn.Close() })
		// EOF means the handler already called CloseWrite.
		_, _ = io.Copy(io.Discard, conn)
		close(halfClosed)
	}()

	handlerDone := make(chan struct{})
	client, _ := newPortClientServer(t, grpc.StreamInterceptor(
		func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, h grpc.StreamHandler) error {
			defer close(handlerDone)
			return h(srv, ss)
		}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream, err := client.Connect(ctx)
	require.NoError(t, err)
	require.NoError(t, stream.Send(portRequest(uint32(lis.Addr().(*net.TCPAddr).Port))))
	require.NoError(t, stream.CloseSend())
	select {
	case <-halfClosed:
	case <-time.After(5 * time.Second):
		t.Fatal("peer never saw the half-close")
	}
	cancel()

	select {
	case <-handlerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("handler still running after the call was cancelled")
	}
}

func TestPortConnectRejectsBadRequests(t *testing.T) {
	closed := listenLoopback(t)
	closedPort := uint32(closed.Addr().(*net.TCPAddr).Port)
	require.NoError(t, closed.Close())

	tests := []struct {
		name string
		send []*portv1.ConnectRequest
		code codes.Code
	}{
		{"no messages", nil, codes.InvalidArgument},
		{"first message is data", []*portv1.ConnectRequest{dataRequest("x")}, codes.InvalidArgument},
		{"port zero", []*portv1.ConnectRequest{portRequest(0)}, codes.InvalidArgument},
		{"port too large", []*portv1.ConnectRequest{portRequest(65536)}, codes.InvalidArgument},
		{"nothing listening", []*portv1.ConnectRequest{portRequest(closedPort)}, codes.Unavailable},
	}
	client := newPortClient(t)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			stream, err := client.Connect(ctx)
			require.NoError(t, err)
			for _, req := range tt.send {
				require.NoError(t, stream.Send(req))
			}
			require.NoError(t, stream.CloseSend())
			_, err = stream.Recv()
			require.Equal(t, tt.code, status.Code(err), "err: %v", err)
		})
	}
}

func TestPortConnectRejectsPortAfterFirstMessage(t *testing.T) {
	lis := listenLoopback(t)
	go func() {
		if conn, err := lis.Accept(); err == nil {
			_, _ = io.Copy(io.Discard, conn)
			_ = conn.Close()
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stream, err := newPortClient(t).Connect(ctx)
	require.NoError(t, err)
	port := uint32(lis.Addr().(*net.TCPAddr).Port)
	require.NoError(t, stream.Send(portRequest(port)))
	require.NoError(t, stream.Send(portRequest(port)))
	_, err = stream.Recv()
	require.Equal(t, codes.InvalidArgument, status.Code(err), "err: %v", err)
}

func TestServerDisablePortForward(t *testing.T) {
	for _, disable := range []bool{false, true} {
		srv, err := New(Options{RootDir: t.TempDir(), DisablePortForward: disable, Log: logr.Discard()})
		require.NoError(t, err)
		grpcServer := grpc.NewServer()
		srv.RegisterGRPC(grpcServer)
		_, registered := grpcServer.GetServiceInfo()[portv1.PortService_ServiceDesc.ServiceName]
		require.Equal(t, !disable, registered, "disable=%v", disable)
	}
}
