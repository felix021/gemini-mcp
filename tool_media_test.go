package main

import (
	"encoding/json"
	"path/filepath"
	"testing"
)

func TestOffloadedImagePathBelongsToCompletedToolCall(t *testing.T) {
	const brain = "/test/brain"
	const session = "01234567-89ab-cdef-0123-456789abcdef"
	trace := agyOutput{ConversationID: session, Calls: []toolCall{
		{Name: "call_mcp_tool", StepIndex: 4, State: "DONE"},
		{Name: "read_file", StepIndex: 7, State: "DONE"},
		{Name: "call_mcp_tool", StepIndex: 9, State: "ERROR"},
	}}
	mediaDir := filepath.Join(brain, session, ".system_generated", "steps")
	realPath := filepath.Join(mediaDir, "4", "media_0.png")
	for _, sample := range []struct{ uri, want string }{
		{"file://" + realPath, realPath},
		{"file://" + filepath.Join(mediaDir, "7", "media_0.png"), ""},
		{"file://" + filepath.Join(mediaDir, "9", "media_0.png"), ""},
		{"file://" + filepath.Join(mediaDir, "4", "private.png"), ""},
		{"file://example.org" + realPath, ""},
		{"file://" + realPath + "?not-an-artifact=true", ""},
	} {
		raw, err := json.Marshal(map[string]string{"output": "Screenshot\n[Resource offloaded to " + sample.uri + "]"})
		if err != nil {
			t.Fatal(err)
		}
		if got := offloadedImagePath(brain, "call_mcp_tool", trace, raw); got != sample.want {
			t.Errorf("%s: got %q, want %q", sample.uri, got, sample.want)
		}
	}
}
