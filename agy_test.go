package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPBridge(t *testing.T) {
	t.Setenv(childEnv, "")
	workspace := t.TempDir()
	binary := filepath.Join(workspace, "agy")
	const stub = `#!/bin/sh
set -eu
if [ "$1" = --version ]; then
    echo 1.5.test
    exit
fi
: "${GEMINI_MCP_AGY_CHILD:?}"
test -f ./fixture
echo '{"event":"init","conversation_id":"demo","init":{"tools":["view_file"],"permission_mode":"request-review"}}'
if [ "$3" = --input-format ]; then
    exit
fi
test "$3" = --disable-slash-commands
test "$4" = "--print=Read ./fixture"
echo '{"event":"step_update","step_update":{"step_type":"tool","step_index":2,"state":"ACTIVE","tool_name":"read_file","tool_info":{"parameters":{"Path":"fixture"}}}}'
echo '{"event":"step_update","step_update":{"step_type":"tool","step_index":2,"state":"DONE","tool_name":"read_file","tool_info":{"output":"6 bytes"}}}'
echo '{"event":"result","result":{"conversation_id":"demo","status":"SUCCESS","response":"bridge"}}'
`
	if err := os.WriteFile(binary, []byte(stub), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "fixture"), []byte("bridge"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	runner := &agyRunner{binary: binary, workspace: workspace, timeout: 3 * time.Second, busy: make(chan struct{}, 1)}
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	session, err := newServer(runner).Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0.0.1"}, nil)
	conn, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	list, err := conn.ListTools(ctx, nil)
	if err != nil || len(list.Tools) != 3 {
		t.Fatalf("expected three tools, got %+v (%v)", list, err)
	}
	call := func(name string, args any) map[string]any {
		t.Helper()
		res, err := conn.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil || res.IsError {
			t.Fatalf("%s failed: %+v (%v)", name, res, err)
		}
		return res.StructuredContent.(map[string]any)
	}

	if out := call("antigravity_status", nil); out["agyVersion"] != "1.5.test" || out["workspace"] != workspace {
		t.Fatalf("status: %v", out)
	}
	if out := call("antigravity_tools", nil); out["permissionMode"] != "request-review" || out["tools"].([]any)[0] != "view_file" {
		t.Fatalf("catalog: %v", out)
	}
	out := call("antigravity_run", runInput{Prompt: "Read ./fixture"})
	calls := out["calls"].([]any)
	if out["response"] != "bridge" || len(calls) != 1 {
		t.Fatalf("run: %v", out)
	}
	step := calls[0].(map[string]any)
	if step["name"] != "read_file" || step["state"] != "DONE" || step["output"] != "6 bytes" || step["parameters"].(map[string]any)["Path"] != "fixture" {
		t.Fatalf("tool call: %v", step)
	}
}
