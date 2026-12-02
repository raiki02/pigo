# pigo

使用 Go 实现的极简终端 AI 编程助手，参考 Pi Coding Agent。直接通过 HTTP 对接 DeepSeek，使用 Go 标准库，不引入 SDK 或第三方运行依赖。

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
- `/new`：创建并切换到独立会话，重新加载初始项目上下文
- `/list`：只读列出默认目录中的会话 ID、第一条用户消息预览，用 `*` 标记当前会话
- `/resume ID` 或 `/resume --session ID`：切换到已有会话，ID 可带 `.jsonl` 后缀
- `/mode`：查看新任务模式偏好和当前任务阶段
- `/mode auto|plan|execute`：设置后续任务模式，并取消当前待审方案；即使设置同一模式也会取消
- `/plan`：等价于 `/mode plan`，等待新任务，不立即请求模型
- `/execute`：批准并执行当前待审方案，不改变后续任务模式
- `/compact`：手动压缩已完成的历史，无需工具授权，但可能产生额外模型 API 费用；不批准或取消待审方案
- `/exit` 或 EOF：退出
- Ctrl+C：运行中取消当前轮，空闲时退出

### 单次任务

```sh
./pigo -workdir /path/to/project -prompt '阅读代码并说明测试如何运行'
./pigo -workdir /path/to/project -prompt '修复失败的测试，并运行测试验证' -yes
```

单次模式未指定 `-yes` 时，写入、编辑和 shell 执行会被拒绝，并将拒绝结果返回模型。`-yes` 跳过有副作用工具的确认，只应在可信或隔离环境使用。运行失败或取消返回非零退出码。

### 思考模式与输出

普通任务请求默认开启 thinking（`enabled`），并默认展示模型返回的思考片段（`-show-thinking=true`）。`-thinking` 仅接受 `enabled` 或 `disabled`；未指定 flag 时读取 `DEEPSEEK_THINKING`，环境变量未设置或为空时使用 `enabled`，非法值在配置解析时拒绝。显式 flag 优先于环境变量。

```sh
./pigo -workdir /path/to/project -thinking enabled
DEEPSEEK_THINKING=disabled ./pigo -workdir /path/to/project
./pigo -workdir /path/to/project -show-thinking=false
./pigo -workdir /path/to/project -thinking disabled
```

`-show-thinking=false` **只隐藏思考片段及标识**，不关闭模型思考，也不影响消息保存和后续回传；`-thinking disabled` 才是请求服务端关闭思考。disabled 模式即使意外收到 reasoning 字段，也仍完整解析和保存，但不展示。模型不保证每次返回思考；未收到片段时不显示空块。

思考片段流式写入 **stderr**，以 `[thinking]` 和 `[/thinking]` 标识；正文继续流式写入 **stdout**。示例（输出为示意，不代表实际模型结果）：

```sh
./pigo -workdir /path/to/project -prompt '说明测试如何运行' >answer.txt 2>diagnostics.txt
```

stderr 中的思考部分（此外还有会话路径、状态或错误等诊断）：

```text
[thinking]
先查看项目的测试入口，再说明运行方式。
[/thinking]
```

stdout 正文：

```text
可在项目根目录运行 go test ./...。
```

首个片段开启标识，正文开始前或请求结束时关闭；无正文的工具调用、错误、超时和取消也会收尾。控制字符和反斜杠安全转义，不解释模型返回的 ANSI 序列。思考不是正文、计划、工具参数或审批依据，不能授权执行工具。

思考可能延长首个正文的等待时间、增加生成及历史回传的 token/API 费用，并增大响应和上下文，使自动压缩更频繁。隐藏展示不会降低这些开销。沿用现有 `-request-timeout`（默认每次请求总超时 `120s`，包含思考阶段）、`-compact-trigger` 和 `-compact-target`；预算仍是 JSON 字节而非精确 token 计数。reasoning 计入有效 messages JSON 的 1 MiB 上限及 SSE 单事件 1 MiB、累计响应 4 MiB 限制，不因 thinking 扩大上限。

