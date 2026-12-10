package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const outputLimit = 8 << 20

type agyRunner struct {
	binary    string
	workspace string
	timeout   time.Duration
	busy      chan struct{}
}

type catalog struct {
	Tools          []string `json:"tools"`
	PermissionMode string   `json:"permissionMode"`
}

type agyOutput struct {
	Catalog        catalog    `json:"catalog"`
	ConversationID string     `json:"conversationId,omitempty"`
	Status         string     `json:"status,omitempty"`
	Response       string     `json:"response,omitempty"`
	Calls          []toolCall `json:"calls"`
}

type toolCall struct {
	Name       string `json:"name"`
	StepIndex  int    `json:"stepIndex"`
	State      string `json:"state"`
	Parameters any    `json:"parameters,omitempty"`
	Output     any    `json:"output,omitempty"`
	Error      any    `json:"error,omitempty"`
}

type streamEvent struct {
	Event          string `json:"event"`
	ConversationID string `json:"conversation_id"`
	Init           *struct {
		Tools          []string `json:"tools"`
		PermissionMode string   `json:"permission_mode"`
	} `json:"init"`
	Step *struct {
		Type  string `json:"step_type"`
		Name  string `json:"tool_name"`
		Index int    `json:"step_index"`
		State string `json:"state"`
		Info  struct {
			Name       string `json:"name"`
			Parameters any    `json:"parameters"`
			Output     any    `json:"output"`
			Error      any    `json:"error"`
		} `json:"tool_info"`
	} `json:"step_update"`
	Result *struct {
		ConversationID string `json:"conversation_id"`
		Status         string `json:"status"`
		Response       string `json:"response"`
		Error          string `json:"error"`
	} `json:"result"`
}

func (r *agyRunner) acquire(ctx context.Context) error {
	if os.Getenv(childEnv) != "" {
		return errors.New("nested Antigravity calls are disabled to prevent MCP recursion")
	}
	select {
	case r.busy <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *agyRunner) release() {
	<-r.busy
}

func (r *agyRunner) command(ctx context.Context, args, env []string) (*exec.Cmd, error) {
	binary, err := exec.LookPath(r.binary)
	if err != nil {
		return nil, fmt.Errorf("locate agy: %w (set -agy to its absolute path)", err)
	}
	binary, err = filepath.Abs(binary)
	if err != nil {
		return nil, err
	}

	cmd := processCommand(ctx, binary, args...)
	cmd.Dir = r.workspace
	cmd.Env = append(append(cmd.Environ(), env...), childEnv+"=1")
	return cmd, nil
}

func processCommand(ctx context.Context, binary string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

func (r *agyRunner) execute(ctx context.Context, prompt string) (agyOutput, error) {
	if err := r.acquire(ctx); err != nil {
		return agyOutput{}, err
	}
	defer r.release()
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	args := []string{"--output-format", "stream-json"}
	if prompt == "" {
		args = append(args, "--input-format", "stream-json")
	} else {
		args = append(args, "--disable-slash-commands", "--print="+prompt)
	}
	cmd, err := r.command(ctx, args, nil)
	if err != nil {
		return agyOutput{}, err
	}

	stdout := boundedBuffer{limit: outputLimit}
	stderr := boundedBuffer{limit: 8192}
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := cmd.Run()

	result, parseErr := parseStream(stdout.Bytes(), prompt != "")
	if ctx.Err() != nil {
		return result, fmt.Errorf("agy stopped: %w", ctx.Err())
	}
	if stdout.truncated {
		return result, errors.New("agy output exceeded 8 MiB; split the task and inspect the workspace before retrying")
	}
	if runErr != nil {
		return result, fmt.Errorf("agy exited with %w: %s", runErr, strings.TrimSpace(stderr.String()))
	}
	return result, parseErr
}

func parseStream(data []byte, expectResult bool) (agyOutput, error) {
	out := agyOutput{Calls: []toolCall{}}
	positions := make(map[int]int)
	var resultError string
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 4096), outputLimit+1)
	for scanner.Scan() {
		if len(bytes.TrimSpace(scanner.Bytes())) == 0 {
			continue
		}
		var event streamEvent
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			return out, fmt.Errorf("invalid agy stream event: %w", err)
		}
		switch {
		case event.Event == "init" && event.Init != nil:
			out.Catalog = catalog{Tools: event.Init.Tools, PermissionMode: event.Init.PermissionMode}
			out.ConversationID = event.ConversationID
		case event.Event == "step_update" && event.Step != nil && event.Step.Type == "tool":
			step := event.Step
			position, exists := positions[step.Index]
			if !exists {
				position = len(out.Calls)
				positions[step.Index] = position
				out.Calls = append(out.Calls, toolCall{StepIndex: step.Index})
			}
			call := &out.Calls[position]
			call.State = step.State
			if name := step.Name; name != "" {
				call.Name = name
			} else if step.Info.Name != "" {
				call.Name = step.Info.Name
			}
			if step.Info.Parameters != nil {
				call.Parameters = step.Info.Parameters
			}
			if step.Info.Output != nil {
				call.Output = step.Info.Output
			}
			if step.Info.Error != nil {
				call.Error = step.Info.Error
			}
		case event.Event == "result" && event.Result != nil:
			out.Status, out.Response = event.Result.Status, event.Result.Response
			if event.Result.ConversationID != "" {
				out.ConversationID = event.Result.ConversationID
			}
			resultError = event.Result.Error
		}
	}
	if err := scanner.Err(); err != nil {
		return out, err
	}
	if expectResult && out.Status != "SUCCESS" {
		if out.Status == "" {
			return out, errors.New("agy exited without a terminal result")
		}
		return out, fmt.Errorf("agy returned %s: %s", out.Status, resultError)
	}
	if out.Catalog.Tools == nil {
		return out, errors.New("agy did not report a tool catalog")
	}
	return out, nil
}

type boundedBuffer struct {
	bytes.Buffer
	limit     int
	truncated bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	remaining := b.limit - b.Len()
	b.truncated = b.truncated || len(p) > remaining
	_, _ = b.Buffer.Write(p[:min(len(p), remaining)])
	return len(p), nil
}
