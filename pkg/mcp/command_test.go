// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/NVIDIA/cluster-readiness-engine/pkg/kubeconfig"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/mcpserver"
)

// stalledAPIServer accepts TCP connections and never answers, like a hung
// API server or a load balancer with a dead backend. It returns a kubeconfig
// that points at it.
func stalledAPIServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})

	kubeconfigPath := filepath.Join(t.TempDir(), "kubeconfig")
	content := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: stalled
  cluster:
    server: http://%s
contexts:
- name: stalled
  context:
    cluster: stalled
    user: stalled
current-context: stalled
users:
- name: stalled
  user: {}
`, ln.Addr())
	if err := os.WriteFile(kubeconfigPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return kubeconfigPath
}

// TestToolCallEndsWhenAPIServerStalls drives a tool call through a real MCP
// session against an API server that never answers. The call must come back
// as a tool error within the request timeout instead of blocking forever.
func TestToolCallEndsWhenAPIServerStalls(t *testing.T) {
	cf := kubeconfig.NewConfigFlags(true)
	*cf.KubeConfig = stalledAPIServer(t)

	c, err := newClient(cf, time.Second)
	if err != nil {
		t.Fatal(err)
	}

	server := mcpserver.New(&mcpserver.Store{Client: c}, "test")
	serverTransport, clientTransport := mcpsdk.NewInMemoryTransports()
	ctx := context.Background()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	session, err := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "test-client", Version: "0.0.1"}, nil).
		Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}

	type outcome struct {
		res *mcpsdk.CallToolResult
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := session.CallTool(ctx, &mcpsdk.CallToolParams{
			Name:      "get_certification_status",
			Arguments: map[string]any{"name": "any"},
		})
		done <- outcome{res, err}
	}()

	// The sessions are closed only once the call has returned: closing them
	// waits for the running handler, so a blocked call would block the test.
	select {
	case o := <-done:
		_ = session.Close()
		_ = serverSession.Close()
		if o.err != nil {
			t.Fatalf("CallTool: %v", o.err)
		}
		if !o.res.IsError {
			t.Fatalf("expected a tool error from a stalled API server, got %+v", o.res)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("tool call still blocked after 15s against a stalled API server with a 1s request timeout")
	}
}

func TestRequestTimeoutFlag(t *testing.T) {
	cmd := newServeCommand("test")
	f := cmd.Flags().Lookup("request-timeout")
	if f == nil {
		t.Fatal("serve has no --request-timeout flag")
	}
	if f.DefValue != defaultRequestTimeout.String() {
		t.Fatalf("--request-timeout default = %s, want %s", f.DefValue, defaultRequestTimeout)
	}

	cmd.SetArgs([]string{"--request-timeout=-1s"})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "must not be negative") {
		t.Fatalf("a negative --request-timeout was not refused: %v", err)
	}
}