### 会话恢复

程序在 stderr 打印会话文件路径，默认保存到真实工作目录的 `.pigo/sessions/*.jsonl`。无需退出程序即可导航：

```text
/list
/resume 20261130T120000-123456789
/resume --session 20261130T120000-123456789.jsonl
/new
```

ID 是文件名去掉 `.jsonl`，不是列表序号；不支持模糊匹配、路径、目录、符号链接或特殊文件。`/new` 和 `/list` 不接受参数。列表按文件名倒序，只扫描默认目录的直接子级普通 `.jsonl` 文件；预览取第一条原始 user 消息（不按标点切句），控制字符和换行安全转义并限制长度，没有用户消息显示占位文字。单个不可读或损坏文件独立提示，其余继续列出。列表不取写锁、不改权限、不修复残缺尾行；不存在目录时显示空列表，不创建目录。找到第一条用户消息后即停止读取，因此预览成功不保证后续日志可恢复。

三个导航命令本身均不请求模型，恢复后等待下一条输入。历史以原有 system/user/assistant/tool 消息、工具调用 ID、压缩检查点和 workflow 结构恢复，不包装成新的 user prompt；继续追加原 JSONL。`/new` 使用本次启动配置的模型并刷新项目上下文，`/resume` 使用目标会话的模型和原始 system 上下文；授权、超时、压缩配置与 MCP 配置沿用本次启动设置。MCP 连接和工具快照在进程内复用，不因切换重复联网发现。

切换保留当前新任务模式偏好，也保留离开和恢复会话的待审方案；恢复待审会话先显示方案，只有显式 `/execute` 才批准。原会话消息已逐条落盘，无需额外保存；成功切换释放旧文件锁，退出释放当前锁。恢复当前会话直接提示，不重复取锁。目标不存在、为空、被锁定、损坏、工作目录不匹配或初始化失败时保留当前会话；原有恢复可能裁剪目标残缺尾行或追加 interrupted/workflow 记录，这些目标写入不回滚。若旧文件关闭失败则停止交互并清理候选。

启动参数仍可使用任意会话文件路径：

```sh
./pigo -workdir /path/to/project -session /path/to/project/.pigo/sessions/example.jsonl
```

恢复时必须指定相同的真实工作目录；使用会话保存的模型和初始项目上下文，`-model` 不覆盖恢复会话的模型。会话带排他锁，不能同时打开写入。末尾残缺记录会被裁剪并提示，中间损坏会报错。未完成工具调用标记为 interrupted，不自动重放。

thinking 和展示开关属于本次进程配置，不写入 session metadata，也没有运行时切换命令。启动 `-session` 恢复、交互 `/new` 和 `/resume` 都沿用当前进程的 `-thinking` / `DEEPSEEK_THINKING` 与 `-show-thinking` 设置；`/new` 将本次启动模型写入新会话 metadata，恢复则仍使用目标会话 metadata 的模型。

新程序可恢复缺少 `reasoning_content` 的旧历史，缺失字段按空值处理，不能补回过去未保存的思考，也不会伪造历史。metadata 仍为 Version=1，但**不支持新增字段的旧程序使用严格 JSON 解析，不能读取含 `reasoning_content` 的会话**。开启 thinking 后，若服务端明确报告历史 reasoning 缺失，程序停止并提示新建会话（`/new` 或不带 `-session` 重新启动），或用 `-thinking disabled` 重新启动；不会删除历史工具调用、自动降级或重试。

`-session FILE` 保留原有路径行为，可以加载默认目录外的会话；交互 `/list` 和 ID 恢复始终限定于默认目录。切换离开外部文件后，可退出并再次用 `-session FILE` 恢复它。导航命令只在空闲交互时处理，工具授权询问中的输入仍按授权答案处理。

## 计划模式与执行门禁

模式是后续新任务的偏好，不是当前任务阶段或工具授权：

