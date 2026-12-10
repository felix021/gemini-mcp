package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestLocalModelDispatchesOnce(t *testing.T) {
	const wire = `{"tools":[{"functionDeclarations":[{"name":"read_file","parametersJsonSchema":{"type":"object","properties":{"Path":{"type":"string"}},"required":["Path"],"additionalProperties":false}}]}]}`
	var request modelRequest
	if err := json.Unmarshal([]byte(wire), &request); err != nil {
		t.Fatal(err)
	}
	call := nativeCall{Name: "read_file", Args: json.RawMessage(`{"Path":"/project/source.go"}`)}
	model := localModel{call: &call}
	if got := model.reply(request).FunctionCall; got == nil || got.Name != call.Name || string(got.Args) != string(call.Args) {
		t.Fatalf("dispatched %+v", got)
	}
	if model.reply(request).FunctionCall != nil {
		t.Fatal("repeated model request dispatched the tool again")
	}
	result := &nativeResult{Name: "read_file", Response: json.RawMessage(`{"output":"source"}`)}
	request.Contents = []modelContent{{Parts: []modelPart{{FunctionResponse: result}}}}
	if model.reply(request).FunctionCall != nil || model.result != result {
		t.Fatalf("did not capture native result: %+v", model.result)
	}

	badCall := nativeCall{Name: "read_file", Args: json.RawMessage(`{"Path":17}`)}
	reject := localModel{call: &badCall}
	if reject.reply(request).FunctionCall != nil || reject.err == nil {
		t.Fatal("local model dispatched arguments rejected by agy schema")
	}
}

func TestNativePermissionFailure(t *testing.T) {
	input := `{"event":"init","init":{"tools":["write_to_file"]}}
{"event":"step_update","step_update":{"step_type":"tool","step_index":1,"state":"ERROR","tool_name":"write_file","tool_info":{"error":{"type":"TOOL_ERROR","message":"permission denied for /project/file.txt"}}}}
{"event":"result","result":{"status":"SUCCESS","response":""}}
`
	trace, err := parseStream([]byte(input), true)
	if err != nil {
		t.Fatal(err)
	}
	failure := nativeFailure(trace, "write_file")
	if failure == nil || !strings.Contains(failure.Error(), "permission denied for /project/file.txt") {
		t.Fatalf("failure: %v", failure)
	}
}

func TestLocalEndpointRoutesOnlyCurrentTurn(t *testing.T) {
	previous := modelContent{Role: "user", Parts: []modelPart{{Text: directPromptPrefix + "previous"}}}
	current := modelContent{Role: "user", Parts: []modelPart{{Text: "<USER_REQUEST>\n" + directPromptPrefix + "current\n</USER_REQUEST>"}}}
	returned := modelContent{Role: "user", Parts: []modelPart{{Text: "Tool result"}, {FunctionResponse: &nativeResult{Name: "read_file"}}}}
	router := localModel{marker: directPromptPrefix + "current"}
	if router.owns(modelRequest{Contents: []modelContent{previous}}) {
		t.Fatal("accepted a request for the previous turn")
	}
	if !router.owns(modelRequest{Contents: []modelContent{previous, current, returned}}) {
		t.Fatal("failed to associate a tool response with the current turn")
	}
	current.Parts[0].Text = directPromptPrefix + "next"
	if router.owns(modelRequest{Contents: []modelContent{previous, current, returned}}) {
		t.Fatal("accepted a request for a different turn")
	}
}

func TestLazyMCPDiscoveryAndDispatch(t *testing.T) {
	instruction := modelContent{Parts: []modelPart{{Text: "<mcp_servers>\n" +
		"```\n# example\nLazy:\nexample_tool\n```\n" +
		"# probe-server\nEager:\neager_tool\nLazy:\necho\n../unexpected\n" +
		"</mcp_servers>\n# unrelated\nLazy:\nunrelated"}}}
	tools := parseLazyMCP(instruction)
	if len(tools) != 1 || tools[0].server != "probe-server" || tools[0].tool != "echo" {
		t.Fatalf("enabled lazy tools: %+v", tools)
	}
	call, err := tools[0].call(json.RawMessage(`{"message":"value"}`))
	if err != nil {
		t.Fatal(err)
	}
	if call.Name != "call_mcp_tool" || string(call.Args) != `{"ServerName":"probe-server","ToolName":"echo","Arguments":{"message":"value"}}` {
		t.Fatalf("unexpected dispatch: %+v", call)
	}
	// A tool removed after discovery must never reach the native dispatcher.
	turn := localModel{call: &call}
	var request modelRequest
	if err := json.Unmarshal([]byte(`{"tools":[{"functionDeclarations":[{"name":"call_mcp_tool","parameters":{"type":"object"}}]}]}`), &request); err != nil {
		t.Fatal(err)
	}
	if turn.reply(request).FunctionCall != nil || turn.err == nil {
		t.Fatal("dispatched a tool that agy no longer lists")
	}
}
