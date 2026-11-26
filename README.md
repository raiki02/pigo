# pigo

使用 Go 实现的极简终端 AI 编程助手，参考 Pi Coding Agent 的四工具闭环。直接通过 HTTP 对接 DeepSeek，使用 Go 标准库，不引入 SDK 或第三方运行依赖。

## 环境与构建

- Go 1.24 或更高版本
- macOS 或 Linux，安装 `bash`
- DeepSeek API Key

```sh
go build -o pigo ./cmd/pigo
export DEEPSEEK_API_KEY='你的 API Key'
./pigo -workdir /path/to/project
```

也可以使用 `go run ./cmd/pigo`。程序不自动加载 `.env`，请在 shell 中设置环境变量。

## 使用

### 交互模式

```sh
./pigo -workdir /path/to/project
```

输入编程任务，模型会流式输出，并按需使用 `read`、`write`、`edit`、`bash`。`write/edit/bash` 默认逐次询问授权，输入 `y` 或 `yes` 才执行；`read` 不需要确认。

- `/help`：显示帮助
- `/exit` 或 EOF：退出
- Ctrl+C：运行中取消当前轮，空闲时退出

### 单次任务

```sh
./pigo -workdir /path/to/project -prompt '阅读代码并说明测试如何运行'
./pigo -workdir /path/to/project -prompt '修复失败的测试，并运行测试验证' -yes
```

单次模式未指定 `-yes` 时，写入、编辑和 shell 执行会被拒绝，并将拒绝结果返回模型。`-yes` 跳过有副作用工具的确认，只应在可信或隔离环境使用。运行失败或取消返回非零退出码。

### 会话恢复

程序在 stderr 打印会话文件路径，默认保存到工作目录的 `.pigo/sessions/*.jsonl`。

```sh
./pigo -workdir /path/to/project -session /path/to/project/.pigo/sessions/example.jsonl
```

恢复时必须指定相同的真实工作目录；使用会话保存的模型和初始项目上下文，`-model` 不覆盖恢复会话的模型。会话带排他锁，不能同时打开写入。末尾残缺记录会被裁剪并提示，中间损坏会报错。未完成工具调用标记为 interrupted，不自动重放。

## 配置

| 参数 | 默认值 / 行为 |
|---|---|
| `-workdir` | 当前目录 |
| `-prompt` | 非空时执行单次任务，否则进入交互 |
| `-session` | 恢复指定 JSONL；不指定则创建新会话 |
| `-model` | `DEEPSEEK_MODEL`，未设置时为 `deepseek-flash` |
| `-base-url` | `DEEPSEEK_BASE_URL`，未设置时为 `https://api.deepseek.com` |
| `-yes` | 默认关闭，开启后跳过工具授权 |
| `-max-steps` | 每轮最多 20 次模型请求 |
| `-request-timeout` | 每次模型请求总超时 `120s` |
| `-bash-timeout` | 默认 `60s`，最大 `300s`；工具可指定 1–300 秒覆盖值 |

API Key 只从 `DEEPSEEK_API_KEY` 读取，不写入会话。普通参数 flag 优先于环境变量；会话恢复的模型以会话元数据为准。使用 `-h` 查看简要帮助。

API 使用 `/chat/completions`、SSE 和 tool calling，显式关闭 thinking。模型名称和字段支持以 DeepSeek 实际服务为准，可用 `-model` 指定账号支持的模型。仅允许 HTTPS；loopback HTTP 用于本地测试，客户端拒绝 HTTP 重定向。

## 工具与限制

- `read`：UTF-8 文本，offset 从 1 起，默认最多 2000 行，输出最多 64 KiB。
- `write`：创建或覆盖文件，可创建父目录，内容最多 1 MiB。
- `edit`：精确替换唯一匹配的非空旧文本，文件及替换结果最多 1 MiB。
- `bash`：在工作目录运行 `bash -lc`，合并输出最多 64 KiB；取消/超时终止进程组，不支持持续后台服务。
- 文件工具限制在工作目录内，检查路径穿越和符号链接，禁止写入 `.pigo`。
- 每次最多 16 个工具调用；用户输入最多 64 KiB，发送的累计消息 JSON 最多 1 MiB；这不是精确 token 计数。
- SSE 单事件最多 1 MiB，累计响应最多 4 MiB；截断、异常终止或残缺工具调用不会执行。
- 新会话加载根目录 `AGENTS.md`，不存在时加载 `README.md`，最多 32 KiB。
- 不自动压缩上下文、重试模型请求或提交 Git；达到上限时需要新建会话。

## 安全边界

**bash 不是沙箱**，可以访问工作目录之外的文件和网络。确认提示及 `-yes` 都不提供隔离；对子进程移除 API Key 环境变量也不能防止 shell 配置或磁盘凭据泄露。处理不可信仓库或任务时，请使用容器等隔离环境，不挂载不必要的凭据。

文件路径检查不保证抵御攻击者并发修改符号链接。脱离进程组的进程也不保证能被清理。模型输出可能错误，完成后应检查 `git diff` 和测试结果。

会话含提示词、源码和命令输出，属于敏感本地数据；默认目录权限 0700、文件权限 0600，并通过 `.gitignore` 排除项目根部的 `.pigo/`。显式指定其他会话位置时需自行避免提交。文件副作用与会话日志不是原子事务，恢复时不重放执行状态不确定的工具。

## 开发与验证

```sh
go test ./...
go test -race ./...
go vet ./...
go build ./cmd/pigo
```

测试使用临时目录和 `httptest` 模拟 DeepSeek，覆盖流式协议、工具授权、路径边界、进程组取消、会话恢复和 CLI。测试不需要 API Key，也不调用付费 API。当前已通过 macOS 测试和 Linux 交叉构建，尚未完成真实 DeepSeek API 与 Linux 运行验证。

实现结构：`cmd/pigo` 负责 CLI，`internal/config` 负责配置，`internal/deepseek` 负责协议与 HTTP，`internal/tools` 负责工具，`internal/session` 负责 JSONL，`internal/agent` 负责循环。