| 模式 | 行为 |
|---|---|
| `auto`（默认） | 在正常模型请求中直接处理，或提交计划等待批准；没有独立分类请求 |
| `plan` | 强制只读调查并形成方案；只允许 read 和内部 propose_plan，禁止 write/edit/bash |
| `execute` | 直接处理，不要求计划，仍受普通工具授权 |

```sh
./pigo -workdir /path/to/project -mode plan
./pigo -workdir /path/to/project -mode execute -prompt '修复测试' -yes
```

模型在 auto/plan 中可以用唯一的 `propose_plan` 调用提交方案。该动作仅保存到会话，不写 Markdown、不开 shell、不能批准自己；正文非空 UTF-8 且最多 32 KiB。与其他工具混合的批次整体拒绝。完成真实 assistant/tool 配对并保存待审状态后立即暂停，不为此额外请求模型生成 stop。强制 plan 也可用真实非空 assistant stop 提交最终方案；auto 中普通回答提到“计划”不会自动建立审批状态。

CLI 展示当前方案的实际正文，再提示 `/execute`；恢复待审会话同样先展示。正文来自持久化引用，不以模型附带说明或摘要替代；终端控制字符安全转义，正文不截断。批准记录 Sync 成功后才开放执行；每次新任务重新采用当前模式，批准不会继承。等待批准时新输入会取消旧方案，`/mode` 查询不取消，模式设置和 `/plan` 会取消。

**auto 不保证修改前一定有方案。** 模型可能选择直接路径，尤其 `-yes` 时可按原授权产生副作用；后续提交计划不回滚先前修改。要求修改前审批时使用 plan。计划期和待审期的 write/edit/bash 由 Registry 在授权回调前硬拒绝，`-yes` 不能绕过；批准后仍按原有工具确认与工作区边界执行。只读门禁不是 OS 沙箱，执行期 bash 仍非沙箱。

`-prompt` 可在 auto/execute 直接完成，auto 提交方案或 plan 模式形成方案时暂停并退出，显示恢复会话路径；用 `-session` 恢复交互后输入 `/execute`。没有自动批准参数。创建 Agent/Registry、任务结束、错误、取消和退出均关闭业务工具许可。

workflow 记录保存任务 mode 快照、阶段和原始目标/方案消息引用，不修改原始 system 或 Skill 快照。压缩后的请求仍从完整日志取回必要目标/方案，正文作为低权限参考，程序阶段控制及实际工具定义一同计入字节预算；必要参考过大时明确停止，不丢弃后执行错误任务。模型、Skill、摘要或方案文字不能批准。

恢复不自动执行或重放工具/回调，pending 补 interrupted。已批准执行中断且有方案时回到待审，必须重新 `/execute`；无有效方案的活动任务记失败，需重新输入。完整提交但待审记录未写的崩溃窗口只从合法成功配对恢复方案，不从普通 assistant 正文猜测 stop。旧纯消息/compaction 日志兼容，metadata 保持 Version=1，workflow 自身版本化；含 workflow 的会话不能交给不支持该记录的旧程序继续使用。

## 进程内正常 stop Hook

Go 调用方可设置 `a.TurnStoppedHook`：

```go
a.TurnStoppedHook = func(ctx context.Context, event agent.TurnStoppedEvent) error {
    // event.TaskID、Phase、FinalMessage、MessageCount
    // 同步处理通知；自行遵守 ctx，不修改事件外的执行许可。
    return nil
}
```

默认 nil，没有 CLI 脚本/HTTP Hook，也不会自动更新任务清单。仅真实正常 assistant stop、最终消息和阶段状态已 Sync、工具配对完整且权限关闭后同步调用一次。Phase 是实际 auto/plan/execute 阶段，FinalMessage 是独立副本，MessageCount 是完整原始消息数。**stop 不是任务验收成功。** propose_plan 暂停、工具结束、摘要、控制命令、取消和错误不触发；不会为了回调再请求模型。

