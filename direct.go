package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type directRunner struct {
	agy   *agyRunner
	model string
	agent string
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
}

type nativeResult struct {
	Name     string            `json:"name"`
	Response json.RawMessage   `json:"response"`
	Parts    []json.RawMessage `json:"parts,omitempty"`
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
	Tools []struct {
		Declarations []nativeTool `json:"functionDeclarations"`
	} `json:"tools"`
	Contents []modelContent `json:"contents"`
}

// agy sends the tools it can execute to a Gemini-compatible model endpoint.
// Each endpoint below has one fixed reply: stop, or dispatch exactly one call
// supplied by the MCP client. No general-purpose model runs inside the bridge.
type localModel struct {
	key  string
	call *nativeCall

	mu     sync.Mutex
	seen   bool
	sent   bool
	tools  []nativeTool
	result *nativeResult
	err    error
}

var nativeName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,123}$`)

func (r directRunner) register(ctx context.Context, server *mcp.Server) error {
	probe, _, err := r.run(ctx, nil)
	if err != nil {
		return err
	}
	names := make(map[string]bool)
	for _, tool := range probe.tools {
		if !nativeName.MatchString(tool.Name) || names[tool.Name] {
			continue
		}
		var schema jsonschema.Schema
		if err := json.Unmarshal(tool.inputSchema(), &schema); err != nil || schema.Type != "object" {
			continue
		}
		resolved, err := schema.Resolve(nil)
		if err != nil {
			continue
		}
		names[tool.Name] = true
		server.AddTool(&mcp.Tool{
			Name: "agy_" + tool.Name, Description: tool.Description,
			InputSchema: tool.inputSchema(),
		}, func(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			args := request.Params.Arguments
			if len(args) == 0 {
				args = json.RawMessage(`{}`)
			}
			if err := validateArgs(resolved, args); err != nil {
				return toolError(fmt.Errorf("invalid arguments for %s: %w", tool.Name, err)), nil
			}
			args, err := workspaceArgs(r.agy.workspace, tool.Name, args)
			if err != nil {
				return toolError(err), nil
			}
			return r.invoke(ctx, nativeCall{Name: tool.Name, Args: args}), nil
		})
	}
	if len(names) == 0 {
		return errors.New("agy provided no compatible tool schemas")
	}
	return nil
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

func (r directRunner) invoke(ctx context.Context, call nativeCall) *mcp.CallToolResult {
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
	data, err := json.Marshal(model.result)
	if err != nil {
		return toolError(err)
	}
	return &mcp.CallToolResult{
		StructuredContent: model.result,
		Content:           []mcp.Content{&mcp.TextContent{Text: string(data)}},
	}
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
	result *nativeResult
}

func (r directRunner) run(ctx context.Context, call *nativeCall) (directOutcome, agyOutput, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return directOutcome{}, agyOutput{}, err
	}
	model := &localModel{key: rand.Text(), call: call}
	server := &http.Server{Handler: model, ReadHeaderTimeout: 5 * time.Second}
	exited := make(chan error, 1)
	go func() { exited <- server.Serve(listener) }()

	flags := []string{"--settings", `{"modelProvider":"gemini"}`, "--model", r.model}
	if r.agent != "" {
		flags = append(flags, "--agent", r.agent)
	}
	env := []string{
		"GOOGLE_GEMINI_BASE_URL=http://" + listener.Addr().String(),
		"GEMINI_API_KEY=" + model.key,
		"GOOGLE_API_KEY=" + model.key,
		"AGY_ADC_AUTH=false",
	}
	trace, runErr := r.agy.executeConfigured(ctx, "gemini-mcp local tool request", flags, env)
	_ = server.Close()
	if serveErr := <-exited; !errors.Is(serveErr, http.ErrServerClosed) && runErr == nil {
		runErr = serveErr
	}
	model.mu.Lock()
	defer model.mu.Unlock()
	outcome := directOutcome{tools: model.tools, result: model.result}
	if model.err != nil {
		return outcome, trace, model.err
	}
	if runErr != nil {
		if outcome.result != nil {
			return outcome, trace, fmt.Errorf("agy returned a tool result but the session failed: %w", runErr)
		}
		return outcome, trace, runErr
	}
	if !model.seen {
		return outcome, trace, errors.New("agy did not reach the local Gemini endpoint")
	}
	return outcome, trace, nil
}

func (m *localModel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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
	part := m.reply(request)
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
