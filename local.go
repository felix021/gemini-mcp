package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	localFileLimit = 4 << 20
	localReadLimit = 64 << 10
)

type localWorkspace struct {
	root    *os.Root
	dir     string
	timeout time.Duration
	writeMu sync.Mutex
}

func openLocalWorkspace(dir string, timeout time.Duration) (*localWorkspace, error) {
	canonical, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(canonical)
	if err != nil {
		return nil, err
	}
	return &localWorkspace{root: root, dir: canonical, timeout: timeout}, nil
}

type localStatus struct {
	Backend   string `json:"backend"`
	Workspace string `json:"workspace"`
}

func (w *localWorkspace) server(allowCommand bool) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{Name: "gemini-mcp-local", Version: "0.5.1"}, nil)
	server.AddReceivingMiddleware(acceptLegacyLocalArguments)
	readOnly, localOnly := true, false
	query := &mcp.ToolAnnotations{ReadOnlyHint: readOnly, OpenWorldHint: &localOnly}
	addLocalTool(server, "workspace_status", "Get the direct local backend name and absolute workspace path.", query,
		func(context.Context, struct{}) (localStatus, error) {
			return localStatus{Backend: "local", Workspace: w.dir}, nil
		})
	addLocalTool(server, "read_file", "Read UTF-8 text by line range from a file in the workspace.", query, w.readFile)
	addLocalTool(server, "list_directory", "List entries in a directory in the workspace.", query, w.listDirectory)
	addLocalTool(server, "find_file", "Find workspace files by a filename glob.", query, w.findFile)
	addLocalTool(server, "search_directory", "Search matching lines in workspace files using a Go regular expression.", query, w.searchDirectory)
	addLocalTool(server, "write_file", "Create a UTF-8 text file in the workspace. Set overwrite to replace an existing file.", nil, w.writeFile)
	addLocalTool(server, "edit_file", "Replace an exact text match in a workspace file. A repeated target requires replaceAll.", nil, w.editFile)
	if allowCommand {
		addLocalTool(server, "run_command", "Run a shell command as the local user, starting in the workspace. Check exitCode and timedOut to determine whether the command passed.", nil, w.runCommand)
	}
	return server
}

// Normalize the original field names before the SDK validates the advertised schema.
func acceptLegacyLocalArguments(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
		call, ok := request.(*mcp.CallToolRequest)
		if !ok || call.Params == nil {
			return next(ctx, method, request)
		}
		var args map[string]json.RawMessage
		if json.Unmarshal(call.Params.Arguments, &args) != nil {
			return next(ctx, method, request)
		}
		changed := false
		for key, value := range args {
			name := key
			if key != "" && key[0] >= 'A' && key[0] <= 'Z' {
				name = strings.ToLower(key[:1]) + key[1:]
			}
			if call.Params.Name == "run_command" && name == "commandLine" {
				name = "command"
			}
			if name != key {
				if _, exists := args[name]; exists {
					return nil, fmt.Errorf("use only one spelling of %q", name)
				}
				delete(args, key)
				args[name] = value
				changed = true
			}
		}
		if changed {
			rewritten, err := json.Marshal(args)
			if err != nil {
				return nil, err
			}
			call.Params.Arguments = rewritten
		}
		return next(ctx, method, request)
	}
}

func addLocalTool[I, O any](server *mcp.Server, name, description string, annotations *mcp.ToolAnnotations, fn func(context.Context, I) (O, error)) {
	mcp.AddTool(server, &mcp.Tool{Name: name, Description: description, Annotations: annotations},
		func(ctx context.Context, _ *mcp.CallToolRequest, in I) (*mcp.CallToolResult, O, error) {
			out, err := fn(ctx, in)
			return nil, out, err
		})
}

func (w *localWorkspace) relative(path string) (string, error) {
	if filepath.IsAbs(path) {
		var err error
		path, err = filepath.Rel(w.dir, path)
		if err != nil {
			return "", err
		}
	}
	path = filepath.Clean(path)
	if !filepath.IsLocal(path) {
		return "", errors.New("path must be inside the workspace")
	}
	return path, nil
}