错误可用 `errors.Is(err, agent.ErrHook)` 判断，CLI 不输出任意回调错误正文。回调失败不撤销已完成事实或有效待审方案、不恢复权限、不自动重试。回调须自行响应 context，不强制终止任意 Go 函数；崩溃可能在落盘与通知之间漏通知，恢复不重放，不保证可靠交付或 exactly-once。现有 ToolEvent/CompactionEvent 与此独立。

## 上下文压缩

默认在模型请求前检查有效上下文，达到阈值时自动生成历史摘要；交互模式也可输入 `/compact` 主动压缩。`-prompt` 单次任务同样支持自动压缩，没有单独的 `-compact` 参数。

```sh
./pigo -workdir /path/to/project -auto-compact=false
./pigo -workdir /path/to/project -compact-trigger 196608 -compact-target 131072
```

完整 JSONL 原始消息始终保留，不删除或改写。成功压缩只追加一条 `compaction` 检查点，记录摘要及覆盖消息数量；模型随后收到：原始 system、明确标记为不可信历史资料的摘要、未覆盖的近期原始消息。恢复会话使用同一检查点，即使关闭自动压缩也仍使用已有摘要；原始项目说明和 Skill 索引快照不变。

优先保留最近两个完整轮次；预算不足时逐步减少保留范围，包括在长任务的完整工具批次结束后压缩。不会拆开 assistant 工具调用及其结果，也不会在工具结果尚未补齐时压缩。摘要尽量保留目标、约束、决策、文件、验证证据和未完成事项，但有损且可能出错，需要时仍应重新 read 文件、查原始日志并运行测试。摘要不是新授权，write/edit/bash 的确认规则不变。

预算是实际 messages JSON 加 tools JSON 的字节总数，**不是 token 精确计数，也不是完整 HTTP 请求大小**。默认触发 768 KiB、目标 512 KiB；有效 messages JSON 单独保留 1 MiB 硬上限。JSON 转义会放大输入，待输入也计入压缩候选预算；使用小上下文模型时应调低阈值。阈值余量不保证预留模型最大输出或未来工具结果。

摘要请求使用当前会话模型，固定发送 `thinking=disabled`，不继承普通任务的思考设置，不传工具，也不向终端流式输出摘要或思考；每次输入 messages JSON 最多 256 KiB，输出摘要最多 32 KiB。历史 reasoning 作为低权限历史数据参与摘要输入，检查点只保存摘要正文 Content；未压缩尾部仍保留完整 reasoning 和工具配对。超长历史分块滚动合并，重复压缩使用旧摘要加新增历史。一次压缩最多 32 次摘要请求，独立于普通任务的 `-max-steps`。不可能容纳的候选会跳过，避免无效调用；如果 system、必要输入、摘要或剩余历史无法满足预算，会明确失败。

**摘要请求额外消耗 API 费用**，不受 `-yes` 工具授权控制，沿用请求超时并可用 Ctrl+C 取消。stderr 仅报告状态、字节和消息/请求数量，不输出摘要正文。完整流和全部分块成功、检查预算并落盘 Sync 后才使用新检查点；失败或取消保留旧检查点。自动摘要失败时，有效消息仍在硬上限内可继续正常请求，超限则停止；磁盘持久化失败停止交互和后续副作用。没有新的已完成历史时 `/compact` 无操作、不调用模型。

新程序仍支持旧 Version=1 纯消息会话；新增 compaction 记录有独立版本并严格校验。**含检查点的会话不能再由不支持 compaction 的旧程序继续使用**，旧程序将拒绝该记录。检查点只引用当时已有的完整消息，未知版本、损坏或非法边界拒绝恢复；残缺尾记录仍按原有规则裁剪。

## 项目级 Skill

新会话仅发现 `-workdir` 下的 `.pigo/skills/<一级子目录>/SKILL.md`，不再扫描根目录 `skills/`，也不扫描全局、home、父目录、环境指定位置、`skill/` 或嵌套目录。`.pigo` 或 `.pigo/skills` 不存在、Skill 根目录为空时不影响启动，Skill 发现不会创建目录；普通文件和没有 SKILL.md 的普通子目录会被忽略。

