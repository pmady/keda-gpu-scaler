/*
Copyright 2026 The keda-gpu-scaler Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package aggregator

import (
	"net"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
)

func newClientConn(t *testing.T) *grpc.ClientConn {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = lis.Close() })

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	return conn
}

func TestDropStaleConnsClosesUndiscoveredAddresses(t *testing.T) {
	c := New(Config{})

	stale := newClientConn(t)
	kept := newClientConn(t)
	t.Cleanup(func() { _ = kept.Close() })

	c.conns["10.0.0.1:50051"] = stale
	c.conns["10.0.0.2:50051"] = kept

	c.dropStaleConns([]string{"10.0.0.2:50051"})

	if _, ok := c.conns["10.0.0.1:50051"]; ok {
		t.Error("stale connection was not removed from the pool")
	}
	if got := stale.GetState(); got != connectivity.Shutdown {
		t.Errorf("stale connection state = %v, want %v", got, connectivity.Shutdown)
	}
	if _, ok := c.conns["10.0.0.2:50051"]; !ok {
		t.Error("connection to a discovered address was dropped")
	}
}