func (w *localWorkspace) readText(path string) ([]byte, error) {
	file, err := w.root.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("path is not a regular file")
	}
	body, err := io.ReadAll(io.LimitReader(file, localFileLimit+1))
	if err != nil {
		return nil, err
	}
	if len(body) > localFileLimit {
		return nil, errors.New("file exceeds 4 MiB")
	}
	if !utf8.Valid(body) || bytes.IndexByte(body, 0) != -1 {
		return nil, errors.New("file is not UTF-8 text")
	}
	return body, nil
}

type readFileInput struct {
	Path      string `json:"path" jsonschema:"Workspace-relative or absolute path to a text file."`
	StartLine int    `json:"startLine,omitempty" jsonschema:"First line to read (1-based). Defaults to line 1."`
	EndLine   int    `json:"endLine,omitempty" jsonschema:"Last line to read (inclusive). Omit to read through the end or response limit."`
}

type readFileOutput struct {
	Path      string `json:"path"`
	StartLine int    `json:"startLine"`
	EndLine   int    `json:"endLine"`
	Total     int    `json:"totalLines"`
	Content   string `json:"content"`
	Truncated bool   `json:"truncated"`
}

func (w *localWorkspace) readFile(_ context.Context, in readFileInput) (readFileOutput, error) {
	if in.StartLine < 0 || in.EndLine < 0 || in.EndLine != 0 && in.EndLine < in.StartLine {
		return readFileOutput{}, errors.New("invalid line range")
	}
	path, err := w.relative(in.Path)
	if err != nil {
		return readFileOutput{}, err
	}
	data, err := w.readText(path)
	if err != nil {
		return readFileOutput{}, err
	}
	lines := textLines(data)
	if len(lines) == 0 {
		return readFileOutput{Path: path}, nil
	}
	start := max(1, in.StartLine)
	if start > len(lines) {
		return readFileOutput{}, fmt.Errorf("start line %d is past the end of the file (%d lines)", start, len(lines))
	}
	end := len(lines)
	if in.EndLine > 0 {
		end = min(end, in.EndLine)
	}
	stop := min(end, start+799)
	selected := lines[start-1 : stop]
	var result strings.Builder
	for i, line := range selected {
		if i > 0 && result.Len()+len(line)+1 > localReadLimit {
			stop = start + i - 1
			break
		}
		if i == 0 && len(line) > localReadLimit {
			return readFileOutput{}, fmt.Errorf("line %d exceeds the 64 KiB response limit", start)
		}
		if i > 0 {
			result.WriteByte('\n')
		}
		result.Write(line)
	}
	return readFileOutput{Path: path, StartLine: start, EndLine: stop, Total: len(lines),
		Content: result.String(), Truncated: stop < end}, nil
}

func textLines(data []byte) [][]byte {
	if len(data) == 0 {
		return nil
	}
	return bytes.Split(bytes.TrimSuffix(data, []byte("\n")), []byte("\n"))
}

type writeFileInput struct {
	Path      string `json:"path" jsonschema:"Workspace-relative or absolute path."`
	Content   string `json:"content" jsonschema:"Complete UTF-8 file contents."`
	Overwrite bool   `json:"overwrite,omitempty" jsonschema:"Replace an existing regular file."`
}

type editFileInput struct {
	Path        string `json:"path" jsonschema:"Workspace-relative or absolute path."`
	Target      string `json:"target" jsonschema:"Exact existing text, including whitespace."`
	Replacement string `json:"replacement" jsonschema:"New text. An empty value deletes the target."`
	ReplaceAll  bool   `json:"replaceAll,omitempty" jsonschema:"Replace every occurrence of target."`
}

type mutationOutput struct {
	Path         string `json:"path"`
	Bytes        int    `json:"bytes"`
	Replacements int    `json:"replacements,omitempty"`
}