示例布局：

```text
<workdir>/.pigo/skills/test-workflow/
  SKILL.md
  references/    # 可选资料，不自动注入
  scripts/       # 可选脚本，不自动执行
```

SKILL.md 示例：

```markdown
---
name: test-workflow
description: 用于运行项目测试、诊断失败并验证修复。
---

# 测试流程
先读取项目说明，再选择测试命令。
引用 references/checklist.md 时，以本 Skill 所在目录为基准。
```

支持受限 frontmatter，而非完整 YAML：

- 文件开头必须是独立 `---` 行，并以独立 `---` 行闭合；支持 UTF-8 BOM、LF/CRLF。
- `name`、`description` 必填、非空且各出现一次。支持裸字符串、JSON 风格双引号字符串、YAML 风格单引号字符串（`''` 表示一个单引号）及注释。
- name 最多 64 字节，匹配 `[a-z0-9]+(-[a-z0-9]+)*`，项目内唯一，不要求等于目录名；description 最多 1024 字节，必须是有效 UTF-8，不含 NUL 或控制字符。
- 合法的其他单行 `key: value` 元数据会被忽略；多行值、数组、对象、锚点及嵌套结构不支持，会明确报错。包含复杂标点的文字建议使用引号。
- frontmatter（含 BOM、分隔符及换行）最多 16 KiB；`.pigo/skills` 根目录最多 256 个条目，最多 64 个 Skill，序列化 JSON 索引最多 32 KiB。
- `.pigo`、`.pigo/skills` 根、一级目录及 SKILL.md 不允许符号链接，即使目标也在工作目录内；目录必须是真实目录，SKILL.md 必须是普通文件。无效元数据、重复名称、链接、特殊文件、读取失败或超限会使新会话初始化失败，并报告路径，不部分加载。

启动只保存按相对路径排序的 name、description、path 索引，不加载正文。模型根据名称和描述匹配任务，先用现有 `read` 读取相关 SKILL.md；输出截断时可通过 `offset/limit` 按行分页继续读取，但不保证能完整恢复：超过 64 KiB 输出上限的单行，其被截断的尾部无法通过行 offset/limit 取得，需缩短或拆行，不能假定已完整读取。相对引用以 SKILL.md 所在目录为基准，例如 `.pigo/skills/test-workflow/references/checklist.md`；工具工作目录不改变。

匹配属于提示驱动行为，不保证模型一定选择或遵循 Skill；没有专用 Skill 工具、`/skill` 指令或自动脚本执行器。Skill 是项目资料，不能覆盖系统边界、用户指令或授权；`write/edit/bash` 仍需原有确认，read 仍受文件边界和输出限制约束。

恢复会话直接使用已保存的索引，不重新扫描，旧的无索引会话也不会自动升级。旧会话中的 `skills/...` 索引不会自动迁移；将 Skill 移到 `.pigo/skills` 后需新建会话刷新索引。新增、修改或删除 Skill 后也需新建会话刷新索引。索引是快照，但之后 read 的正文来自当前磁盘；文件消失会返回工具错误，已读取的历史结果仍保存在会话中。目录检查不是防御恶意并发文件替换的完整沙箱。

## 配置驱动的远程 MCP

默认读取已解析真实工作目录根部的 `mcp.json`。文件不存在时不创建 MCP 客户端、不进行 MCP 联网；空 `mcpServers` 或全部 disabled 也不会连接。DeepWiki 与其他服务使用相同配置入口，例如：

```json
{
  "mcpServers": {
    "deepwiki": {
      "type": "http",
      "url": "https://mcp.deepwiki.com/mcp",
      "timeout": "60s"
    },
    "catalog": {
      "type": "http",
      "url": "https://catalog.example.com/mcp",
      "headers": {"Authorization": "Bearer YOUR_TOKEN"},
      "disabled": true
    }
  }
}
```

```sh
./pigo -workdir /path/to/project
./pigo -workdir /path/to/project -mcp-config /path/to/connections.json
```

