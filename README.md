# gemini-mcp

为 Gemini 提供文件读写、搜索和命令执行等本地开发工具。MCP 默认兼容现有的 Antigravity CLI（`agy`）接入，使用 `-backend local` 可直接在项目里执行工具，由 Gemini 自己选择每一步。

## 安装

需要 Go 1.25+ 和支持 stdio MCP 的客户端。使用 Antigravity 桥接时还需要已登录的 [Antigravity CLI](https://antigravity.google/docs/cli/getting-started/)。

```sh
go install github.com/felix021/gemini-mcp@latest
```

## Gemini 桌面端本地开发

在 Gemini Mac 打开 **Customize → Connectors → Custom → Local MCP**，填入名称、描述和启动命令。把命令中的两个路径换成本机的绝对路径。

```sh
/path/to/gemini-mcp -backend local -workspace /path/to/project -allow-command
```

打开 **Task**，在输入框输入 `@` 并选择这个连接器。可以请 Gemini 检查代码、修复问题并跑测试，或者按当前仓库配置提交和推送。Gemini 自己选择需要调用的工具。通过 SSH 推送到 GitHub 时，还需要桌面端启动的 Git 能读取主机校验配置并使用已授权的 SSH 身份。连接器的运行环境决定普通终端的 Git 配置和身份能否在这里使用。

也可以让本地 MCP 负责读写文件和运行测试，使用 Gemini Mac 内置的 `@Git` 处理 Git 操作。内置 Git 已验证可以把原始提交推送到本机测试远端，并通过 SSH 从 GitHub 拉取。连接后，在任务里附上项目文件夹并选择 `@Git`。查分支、拉取和推送仍可能出现确认卡片。

普通聊天里选择本地 MCP 后，桌面端会以 **Task** 模式执行。实测只读调用也会显示确认卡片。**Allow full file access** 调整连接器能访问的文件范围。可以在 **Settings → Personal Intelligence → Instructions for Gemini** 保存本地开发偏好，让 Gemini 自己处理常规决定，并在重要信息缺失或遇到实际阻塞时再提问。[Gemini 的任务权限说明](https://support.google.com/gemini/answer/18766567)

### 本地工具

| 本地工具 | 用途 |
| --- | --- |
| `workspace_status` | 查看后端和工作目录 |
| `list_directory`、`find_file`、`search_directory` | 列出目录、按文件名查找、用正则搜索内容 |
| `read_file` | 按行读取 UTF-8 文件 |
| `write_file`、`edit_file` | 创建或覆盖文件、替换指定文本 |
| `run_command` | 用 `command` 指定要执行的 shell 命令，返回输出和退出码 `exitCode` |

文件工具的访问范围是 `-workspace`。`-allow-command` 会开放 `run_command`，它从项目目录启动 shell，使用当前用户的权限和客户端提供的运行环境。`-timeout` 可调整命令超时，默认为 3 分钟。

## Gemini CLI 本地开发

安装 [Gemini CLI](https://geminicli.com/docs/get-started/installation/)，并在本机完成 [Gemini 认证](https://geminicli.com/docs/get-started/authentication/)。`local` 后端直接操作项目文件和启动本机命令，无需安装或登录 `agy`。

先在项目根目录启动一次 `gemini`，确认信任该目录后退出。然后运行下列命令，把 `/path/to/gemini-mcp` 换成安装后的绝对路径。

```sh
gemini mcp add --scope project localdev /path/to/gemini-mcp -- \
  -backend local -workspace "$PWD" -allow-command
gemini mcp list
gemini --approval-mode=yolo --allowed-mcp-server-names=localdev
```

YOLO 模式会自动审批当前会话的工具调用。请在自己信任的项目中启用。组织管理的 Gemini CLI 可能禁用 YOLO。[Gemini CLI 启动参数](https://geminicli.com/docs/reference/configuration/#command-line-arguments)

可以在提示词里指定「用 `localdev` 的工具读代码、修改文件并运行测试」。`--allowed-mcp-server-names=localdev` 只加载该 MCP 服务，Gemini CLI 自带的工具由它自己的设置管理。

## Antigravity 桥接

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

### 工具

带 `agy_` 前缀的工具可以逐项调用。MCP 启动时从 `agy` 读取当前会话实际提供的工具定义，参数名和类型沿用 CLI。例如，调用 `agy_read_file` 时传入项目内的相对路径或绝对路径 `Path`，也可以指定 `StartLine` 和 `EndLine`。读写和编辑工具的相对路径以配置的工作目录为基准。

直接调用使用 [`agy` 的自定义 Gemini 兼容端点](https://antigravity.google/docs/cli/install/)。端点只监听本机，将 MCP 调用转换成一条明确的函数调用，再返回工具的结果。这里没有第二个模型参与决策。持续运行的 MCP 服务会在每个 agent 的独立 `agy` 会话中按顺序执行直接调用，并返回 `conversationId`。例如，对于用 `agy_run_command` 启动的开发服务，可以把它返回的任务 ID 交给后续的 `agy_manage_task` 查询。需要连续操作的客户端须保留同一个 MCP 服务进程。工具调用超时会结束对应的 CLI 会话，下一次调用会开启新会话。

已验证的 `agy 1.5.28` 默认会话公开了 18 个参数定义，包括 `read_file`、`write_file`、`edit_file` 和 `run_command`。启动日志里的清单还包含部分兼容名称和当前无法调用的工具。它们只有在会话公开相应参数定义时才会出现在 MCP 工具列表。可用 `-direct-agent <name>` 替换默认 agent，或重复使用 `-extra-direct-agent <name>` 来增加工具。同名工具由最先注册它的 agent 执行。各 agent 的 CLI 会话独立，任务 ID 应交回产生它的会话使用。用 `-direct-model <label>` 调整本地端点的模型名，传入空的模型名可关闭直接调用。

本仓库附带 `gemini-mcp-extras` agent。把本仓库设为工作目录时，可在启动命令末尾加上 `-extra-direct-agent gemini-mcp-extras`，把另外 4 项工具合并到默认的 18 项中。实测两个会话可分别执行 `agy_read_file` 和 `agy_finish`。

### Antigravity 已连接的 MCP 服务

`agy` 默认按需加载已连接 MCP 服务的工具。桥接会读取当前会话启用的工具及其本地参数定义，按 `agy_mcp_<服务名>.<工具名>` 注册。图片和音频会作为 MCP 内容返回，例如桌面工具返回的截图。调用由 Antigravity 的 `call_mcp_tool` 转发，沿用该 CLI 的 `mcp(服务名/工具名)` 权限规则，也会在执行前确认工具仍启用。工具已禁用或 CLI 未提供参数定义时，不会注册。重启桥接可重新发现工具。[Antigravity MCP 工具加载文档](https://antigravity.google/docs/cli/mcp/)

### 浏览器开发工具

Antigravity CLI 的 [`/browser` 命令](https://antigravity.google/docs/commands/browser/) 使用 Chrome DevTools MCP。要通过本桥接逐项调用浏览器工具，可以把以下条目合并进目标工作区的 `.agents/mcp_config.json`。运行环境需有可执行的 `npx` 和 Chrome。

```json
{
  "mcpServers": {
    "chrome-devtools": {
      "command": "npx",
      "args": [
        "--yes",
        "chrome-devtools-mcp@1.16.0",
        "--headless",
        "--isolated",
        "--no-usage-statistics",
        "--no-performance-crux"
      ],
      "env": {
        "CHROME_DEVTOOLS_MCP_NO_CONFIG_DISCOVERY": "1"
      }
    }
  }
}
```

这组参数启动一个使用临时配置的独立 Chrome 进程。桥接发现后会列出 `agy_mcp_chrome-devtools.new_page`、`agy_mcp_chrome-devtools.take_snapshot` 等工具。先用 `new_page` 打开本地页面，再用返回的数字 ID 作为 `pageId` 查询页面、控制台或截图。若 `agy` 只返回本次工具调用的截图文件路径，桥接会通过 `agy` 读取该文件并附上图片。仍按 CLI 设置中的 `mcp(chrome-devtools/工具名)` 权限执行。[Chrome DevTools MCP 配置说明](https://github.com/ChromeDevTools/chrome-devtools-mcp/blob/main/docs/configuration.md)

### 会话与任务

| MCP 工具 | 用途 |
| --- | --- |
| `antigravity_status` | 查询本机 `agy` 版本和工作目录 |
| `antigravity_tools` | 读取 CLI 启动清单和权限模式，不发送模型提示 |
| `antigravity_run` | 提交开发任务，返回回答、会话 ID、工具调用记录和当次工具清单 |

比如让客户端调用 `antigravity_run`，请 Antigravity 阅读项目的 README 并说明如何运行测试。模型会自己选择工具，返回的 `calls` 字段记录 CLI 报告的调用。工具清单里的名称与运行时日志有时会使用不同的别名。

CLI 的 `SUCCESS` 表示本轮模型已完成回复，测试是否通过或文件是否确实修改，需要看工具记录和工作区结果。

`-workspace` 设置 CLI 的工作目录。实际文件和命令的访问权由 [Antigravity 的权限设置](https://antigravity.google/docs/agent-permissions/) 决定。服务沿用 CLI 的权限配置。若某项操作需要交互确认，headless CLI 会拒绝调用，并将原因返回给 MCP 客户端。可以在 Antigravity 中为需要运行的文件操作或命令配置具体的权限规则。服务每次只运行一个 Antigravity 会话，单次默认限时 3 分钟，可用 `-timeout 5m` 调整。

## 测试

```sh
go test ./...
```
