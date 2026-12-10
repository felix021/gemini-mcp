package main

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

var (
	offloadedFile  = regexp.MustCompile(`\[Resource offloaded to (file://[^\]\r\n]+)\]`)
	imageArtifact  = regexp.MustCompile(`^media_[0-9]+\.(png|jpe?g|webp|gif)$`)
	conversationID = regexp.MustCompile(`^[a-f0-9-]{36}$`)
)

// agy attaches small images inline and sometimes only returns an artifact URI.
// Retrieve only a media file offloaded by this exact call, through agy's own
// read tool and permission checks. Keep the original link if it cannot be read.
func (r *directRunner) readOffloadedImage(ctx context.Context, tool string, trace agyOutput, response json.RawMessage) []json.RawMessage {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	brain := filepath.Join(home, ".gemini", "antigravity-cli", "brain")
	path := offloadedImagePath(brain, tool, trace, response)
	if path == "" {
		return nil
	}
	args, err := json.Marshal(map[string]string{"Path": path})
	if err != nil {
		return nil
	}
	read, readTrace, err := r.run(ctx, &nativeCall{Name: "read_file", Args: args})
	if err != nil || read.result == nil || readTrace.ConversationID != trace.ConversationID || nativeFailure(readTrace, "read_file") != nil {
		return nil
	}
	return read.result.Parts
}

func offloadedImagePath(brain, tool string, trace agyOutput, response json.RawMessage) string {
	if !conversationID.MatchString(trace.ConversationID) {
		return ""
	}
	var payload struct {
		Output string `json:"output"`
	}
	if json.Unmarshal(response, &payload) != nil {
		return ""
	}
	for _, match := range offloadedFile.FindAllStringSubmatch(payload.Output, -1) {
		ref, err := url.Parse(strings.TrimSpace(match[1]))
		if err != nil || ref.Scheme != "file" || ref.Host != "" ||
			ref.RawQuery != "" || ref.Fragment != "" || !imageArtifact.MatchString(filepath.Base(ref.Path)) {
			continue
		}
		for _, call := range trace.Calls {
			if call.Name == tool && call.State == "DONE" &&
				filepath.Dir(ref.Path) == filepath.Join(brain, trace.ConversationID, ".system_generated", "steps", strconv.Itoa(call.StepIndex)) {
				return ref.Path
			}
		}
	}
	return ""
}