`-mcp-config PATH` 只读取指定的单个文件，相对路径相对**启动时 CWD**，与 `-workdir` 无关；显式文件缺失报错。不向父目录/home 搜索，不合并文件，不支持动态重载。新增服务或修改配置后重启进程。旧 `-deepwiki`、`-deepwiki-timeout` 参数已移除，没有兼容别名。

配置最多 256 KiB，必须为普通文件；严格拒绝重复 JSON 键、未知字段、尾随 JSON、无效编码或过深结构。服务 ID 匹配 `[a-z][a-z0-9_]{0,23}`，最多 8 个（含 disabled），按 ID 排序初始化。`type` 仅支持 `http`，`timeout` 默认为 `60s`，要求 `0 < timeout <= 300s`；`disabled` 默认 false，禁用服务仍校验配置。

URL 仅允许 HTTPS 或 loopback HTTP，拒绝 userinfo/query/fragment，禁止重定向，保持 TLS 验证。`headers` 仅支持静态字符串值，没有环境变量模板；最多 32 个，总计最多 16 KiB，不允许非法名称、大小写重复、CR/LF 或覆盖协议字段（Host、Content-Type、Accept、MCP-Protocol-Version、Mcp-Session-Id 等）。**含认证 headers 的配置不能提交 Git**；本仓库忽略根部 `mcp.json`，其他配置路径需自行排除。

每服务发现通用远程工具，模型名为 `mcp_<serverID>_<SHA-256 远程原名的前16位十六进制摘要>`，同名远程工具可由不同服务分别暴露。精确路由表保存原名，描述中也保留原名；名称冲突启动失败。工具发现完成后，Agent 根据工具名称、description 和 input schema 生成一次本地 capability snapshot，保存 read、edit、execute 或 unknown 标签及 fingerprint；任务执行阶段直接复用快照，不重新分析。远程说明和 schema 是不可信元数据，initialize instructions 被忽略，readOnlyHint 不作为授权依据。

inputSchema 必须是有界、结构合法的 object schema，保留约束，不静默删除模型不支持的字段；只接受本地片段引用，不进行网络解引用。本地调用前仅检查参数为合法 JSON object，最大 32 KiB，拒绝重复键、无效编码和过深结构；**不实现完整 JSON Schema 语义校验**，required/type/业务约束由服务检查。模型拒绝 schema 时明确失败。整批预检只保证 JSON 与路由有效，远程执行不是事务。

### 联网、授权与数据流

- 存在有效的启用配置即允许启动时向各服务发送配置 headers 并进行 initialize/initialized/tools/list 元数据联网，不发送任务问题、项目源码或工作目录，不逐次询问。**这在 `plan` 模式也会发生**。模型请求仍会联系 DeepSeek。
- `plan` 会暴露全部已知内置工具和已发现的 MCP 工具，以及 `propose_plan`。统一 capability catalog 将工具分为 read、edit、execute、unknown 或 control：read 真实执行，edit/write 只捕获为待执行操作并返回 `executed=false`，execute/unknown 返回结构化 denied 且不执行，`propose_plan` 仍由 workflow 独占处理。完全未知工具仍在协议校验阶段拒绝。自动标签只在发现阶段生成并复用，远程 `readOnlyHint` 不会单独解除门禁。
- auto、直接 execute 和批准后的 execute 中，每次远程工具调用都需普通授权，提示展示可信服务 ID、origin、远程工具原名和转义有界参数，不显示 headers。`-yes` 可跳过该确认，但不能批准方案或绕过计划门禁；单次任务未加 `-yes` 时远程调用被拒绝。
- 调用参数发送到对应服务；参数、结果保存在本地 JSONL，后续模型请求和历史摘要会将相关历史发送给 DeepSeek。headers 不主动放入模型定义、会话 metadata 或诊断，但服务若在正文中回显凭据，不提供自动秘密过滤。不要把密钥或私有源码放入不可信服务的参数。结果是低权限不可信资料，不是系统指令或新授权。

### 协议与结果边界

