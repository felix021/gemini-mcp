# gemini-mcp

通过本地 MCP 把开发任务交给 Google Antigravity CLI（`agy`）。客户端提交任务后，`agy` 在指定目录里运行，并返回回答和 CLI 实际记录的工具调用。

## 安装

需要 Go 1.25+、已登录的 [Antigravity CLI](https://antigravity.google/docs/cli/getting-started/) 和支持 stdio MCP 的客户端。已在 macOS 上验证。

```sh
go install github.com/felix021/gemini-mcp@latest
```

### Gemini Mac

打开 **Customize → Connectors → Custom → Local MCP**，填入名称、描述和启动命令。将命令里的三个路径换成自己的绝对路径。

```sh
/path/to/gemini-mcp -workspace /path/to/project -agy /path/to/agy
```

Gemini Mac 默认只让本地 MCP 访问已连接的文件夹。如果连接器无法启动，先确认工作目录以及 CLI 所需的本地配置和登录状态能被读取。连接器也有 **Allow full file access** 选项，由用户在设置时决定是否启用。连接后，切到 **Task**，输入 `@Computer use` 并要求使用 `gemini-mcp` 调用 `antigravity_status`。如果 Gemini 显示工具确认卡片，在卡片上点 **Allow** 后才会执行。

### Gemini CLI 和其他 stdio 客户端

在客户端的 MCP 配置中添加以下条目，并替换三个绝对路径。

```json
{
  "mcpServers": {
    "gemini-mcp": {
      "command": "/path/to/gemini-mcp",
      "args": ["-workspace", "/path/to/project", "-agy", "/path/to/agy"]
    }
  }
}
```

Gemini CLI 也可用 [`gemini mcp add`](https://google-gemini.github.io/gemini-cli/docs/tools/mcp-server.html) 注册。Antigravity 可以用 [`agy mcp add`](https://antigravity.google/docs/cli/mcp/) 注册。

```sh
agy mcp add -- gemini-mcp /path/to/gemini-mcp -workspace /path/to/project -agy /path/to/agy
```

## 工具

| MCP 工具 | 用途 |
| --- | --- |
| `antigravity_status` | 查询本机 `agy` 版本和工作目录 |
| `antigravity_tools` | 启动 CLI 读取工具清单和权限模式，不发送模型提示 |
| `antigravity_run` | 提交开发任务，返回回答、会话 ID、工具调用记录和当次工具清单 |

比如让客户端调用 `antigravity_run`，请 Antigravity 阅读项目的 README 并说明如何运行测试。模型会自己选择工具，返回的 `calls` 字段记录 CLI 报告的调用。工具清单里的名称与运行时日志有时会使用不同的别名。

[Antigravity 的公开 headless 接口](https://antigravity.google/docs/cli/headless/) 接受任务提示并报告工具调用过程，尚未提供逐个内置工具的直接调用入口。因此 MCP 客户端可以委托开发任务和查看工具清单，无法把清单里的每一项当成独立 MCP 工具调用。CLI 的 `SUCCESS` 表示本轮模型已完成回复，测试是否通过或文件是否确实修改，需要看工具记录和工作区结果。

`-workspace` 设置 CLI 的工作目录。实际文件和命令的访问权由 [Antigravity 的权限设置](https://antigravity.google/docs/agent-permissions/) 决定。默认沿用 CLI 配置，遇到需要人工批准的操作时，可由用户在 Antigravity 中配置对应规则。服务每次只运行一个 Antigravity 会话，单次默认限时 3 分钟，可用 `-timeout 5m` 调整。

## 测试

```sh
go test ./...
```
