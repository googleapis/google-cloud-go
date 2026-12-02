// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build linux

package storage

import (
	"net"
	"syscall"
	"testing"
	"time"

	"cloud.google.com/go/storage/experimental"
)

func getTCPUserTimeoutMS(t *testing.T, conn *net.TCPConn) int {
	t.Helper()
	rawConn, err := conn.SyscallConn()
	if err != nil {
		t.Fatalf("SyscallConn: %v", err)
	}
	var got int
	var sockErr error
	if err := rawConn.Control(func(fd uintptr) {
		got, sockErr = syscall.GetsockoptInt(int(fd), syscall.IPPROTO_TCP, linuxTCPUserTimeout)
	}); err != nil {
		t.Fatalf("Control: %v", err)
	}
	if sockErr != nil {
		t.Fatalf("GetsockoptInt(TCP_USER_TIMEOUT): %v", sockErr)
	}
	return got
}

func TestSetTCPUserTimeout_Linux(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	t.Cleanup(func() { _ = lis.Close() })
	go func() {
		for {
			c, err := lis.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	for _, tc := range []struct {
		name   string
		kp     *experimental.GRPCKeepaliveConfig
		path   string
		wantMS int
	}{
		{
			name:   "keepalive 60s sets 60000ms",
			kp:     &experimental.GRPCKeepaliveConfig{Timeout: 60 * time.Second},
			path:   networkPathCloud,
			wantMS: 60000,
		},
		{
			name:   "nil keepalive on cloudpath leaves 0ms",
			kp:     nil,
			path:   networkPathCloud,
			wantMS: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, err := net.Dial("tcp", lis.Addr().String())
			if err != nil {
				t.Fatalf("net.Dial: %v", err)
			}
			defer func() { _ = conn.Close() }()

			timeout := resolveGRPCTCPUserTimeout(tc.kp, tc.path)
			if err := setTCPUserTimeout(conn, timeout); err != nil {
				t.Fatalf("setTCPUserTimeout(%v): %v", timeout, err)
			}
			if got := getTCPUserTimeoutMS(t, conn.(*net.TCPConn)); got != tc.wantMS {
				t.Errorf("TCP_USER_TIMEOUT = %d ms, want %d ms", got, tc.wantMS)
			}
		})
	}
}