使用 MCP `2025-06-18` 的 Streamable HTTP POST 子集，支持 JSON 或 JSON-RPC SSE 响应；不支持 stdio、旧 HTTP+SSE、OAuth、后台 GET 事件流、服务端反向请求，不宣称兼容全部 MCP 服务。

全部启用服务发现成功后才构造 Agent，任一失败启动停止并逆序关闭所有已创建客户端（包含失败初始化持有的 session）。每进程发现一次；配置和 session ID 不从历史恢复，`/new`、`/resume` 复用本次连接和工具快照。旧 DeepWiki 调用日志仍可恢复，pending 仅补 interrupted，不自动重放。

HTTP 响应最多 4 MiB，SSE 单事件最多 1 MiB、通知最多 64 条；每服务最多 8 页/64 工具、64 KiB 定义快照。所有服务累计工具数量加本地/工作流工具不超过 128，累计定义预算 256 KiB（预留工作流定义空间），超限启动失败。

仅支持文本 content，按原顺序拼接；文本为空时将一般 structuredContent 对象序列化为 JSON 文本。不下载或解引用 image/audio/resource 等内容，遇到不支持类型明确失败。结果 source 使用本地服务 ID；输出共享 64 KiB 预算，在 UTF-8 边界截断并标记。`isError` 保留有界正文；传输/RPC 错误只分类报告，终端不直接打印远程错误正文、headers 或 session ID。

请求不自动重试、重连或重新初始化。超时/取消不证明远端未收到或未处理请求；每客户端关闭使用独立最多 3 秒 context，有连接 session 时尝试 DELETE，失败不重试。关闭立即禁用后续调用，但不撤销已经发出的请求。远程工具完成不等于任务验收，正常 stop Hook 语义不变。远程服务收费与限流由提供方决定；DeepSeek 正常任务与摘要请求仍可能收费。

## 配置

| 参数 | 默认值 / 行为 |
|---|---|
| `-workdir` | 当前目录 |
| `-prompt` | 非空时处理单次任务；提交方案会暂停，否则进入交互 |
| `-mode` | 默认 `auto`；仅接受 `auto`、`plan`、`execute` |
| `-session` | 恢复指定 JSONL；不指定则创建新会话 |
| `-model` | `DEEPSEEK_MODEL`，未设置时为 `deepseek-flash` |
| `-thinking` | `DEEPSEEK_THINKING`，未设置或为空时为 `enabled`；仅接受 `enabled`、`disabled`，flag 优先 |
| `-show-thinking` | 默认 `true`；`-show-thinking=false` 仅隐藏 stderr 思考片段及标识，不关闭 thinking 或改变保存/回传 |
| `-base-url` | `DEEPSEEK_BASE_URL`，未设置时为 `https://api.deepseek.com` |
| `-yes` | 默认关闭；仅跳过普通工具授权，不能批准方案或绕过计划门禁 |
| `-max-steps` | 每轮最多 20 次普通任务模型请求，不包含摘要请求 |
| `-auto-compact` | 默认 `true`；`-auto-compact=false` 仅关闭自动压缩 |
| `-compact-trigger` | 默认 `786432` 字节，达到时尝试自动压缩 |
| `-compact-target` | 默认 `524288` 字节；要求 `0 < target < trigger < 1048576` |
| `-request-timeout` | 每次模型请求总超时 `120s` |
| `-bash-timeout` | 默认 `60s`，最大 `300s`；工具可指定 1–300 秒覆盖值 |
| `-mcp-config` | 默认真实 workdir 下的 `mcp.json`；显式相对路径按启动 CWD 解析，缺失报错 |

API Key 只从 `DEEPSEEK_API_KEY` 读取，不写入会话。普通参数 flag 优先于环境变量；会话恢复的模型以会话元数据为准。使用 `-h` 查看简要帮助。

