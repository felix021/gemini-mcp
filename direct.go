package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type directRunner struct {
	agy   *agyRunner
	model string
	agent string
	ctx   context.Context

	mu      sync.Mutex
	session *directSession
	closed  bool
}

type nativeTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	JSONSchema  json.RawMessage `json:"parametersJsonSchema"`
	Parameters  json.RawMessage `json:"parameters"`
}

func (t nativeTool) inputSchema() json.RawMessage {
	if len(t.JSONSchema) > 0 {
		return t.JSONSchema
	}
	if len(t.Parameters) > 0 {
		return t.Parameters
	}
	return json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)
}

type nativeCall struct {
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
	lazy *lazyMCPTool
}

type nativeResult struct {
	Name           string            `json:"name"`
	Response       json.RawMessage   `json:"response"`
	Parts          []json.RawMessage `json:"parts,omitempty"`
	ConversationID string            `json:"conversationId,omitempty"`
}

type modelPart struct {
	Text             string        `json:"text,omitempty"`
	FunctionCall     *nativeCall   `json:"functionCall,omitempty"`
	FunctionResponse *nativeResult `json:"functionResponse,omitempty"`
}

type modelContent struct {
	Role  string      `json:"role"`
	Parts []modelPart `json:"parts"`
}

type modelCandidate struct {
	Content      modelContent `json:"content"`
	FinishReason string       `json:"finishReason"`
}

type modelRequest struct {
	SystemInstruction modelContent `json:"systemInstruction"`
	Tools             []struct {
		Declarations []nativeTool `json:"functionDeclarations"`
	} `json:"tools"`
	Contents []modelContent `json:"contents"`
}

// agy sends the tools it can execute to a Gemini-compatible model endpoint.
// Each turn dispatches at most one call supplied by the MCP client.
// No general-purpose model runs inside the bridge.
type localModel struct {
	marker string
	call   *nativeCall

	mu     sync.Mutex
	seen   bool
	sent   bool
	tools  []nativeTool
	lazy   []lazyMCPTool
	result *nativeResult
	err    error
}

