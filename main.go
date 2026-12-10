package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const childEnv = "GEMINI_MCP_AGY_CHILD"

type runInput struct {
	Prompt string `json:"prompt" jsonschema:"Development task for Antigravity to perform in the configured workspace."`
}

type statusOutput struct {
	Version   string `json:"agyVersion"`
	Workspace string `json:"workspace"`
}

func main() {
	if err := serve(); err != nil {
		log.Fatal(err)
	}
}

func serve() error {
	workspace := flag.String("workspace", "", "Workspace directory (required)")
	backend := flag.String("backend", "agy", "Tool backend: local or agy")
	allowCommand := flag.Bool("allow-command", false, "Expose host shell commands in the local backend")
	binary := flag.String("agy", "agy", "Path to the official Antigravity CLI")
	timeout := flag.Duration("timeout", 3*time.Minute, "Maximum time for a task or command")
	directModel := flag.String("direct-model", "Gemini 3.6 Flash (Low)", "agy model label for the local tool endpoint (empty disables direct tools)")
	directAgent := flag.String("direct-agent", "", "Optional agy custom agent to use for direct tool discovery and calls")
	var extraAgents []string
	flag.Func("extra-direct-agent", "Discover additional tools from this agy custom agent (repeatable)", func(name string) error {
		if strings.TrimSpace(name) == "" {
			return errors.New("an extra agent name is required")
		}
		extraAgents = append(extraAgents, name)
		return nil
	})
	flag.Parse()
	if flag.NArg() != 0 || *workspace == "" || *timeout <= 0 {
		return errors.New("specify -workspace and a positive -timeout (see -help)")
	}

	dir, err := filepath.Abs(*workspace)
	if err != nil {
		return err
	}
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("workspace must be a directory: %s", dir)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	switch *backend {
	case "local":
		local, err := openLocalWorkspace(dir, *timeout)
		if err != nil {
			return err
		}
		defer local.root.Close()
		return local.server(*allowCommand).Run(ctx, &mcp.StdioTransport{})
	case "agy":
		if *allowCommand {
			return errors.New("-allow-command only applies to -backend local")
		}
	default:
		return fmt.Errorf("unknown backend %q (use local or agy)", *backend)
	}
	runner := &agyRunner{
		binary: *binary, workspace: dir, timeout: *timeout, busy: make(chan struct{}, 1),
	}
	server := newServer(runner)
	if *directModel != "" && os.Getenv(childEnv) == "" {
		registered := make(map[string]bool)
		seenAgents := make(map[string]bool)
		for _, agent := range append([]string{*directAgent}, extraAgents...) {
			if seenAgents[agent] {
				continue
			}
			seenAgents[agent] = true
			direct := &directRunner{agy: runner, model: *directModel, agent: agent, ctx: ctx}
			discovery, cancel := context.WithTimeout(ctx, 10*time.Second)
			count, err := direct.register(discovery, server, registered)
			cancel()
			if err != nil {
				log.Printf("direct Antigravity tools unavailable for agent %q: %v", agent, err)
			}
			if count == 0 {
				direct.close()
				continue
			}
			defer direct.close()
		}
	}
	return server.Run(ctx, &mcp.StdioTransport{})
}

func newServer(runner *agyRunner) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{Name: "gemini-mcp", Version: "0.4.0"}, nil)
	mcp.AddTool(server, &mcp.Tool{
		Name: "antigravity_status", Description: "Check the local agy version and configured workspace. Does not start a model turn.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, statusOutput, error) {
		binary, err := exec.LookPath(runner.binary)
		if err != nil {
			return nil, statusOutput{}, fmt.Errorf("locate agy: %w (set -agy to its absolute path)", err)
		}
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		version, err := exec.CommandContext(ctx, binary, "--version").Output()
		if err != nil {
			return nil, statusOutput{}, fmt.Errorf("agy --version: %w", err)
		}
		return nil, statusOutput{Version: strings.TrimSpace(string(version)), Workspace: runner.workspace}, nil
	})
	mcp.AddTool(server, &mcp.Tool{
		Name: "antigravity_tools", Description: "List the tool names reported by the local Antigravity CLI at session startup. Does not submit a model prompt.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, catalog, error) {
		result, err := runner.execute(ctx, "")
		return nil, result.Catalog, err
	})
	mcp.AddTool(server, &mcp.Tool{
		Name: "antigravity_run", Description: "Delegate a local development task to the Antigravity agent. It can read, edit and test the configured workspace under the CLI's permissions. Returns the agent response and tool calls observed in the CLI log.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input runInput) (*mcp.CallToolResult, agyOutput, error) {
		if strings.TrimSpace(input.Prompt) == "" {
			return nil, agyOutput{}, errors.New("prompt must not be empty")
		}
		if len(input.Prompt) > 32<<10 {
			return nil, agyOutput{}, errors.New("prompt exceeds 32 KiB")
		}
		result, err := runner.execute(ctx, input.Prompt)
		// Preserve observed tool calls on a failed or interrupted run. Some may
		// already have made changes before agy stopped.
		if err != nil {
			return &mcp.CallToolResult{
				IsError: true, StructuredContent: result,
				Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}},
			}, agyOutput{}, nil
		}
		return nil, result, nil
	})
	return server
}