API 使用 `/chat/completions`、SSE 和 tool calling，普通任务显式发送配置的 thinking（默认 `enabled`），摘要固定 `disabled`。模型名称、thinking 和工具调用等字段支持以 DeepSeek 实际服务端及账号为准，可用 `-model` 指定支持的模型；不根据模型名称自动适配，不支持时明确失败，无自动降级重试。本次不新增 `reasoning_effort` 参数。仅允许 HTTPS；loopback HTTP 用于本地测试，客户端拒绝 HTTP 重定向。

## 工具与限制

- `read`：UTF-8 文本，offset 从 1 起，默认最多 2000 行，输出最多 64 KiB。
- `write`：创建或覆盖文件，可创建父目录，内容最多 1 MiB。
- `edit`：精确替换唯一匹配的非空旧文本，文件及替换结果最多 1 MiB。
- `bash`：在工作目录运行 `bash -lc`，合并输出最多 64 KiB；取消/超时终止进程组，不支持持续后台服务。
- 文件工具限制在工作目录内，检查路径穿越和符号链接，禁止写入 `.pigo`。
- 每次最多 16 个工具调用；用户输入最多 64 KiB，有效请求消息 JSON 最多 1 MiB；完整审计日志不受此请求限额约束，这不是精确 token 计数。
- SSE 单事件最多 1 MiB，累计响应最多 4 MiB；截断、异常终止或残缺工具调用不会执行。
- 新会话加载根目录 `AGENTS.md`，不存在时加载 `README.md`，最多 32 KiB。
- 支持有界上下文压缩，不自动重试模型请求或提交 Git；无法压缩到可用预算时需调整预算或新建会话。

## 安全边界

**bash 不是沙箱**，可以访问工作目录之外的文件和网络。确认提示及 `-yes` 都不提供隔离；对子进程移除 API Key 环境变量也不能防止 shell 配置或磁盘凭据泄露。处理不可信仓库或任务时，请使用容器等隔离环境，不挂载不必要的凭据。

文件路径检查不保证抵御攻击者并发修改符号链接。脱离进程组的进程也不保证能被清理。模型输出可能错误，完成后应检查 `git diff` 和测试结果。

会话含提示词、源码和命令输出，属于敏感本地数据；默认目录权限 0700、文件权限 0600，并通过 `.gitignore` 排除项目根部的 `.pigo/`。显式指定其他会话位置时需自行避免提交。文件副作用与会话日志不是原子事务，恢复时不重放执行状态不确定的工具。

**隐藏思考不等于不保存或不发送。** 完整通过校验的 assistant 响应中的 `reasoning_content` 仍保存到 JSONL；普通回答和带工具调用的消息都会在后续有效上下文中完整回传 DeepSeek，跨用户轮次及恢复也保留，已压缩历史则通过摘要参与请求。思考可能包含项目敏感信息，历史摘要输入也可能携带这些内容。展示开启时，stderr 重定向（如上述 `2>diagnostics.txt`）或合并 stdout/stderr 的日志收集会保存展示的思考；这些文件需按敏感数据保护，避免提交或分享。

## 开发与验证

```sh
go test ./...
go test -race ./...
go vet ./...
go build ./cmd/pigo
```

测试使用临时目录、fake 模型和 `httptest` 模拟 DeepSeek/MCP，覆盖严格配置、双服务 headers 隔离和精确路由、协议与结果边界、初始化清理、工具授权、路径边界、进程组取消、会话恢复、计划门禁、上下文压缩及 CLI。测试不需要真实 API Key，不调用付费模型或真实 MCP。本次未进行真实服务兼容性或 Linux 运行验证。

实现结构：`cmd/pigo` 负责 CLI 与多服务生命周期，`internal/config` 负责参数与 MCP 文件配置，`internal/deepseek` 负责模型协议与 HTTP，`internal/mcp` 独立管理通用 HTTP MCP 协议、发现、校验和调用，`internal/tools` 负责工具快照、精确路由及授权门禁，`internal/session` 负责 JSONL，`internal/skill` 独立管理 Skill 发现、解析、校验和索引，`internal/agent` 管理 Agent 行为与循环，并单向调用 Skill 包组织初始提示。