func (w *localWorkspace) writeFile(_ context.Context, in writeFileInput) (mutationOutput, error) {
	path, err := w.relative(in.Path)
	if err != nil {
		return mutationOutput{}, err
	}
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	if err := w.replaceFile(path, []byte(in.Content), in.Overwrite); err != nil {
		return mutationOutput{}, err
	}
	return mutationOutput{Path: path, Bytes: len(in.Content)}, nil
}

func (w *localWorkspace) editFile(_ context.Context, in editFileInput) (mutationOutput, error) {
	if in.Target == "" {
		return mutationOutput{}, errors.New("target must not be empty")
	}
	path, err := w.relative(in.Path)
	if err != nil {
		return mutationOutput{}, err
	}
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	data, err := w.readText(path)
	if err != nil {
		return mutationOutput{}, err
	}
	target := []byte(in.Target)
	count := bytes.Count(data, target)
	if count == 0 || count > 1 && !in.ReplaceAll {
		return mutationOutput{}, fmt.Errorf("found %d matches for target", count)
	}
	if len(data)+count*(len(in.Replacement)-len(target)) > localFileLimit {
		return mutationOutput{}, errors.New("edited file would exceed 4 MiB")
	}
	edited := bytes.ReplaceAll(data, target, []byte(in.Replacement))
	if err := w.replaceFile(path, edited, true); err != nil {
		return mutationOutput{}, err
	}
	return mutationOutput{Path: path, Bytes: len(edited), Replacements: count}, nil
}

func (w *localWorkspace) replaceFile(path string, data []byte, overwrite bool) error {
	if len(data) > localFileLimit {
		return errors.New("file exceeds 4 MiB")
	}
	info, err := w.root.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	exists := err == nil
	if exists && (!overwrite || !info.Mode().IsRegular()) {
		return errors.New("destination exists; overwrite only applies to regular files")
	}
	dir := filepath.Dir(path)
	if err := w.root.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	name := filepath.Join(dir, ".gemini-mcp-"+rand.Text())
	file, err := w.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	defer w.root.Remove(name)
	defer file.Close()
	if exists {
		if err := file.Chmod(info.Mode().Perm()); err != nil {
			return err
		}
	}
	if _, err := file.Write(data); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if exists {
		return w.root.Rename(name, path)
	}
	return w.root.Link(name, path)
}

type commandInput struct {
	CommandLine      string `json:"command" jsonschema:"Shell command to execute."`
	WorkingDirectory string `json:"workingDirectory,omitempty" jsonschema:"Working directory inside the workspace. Defaults to the workspace."`
}

type commandOutput struct {
	ExitCode  int    `json:"exitCode"`
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	Truncated bool   `json:"truncated"`
	TimedOut  bool   `json:"timedOut"`
}

func (w *localWorkspace) runCommand(ctx context.Context, in commandInput) (commandOutput, error) {
	if strings.TrimSpace(in.CommandLine) == "" {
		return commandOutput{}, errors.New("command must not be empty")
	}
	path, err := w.relative(in.WorkingDirectory)
	if err != nil {
		return commandOutput{}, err
	}
	dir, err := filepath.EvalSymlinks(filepath.Join(w.dir, path))
	if err != nil {
		return commandOutput{}, err
	}
	if _, err := w.relative(dir); err != nil {
		return commandOutput{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, w.timeout)
	defer cancel()
	cmd := processCommand(ctx, "/bin/sh", "-c", in.CommandLine)
	cmd.Dir = dir
	stdout, stderr := boundedBuffer{limit: 128 << 10}, boundedBuffer{limit: 128 << 10}
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err = cmd.Run()
	out := commandOutput{Stdout: stdout.String(), Stderr: stderr.String(),
		Truncated: stdout.truncated || stderr.truncated, TimedOut: errors.Is(ctx.Err(), context.DeadlineExceeded)}
	if err == nil {
		return out, nil
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return out, err
	}
	// A launched command's exit status and output are the result, including on failure.
	out.ExitCode = exit.ExitCode()
	return out, nil
}