var nativeName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,127}$`)

func (r *directRunner) register(ctx context.Context, server *mcp.Server, names map[string]bool) (int, error) {
	probe, _, err := r.run(ctx, nil)
	if err != nil {
		return 0, err
	}
	startCount := len(names)
	publish := func(name string, tool nativeTool, lazy *lazyMCPTool) {
		if !nativeName.MatchString(name) || names[name] {
			return
		}
		var schema jsonschema.Schema
		if err := json.Unmarshal(tool.inputSchema(), &schema); err != nil || schema.Type != "object" {
			return
		}
		resolved, err := schema.Resolve(nil)
		if err != nil {
			return
		}
		names[name] = true
		server.AddTool(&mcp.Tool{
			Name: name, Description: tool.Description, InputSchema: tool.inputSchema(),
		}, func(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			args := request.Params.Arguments
			if len(args) == 0 {
				args = json.RawMessage(`{}`)
			}
			if err := validateArgs(resolved, args); err != nil {
				return toolError(fmt.Errorf("invalid arguments for %s: %w", name, err)), nil
			}
			if lazy != nil {
				call, err := lazy.call(args)
				if err != nil {
					return toolError(err), nil
				}
				return r.invoke(ctx, call), nil
			}
			args, err := workspaceArgs(r.agy.workspace, tool.Name, args)
			if err != nil {
				return toolError(err), nil
			}
			return r.invoke(ctx, nativeCall{Name: tool.Name, Args: args}), nil
		})
	}
	for _, tool := range probe.tools {
		publish("agy_"+tool.Name, tool, nil)
	}
	if slices.ContainsFunc(probe.tools, func(tool nativeTool) bool { return tool.Name == "call_mcp_tool" }) {
		for _, proxy := range loadLazyMCP(probe.lazy) {
			publish(proxy.target.name(), proxy.schema, &proxy.target)
		}
	}
	if len(probe.tools) == 0 {
		return 0, errors.New("agy provided no tool schemas")
	}
	return len(names) - startCount, nil
}

func validateArgs(schema *jsonschema.Resolved, args json.RawMessage) error {
	var object map[string]any
	if err := json.Unmarshal(args, &object); err != nil {
		return err
	}
	if object == nil {
		return errors.New("expected an object")
	}
	return schema.Validate(object)
}

func workspaceArgs(dir, tool string, args json.RawMessage) (json.RawMessage, error) {
	switch tool {
	case "read_file", "write_file", "edit_file":
	default:
		return args, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(args, &fields); err != nil {
		return nil, err
	}
	var path string
	if err := json.Unmarshal(fields["Path"], &path); err != nil || path == "" || filepath.IsAbs(path) {
		return args, nil
	}
	absolute, err := json.Marshal(filepath.Join(dir, path))
	if err != nil {
		return nil, err
	}
	fields["Path"] = absolute
	return json.Marshal(fields)
}

func (r *directRunner) invoke(ctx context.Context, call nativeCall) *mcp.CallToolResult {
	model, trace, err := r.run(ctx, &call)
	if failure := nativeFailure(trace, call.Name); failure != nil {
		return toolError(failure)
	}
	if err != nil {
		return toolError(err)
	}
	if model.result == nil {
		return toolError(fmt.Errorf("agy did not return a result for %s (conversation: %s)", call.Name, trace.ConversationID))
	}
	result := *model.result
	result.ConversationID = trace.ConversationID
	if len(result.Parts) == 0 && call.Name != "read_file" {
		result.Parts = r.readOffloadedImage(ctx, call.Name, trace, result.Response)
	}
	content, err := result.content()
	if err != nil {
		return toolError(err)
	}
	return &mcp.CallToolResult{StructuredContent: &result, Content: content}
}

func (r nativeResult) content() ([]mcp.Content, error) {
	content := make([]mcp.Content, 1, 1+len(r.Parts))
	parts := r.Parts
	// Preserve the full result in StructuredContent. Avoid repeating the
	// binary data in the text block when there is a typed MCP content block.
	r.Parts = nil
	for _, part := range parts {
		var media struct {
			Inline struct {
				MIMEType string `json:"mimeType"`
				Data     []byte `json:"data"`
			} `json:"inlineData"`
		}
		if err := json.Unmarshal(part, &media); err != nil || len(media.Inline.Data) == 0 {
			r.Parts = append(r.Parts, part)
			continue
		}
		switch {
		case strings.HasPrefix(media.Inline.MIMEType, "image/"):
			content = append(content, &mcp.ImageContent{MIMEType: media.Inline.MIMEType, Data: media.Inline.Data})
		case strings.HasPrefix(media.Inline.MIMEType, "audio/"):
			content = append(content, &mcp.AudioContent{MIMEType: media.Inline.MIMEType, Data: media.Inline.Data})
		default:
			r.Parts = append(r.Parts, part)
		}
	}
	data, err := json.Marshal(&r)
	if err != nil {
		return nil, err
	}
	content[0] = &mcp.TextContent{Text: string(data)}
	return content, nil
}

func nativeFailure(trace agyOutput, name string) error {
	for _, call := range trace.Calls {
		if call.Name != name || (call.State != "ERROR" && call.Error == nil) {
			continue
		}
		if problem, ok := call.Error.(map[string]any); ok {
			if message, ok := problem["message"].(string); ok && message != "" {
				return fmt.Errorf("agy %s: %s", name, message)
			}
		}
		return fmt.Errorf("agy %s failed (conversation: %s)", name, trace.ConversationID)
	}
	return nil
}

func toolError(err error) *mcp.CallToolResult {
	result := &mcp.CallToolResult{}
	result.SetError(err)
	return result
}

type directOutcome struct {
	tools  []nativeTool
	lazy   []lazyMCPTool
	result *nativeResult
}

type localEndpoint struct {
	key  string
	turn atomic.Pointer[localModel]
}

func (m *localEndpoint) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key := r.Header.Get("x-goog-api-key")
	if key == "" {
		key = r.URL.Query().Get("key")
	}
	if subtle.ConstantTimeCompare([]byte(key), []byte(m.key)) != 1 {
		http.Error(w, "invalid local model key", http.StatusUnauthorized)
		return
	}
	stream := strings.HasSuffix(r.URL.Path, ":streamGenerateContent")
	if r.Method != http.MethodPost || !stream && !strings.HasSuffix(r.URL.Path, ":generateContent") {
		http.NotFound(w, r)
		return
	}
	var request modelRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<20))
	if err := decoder.Decode(&request); err != nil {
		http.Error(w, "invalid model request", http.StatusBadRequest)
		return
	}
	part := modelPart{Text: "Local tool request finished."}
	if turn := m.turn.Load(); turn != nil && turn.owns(request) {
		part = turn.reply(request)
	}
	response := struct {
		Candidates []modelCandidate `json:"candidates"`
	}{Candidates: []modelCandidate{{
		Content: modelContent{Role: "model", Parts: []modelPart{part}}, FinishReason: "STOP",
	}}}
	if stream {
		w.Header().Set("Content-Type", "text/event-stream")
		data, err := json.Marshal(response)
		if err == nil {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response)
}

func (m *localModel) owns(request modelRequest) bool {
	for i := len(request.Contents) - 1; i >= 0; i-- {
		content := request.Contents[i]
		if content.Role != "user" {
			continue
		}
		for _, part := range content.Parts {
			if strings.Contains(part.Text, directPromptPrefix) {
				return strings.Contains(part.Text, m.marker)
			}
		}
	}
	return false
}

func (m *localModel) reply(request modelRequest) modelPart {
	m.mu.Lock()
	defer m.mu.Unlock()
	stop := modelPart{Text: "Local tool request finished."}
	if m.seen {
		if m.sent && m.result == nil && len(request.Contents) > 0 {
			for _, part := range request.Contents[len(request.Contents)-1].Parts {
				if result := part.FunctionResponse; result != nil && result.Name == m.call.Name {
					m.result = result
					break
				}
			}
		}
		return stop
	}
	m.seen = true
	for _, group := range request.Tools {
		m.tools = append(m.tools, group.Declarations...)
	}
	if m.call == nil {
		m.lazy = parseLazyMCP(request.SystemInstruction)
		return stop
	}
	if m.call.lazy != nil && !slices.Contains(parseLazyMCP(request.SystemInstruction), *m.call.lazy) {
		m.err = fmt.Errorf("agy no longer lists %s as a lazy-loaded tool", m.call.lazy.name())
		return stop
	}
	for _, tool := range m.tools {
		if tool.Name != m.call.Name {
			continue
		}
		var schema jsonschema.Schema
		if err := json.Unmarshal(tool.inputSchema(), &schema); err != nil {
			m.err = err
			return stop
		}
		resolved, err := schema.Resolve(nil)
		if err == nil {
			err = validateArgs(resolved, m.call.Args)
		}
		if err != nil {
			m.err = fmt.Errorf("%s arguments rejected by the current agy schema: %w", tool.Name, err)
			return stop
		}
		m.sent = true
		return modelPart{FunctionCall: m.call}
	}
	m.err = fmt.Errorf("agy no longer advertises %s in this session", m.call.Name)
	return stop
}
