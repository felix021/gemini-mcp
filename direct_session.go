package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

const directPromptPrefix = "gemini-mcp-tool-"

type directSession struct {
	ctx      context.Context
	cancel   context.CancelFunc
	endpoint *localEndpoint
	input    io.WriteCloser
	events   chan []byte
	done     chan struct{}

	initLine []byte
	// Read only after events is closed.
	readErr error
}

func (r *directRunner) startSession() (*directSession, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(r.ctx)
	endpoint := &localEndpoint{key: rand.Text()}
	server := &http.Server{Handler: endpoint, ReadHeaderTimeout: 5 * time.Second}
	flags := []string{"--input-format", "stream-json", "--output-format", "stream-json",
		"--settings", `{"modelProvider":"gemini"}`, "--model", r.model}
	if r.agent != "" {
		flags = append(flags, "--agent", r.agent)
	}
	env := []string{
		"GOOGLE_GEMINI_BASE_URL=http://" + listener.Addr().String(),
		"GEMINI_API_KEY=" + endpoint.key,
		"GOOGLE_API_KEY=" + endpoint.key,
		"AGY_ADC_AUTH=false",
	}
	cmd, err := r.agy.command(ctx, flags, env)
	if err != nil {
		cancel()
		_ = listener.Close()
		return nil, err
	}
	input, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		_ = listener.Close()
		return nil, err
	}
	output, writer := io.Pipe()
	stderr := boundedBuffer{limit: 8192}
	cmd.Stdout, cmd.Stderr = writer, &stderr
	if err := cmd.Start(); err != nil {
		cancel()
		_ = listener.Close()
		_ = input.Close()
		_ = output.Close()
		_ = writer.Close()
		return nil, err
	}

	s := &directSession{ctx: ctx, cancel: cancel, endpoint: endpoint, input: input,
		events: make(chan []byte, 16), done: make(chan struct{})}
	go func() { _ = server.Serve(listener) }()
	go s.read(output)
	go func() {
		defer close(s.done)
		err := cmd.Wait()
		if err != nil {
			err = fmt.Errorf("agy exited: %w: %s", err, strings.TrimSpace(stderr.String()))
		}
		_ = writer.CloseWithError(err)
		_ = server.Close()
	}()
	return s, nil
}

func (s *directSession) read(output *io.PipeReader) {
	defer output.Close()
	defer close(s.events)
	scanner := bufio.NewScanner(output)
	scanner.Buffer(make([]byte, 4096), outputLimit+1)
	for scanner.Scan() {
		select {
		case s.events <- bytes.Clone(scanner.Bytes()):
		case <-s.ctx.Done():
			return
		}
	}
	s.readErr = scanner.Err()
	if s.readErr != nil {
		s.cancel()
	}
}

func (r *directRunner) close() {
	r.mu.Lock()
	s := r.session
	r.session = nil
	r.closed = true
	r.mu.Unlock()
	if s == nil {
		return
	}
	_ = s.input.Close()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case <-s.done:
	case <-timer.C:
		s.cancel()
		<-s.done
	}
	s.cancel()
}

func (r *directRunner) currentSession(ctx context.Context) (*directSession, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, errors.New("direct Antigravity session is closed")
	}
	if r.session != nil && r.session.ctx.Err() != nil {
		select {
		case <-r.session.done:
			r.session = nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if r.session != nil {
		select {
		case <-r.session.done:
			r.session.cancel()
		default:
			return r.session, nil
		}
	}
	s, err := r.startSession()
	r.session = s
	return s, err
}

func (r *directRunner) run(ctx context.Context, call *nativeCall) (directOutcome, agyOutput, error) {
	if err := r.agy.acquire(ctx); err != nil {
		return directOutcome{}, agyOutput{}, err
	}
	defer r.agy.release()
	ctx, cancel := context.WithTimeout(ctx, r.agy.timeout)
	defer cancel()
	s, err := r.currentSession(ctx)
	if err != nil {
		return directOutcome{}, agyOutput{}, err
	}
	// If a turn is canceled before a terminal event, retire its stream. A
	// later request cannot accidentally consume this turn's remaining output.
	stop := context.AfterFunc(ctx, s.cancel)
	defer stop()
	turn := &localModel{marker: directPromptPrefix + rand.Text(), call: call}
	s.endpoint.turn.Store(turn)
	defer s.endpoint.turn.Store(nil)

	trace, runErr := s.exchange(ctx, turn.marker)
	if ctx.Err() != nil {
		s.cancel()
	}
	turn.mu.Lock()
	defer turn.mu.Unlock()
	outcome := directOutcome{tools: turn.tools, lazy: turn.lazy, result: turn.result}
	if runErr != nil {
		return outcome, trace, runErr
	}
	if turn.err != nil {
		return outcome, trace, turn.err
	}
	if !turn.seen {
		return outcome, trace, errors.New("agy did not send this turn to the local Gemini endpoint")
	}
	return outcome, trace, nil
}

func (s *directSession) exchange(ctx context.Context, marker string) (agyOutput, error) {
	if err := ctx.Err(); err != nil {
		return agyOutput{}, err
	}
	message := struct {
		Event   string            `json:"event"`
		Message map[string]string `json:"message"`
	}{Event: "user", Message: map[string]string{"content": marker}}
	if err := json.NewEncoder(s.input).Encode(message); err != nil {
		s.cancel()
		return agyOutput{}, fmt.Errorf("submit agy tool request: %w", err)
	}
	var data bytes.Buffer
	for {
		select {
		case <-ctx.Done():
			return agyOutput{}, fmt.Errorf("agy tool turn stopped: %w", ctx.Err())
		case line, ok := <-s.events:
			if !ok {
				s.cancel()
				if s.readErr != nil {
					return agyOutput{}, s.readErr
				}
				return agyOutput{}, errors.New("agy closed its stream before the tool turn finished")
			}
			if len(bytes.TrimSpace(line)) == 0 {
				continue
			}
			var event struct {
				Event string `json:"event"`
			}
			if err := json.Unmarshal(line, &event); err != nil {
				s.cancel()
				return agyOutput{}, fmt.Errorf("invalid agy stream event: %w", err)
			}
			if event.Event == "init" {
				s.initLine = line
				continue
			}
			if len(s.initLine)+data.Len()+len(line)+2 > outputLimit {
				s.cancel()
				return agyOutput{}, errors.New("agy tool output exceeded 8 MiB")
			}
			data.Write(line)
			data.WriteByte('\n')
			if event.Event == "result" {
				stream := make([]byte, 0, len(s.initLine)+1+data.Len())
				stream = append(stream, s.initLine...)
				stream = append(stream, '\n')
				stream = append(stream, data.Bytes()...)
				return parseStream(stream, true)
			}
		}
	}
}
