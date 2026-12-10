package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

type lazyMCPTool struct {
	server string
	tool   string
}

func (t lazyMCPTool) name() string {
	return "agy_mcp_" + t.server + "." + t.tool
}

func (t lazyMCPTool) call(args json.RawMessage) (nativeCall, error) {
	payload, err := json.Marshal(struct {
		Server string          `json:"ServerName"`
		Tool   string          `json:"ToolName"`
		Args   json.RawMessage `json:"Arguments"`
	}{Server: t.server, Tool: t.tool, Args: args})
	return nativeCall{Name: "call_mcp_tool", Args: payload, lazy: &t}, err
}

var mcpPathName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)

// The CLI describes the tools enabled for this particular agent in its
// <mcp_servers> section. Its on-disk cache can also contain disabled tools.
func parseLazyMCP(instruction modelContent) []lazyMCPTool {
	var tools []lazyMCPTool
	for _, part := range instruction.Parts {
		_, section, ok := strings.Cut(part.Text, "<mcp_servers>")
		if !ok {
			continue
		}
		section, _, ok = strings.Cut(section, "</mcp_servers>")
		if !ok {
			continue
		}
		var server string
		var lazy, fenced bool
		for _, line := range strings.Split(section, "\n") {
			line = strings.TrimSpace(line)
			switch {
			case strings.HasPrefix(line, "```"):
				fenced = !fenced
			case fenced:
			case strings.HasPrefix(line, "# "):
				server = strings.TrimSpace(strings.TrimPrefix(line, "# "))
				lazy = false
			case line == "Lazy:":
				lazy = true
			case line == "Eager:":
				lazy = false
			case lazy && mcpPathName.MatchString(server) && mcpPathName.MatchString(line):
				tools = append(tools, lazyMCPTool{server: server, tool: line})
			}
		}
		break
	}
	return tools
}

type lazyMCPProxy struct {
	target lazyMCPTool
	schema nativeTool
}

func loadLazyMCP(tools []lazyMCPTool) []lazyMCPProxy {
	home, err := os.UserHomeDir()
	if err != nil || len(tools) == 0 {
		return nil
	}
	cache, err := os.OpenRoot(filepath.Join(home, ".gemini", "antigravity-cli", "mcp"))
	if err != nil {
		return nil
	}
	defer cache.Close()

	var proxies []lazyMCPProxy
	for _, tool := range tools {
		file, err := cache.Open(filepath.Join(tool.server, tool.tool+".json"))
		if err != nil {
			continue
		}
		var schema nativeTool
		err = json.NewDecoder(io.LimitReader(file, 2<<20)).Decode(&schema)
		_ = file.Close()
		if err == nil && schema.Name == tool.tool && (len(schema.JSONSchema) != 0 || len(schema.Parameters) != 0) {
			proxies = append(proxies, lazyMCPProxy{target: tool, schema: schema})
		}
	}
	return proxies
}
