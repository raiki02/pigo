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

输入编程任务，模型会流式输出，并按需使用 `read`、`ls`、`glob`、`grep`、`write`、`edit`、`bash`。普通本地读取/查找默认放行，编辑、命令和远程调用默认询问。敏感文件即使只读也需要确认，详见下文「工具权限与授权规则」。

- `/help`：显示帮助
- `/permissions`：查看权限模式、配置规则数和临时授权数
- `/permissions reset`：清空当前主会话的临时文件授权，不修改规则文件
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
./pigo -workdir /path/to/project -permission-mode acceptEdits -prompt '修复失败的测试，只修改文件，不执行命令'
```

单次模式不会交互确认。工具仍按规则和权限模式判定，需要询问的调用直接拒绝并将原因返回模型。工具被拒绝不一定终止任务；运行失败或取消返回非零退出码。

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

## 工具权限与授权规则

`-mode` 决定任务是否需要先提交方案，`-permission-mode` 决定每次工具调用是否获准。两者可以组合：

```sh
# 先审方案；批准后，普通本地编辑不再逐次询问
./pigo -workdir /path/to/project -mode plan -permission-mode acceptEdits

# 只执行策略已允许的调用，需要询问时直接拒绝
./pigo -workdir /path/to/project -permission-mode dontAsk -permissions "$HOME/.config/pigo/permissions.json"
```

| 权限模式 | 未被更高优先级规则限制时的行为 |
|---|---|
| `default`（默认） | 允许普通本地 `read`、`ls`、`glob`、`grep` 和 `dispatch_subagents`；本地 `write/edit`、`bash`、所有 MCP 调用默认询问 |
| `acceptEdits` | 在默认行为上额外允许普通本地 `write/edit`，不自动批准命令或远程编辑 |
| `dontAsk` | 保留默认允许项和规则明确允许项，所有需要询问的调用直接拒绝，包括显式 `ask` |
| `bypassPermissions` | 跳过普通询问，仍遵守 `deny`、强制确认、工作流、角色和文件边界；只用于可信或隔离环境 |

**决策顺序**：先检查工作流、子 Agent 角色和文件边界，再按 `deny` → `ask` → 敏感文件确认 → `allow` → 模式默认值判定。规则在文件中的顺序不影响结果。`-yes` 是 `bypassPermissions` 的别名，不能同时显式指定其他权限模式。它既不能批准方案，也不能跳过强制确认。

### 编写规则

只加载通过 `-permissions FILE` 显式选择的可信 JSON 文件。相对路径以启动时的当前目录为准，规则内的文件路径则相对 `-workdir`。启动时读取一次，不自动信任仓库中的授权文件，也不把交互授权写回磁盘。文件最大 64 KiB，合计最多 256 条规则；未知字段、重复键或无效规则导致启动失败。

```json
{
  "deny": ["read(.env)", "write(private/**)", "edit(private/**)", "mcp(untrusted/*)"],
  "ask": ["write(config/**)", "edit(config/**)", "dispatch_subagents"],
  "allow": ["write(src/**)", "edit(src/**)", "bash(go test ./...)", "mcp(docs/search)"]
}
```

- 直接写工具名表示整个工具，例如 `bash`、`read`、`ls`、`glob`、`grep`、`mcp`。`dispatch_subagents` 仅支持工具名，批准委派不等于批准子任务的工具调用。
- `read`、`ls`、`glob`、`grep` 同为只读文件工具，默认放行并遵守同一套工作区边界与权限规则；`glob`/`grep` 递归结果自动跳过 `.git`、`.pigo`、敏感文件、受保护文件与越界符号链接。
- 文件规则支持单个路径段中的 `*`、`?` 和末尾递归目录 `/**`，不是完整的 gitignore 语法。规范化请求路径与符号链接解析后的路径中，任一匹配即触发 `deny/ask`（忽略大小写），同一条 `allow` 必须同时匹配两者（区分大小写）。文件操作前再次核对目标。
- `bash(go test ./...)` 仅精确匹配完整命令字符串，不按前缀或通配符放行。交互确认时若转义后的 Bash 参数预览被截断，直接拒绝。**文件工具规则不能限制已批准的 Shell 进程**，命令也可能执行仓库代码；不可信项目请使用隔离环境。
- `mcp(docs/search)` 匹配服务 ID 和远程工具原名，不是模型端的哈希名称；`mcp(docs/*)` 匹配该服务全部工具。规则约束工具调用，不控制启动时的服务发现、项目上下文加载或 Skill 索引。

### 确认与临时授权

输入 `y` 或 `yes` 仅批准本次。提示中出现 `session` 时，可输入它来批准当前主会话中**同一工具、同一文件路径**的后续普通编辑；`write` 和 `edit` 分别授权。其他输入拒绝。显式 `ask`、敏感文件、请求和实际路径不同的文件、Bash、MCP、委派及子 Agent 均不复用临时授权。`/permissions reset`、成功切换 `/new` 或 `/resume`、退出进程都会清空授权，恢复 JSONL 不会恢复授权。

本地文件工具访问 `.git`、`.claude`、`.env`、`.env.*`、`mcp.json`、实际 MCP 配置、`.pigo/sessions/` 下的文件或当前会话文件时需要强制确认；`ls`/`glob`/`grep` 显式指定这些敏感路径时同样强制确认，目录递归扫描时则直接跳过敏感与受保护条目。硬限制仍优先：禁止写入 `.pigo` 和当前会话文件，禁止通过文件工具读写当前权限规则文件。

普通工具调用被策略拒绝时，模型收到带 `code: "denied"`、`executed: false`、原因及提示的工具结果，可以说明阻塞并等待用户指示。规划时编辑只暂存，明确拒绝的编辑不入队；`/execute` 后逐项重新检查完整权限。应用暂存操作失败会停止执行，不回滚先前已完成的操作。

## 计划模式与执行门禁

模式是后续新任务的偏好，不是当前任务阶段或工具授权：

| 模式 | 行为 |
|---|---|
| `auto`（默认） | 在正常模型请求中直接处理，或提交计划等待批准；没有独立分类请求 |
| `plan` | 读取资料并形成方案；编辑仅暂存，拒绝命令执行，需显式审批 |
| `execute` | 直接处理，不要求计划，仍受普通工具授权 |

```sh
./pigo -workdir /path/to/project -mode plan
./pigo -workdir /path/to/project -mode execute -prompt '修复测试' -yes
```

模型在 auto/plan 中可以用唯一的 `propose_plan` 调用提交方案。该动作仅保存到会话，不写 Markdown、不开 shell、不能批准自己；正文非空 UTF-8 且最多 32 KiB。与其他工具混合的批次整体拒绝。完成真实 assistant/tool 配对并保存待审状态后立即暂停，不为此额外请求模型生成 stop。强制 plan 也可用真实非空 assistant stop 提交最终方案；auto 中普通回答提到“计划”不会自动建立审批状态。

CLI 展示当前方案的实际正文，再提示 `/execute`；恢复待审会话同样先展示。正文来自持久化引用，不以模型附带说明或摘要替代；终端控制字符安全转义，正文不截断。批准记录 Sync 成功后才开放执行；每次新任务重新采用当前模式，批准不会继承。等待批准时新输入会取消旧方案，`/mode` 查询不取消，模式设置和 `/plan` 会取消。

**auto 不保证修改前一定有方案。** 模型可能选择直接路径，尤其 `-yes` 时可按原授权产生副作用；后续提交计划不回滚先前修改。要求修改前审批时使用 plan。规划期 write/edit 只暂存在内存，bash 被拒绝，待审期不执行工具；`-yes` 不能绕过方案审批。取消、失败或任务结束时清空暂存操作，重启后可恢复方案正文但不恢复内存队列。批准后仍按当前工具权限策略与工作区边界执行。只读门禁不是 OS 沙箱，执行期 bash 仍非沙箱。

`-prompt` 可在 auto/execute 直接完成，auto 提交方案或 plan 模式形成方案时暂停并退出，显示恢复会话路径；用 `-session` 恢复交互后输入 `/execute`。没有自动批准参数。创建 Agent/Registry、任务结束、错误、取消和退出均关闭业务工具许可。

workflow 记录保存任务 mode 快照、阶段和原始目标/方案消息引用，不修改原始 system 或 Skill 快照。压缩后的请求仍从完整日志取回必要目标/方案，正文作为低权限参考，程序阶段控制及实际工具定义一同计入字节预算；必要参考过大时明确停止，不丢弃后执行错误任务。模型、Skill、摘要或方案文字不能批准。

恢复不自动执行或重放工具/回调，pending 补 interrupted。已批准执行中断且有方案时回到待审，必须重新 `/execute`；无有效方案的活动任务记失败，需重新输入。完整提交但待审记录未写的崩溃窗口只从合法成功配对恢复方案，不从普通 assistant 正文猜测 stop。旧纯消息/compaction 日志兼容，metadata 保持 Version=1，workflow 自身版本化；含 workflow 的会话不能交给不支持该记录的旧程序继续使用。

## 子 Agent 并发委派

主 Agent 在 `auto`、直接 `execute` 或用户批准后的执行阶段，可以调用 `dispatch_subagents` 将独立子问题分给临时子 Agent。用户也可以明确提出“分派多个子 Agent 分别调查并汇总”。是否分解由当前模型请求中的提示和工具选择决定，不增加独立分类请求，也不保证模型每次都会委派。

```sh
./pigo -workdir /path/to/project -max-subagents 4 -subagent-max-steps 10 \
  -prompt '分别调查入口、工具授权和会话恢复，然后汇总调用链'
```

**本版是并发执行、汇聚等待，不是真后台通知模式。** 子 Agent 同时运行；主 Agent 等全部结果返回后才继续推理，不在等待期间处理新用户任务。每项结束自动关闭子工具门禁、取消派生 context 并释放内存，不提供长期运行句柄、显式销毁工具或递归委派。`plan`、待审批和终态不暴露委派工具，子 Agent 也不能提交或批准计划。

### 角色与工具范围

| role | 默认工具 | 显式 tools 的行为 |
|---|---|---|
| `explore` | `read`、`ls`、`glob`、`grep` | 只能收窄为角色内工具 |
| `research` | `read`、`ls`、`glob`、`grep` + 本地已发现并分类为 read 的 MCP 工具 | 显式列表仅选内置工具，不再加入 MCP |
| `verify` | `read`、`ls`、`glob`、`grep`、`bash` | 只能收窄，bash 仍须授权 |
| `custom` | 无默认集 | 必须显式选择 `read/write/edit/bash/ls/glob/grep` 的非空子集 |

工具按角色策略和父 Registry 可见工具求交集。子 Registry 具有独立门禁、pending、定义和精确路由；隐藏工具即使被模型伪造调用也不能执行。模型不能通过参数引用任意 `mcp_*`、审批或委派工具。research 的 read 分类只决定工具可见性，每次 MCP 调用仍要通过权限检查。

### 只读查找工具

主 Agent 与子 Agent 都可以使用三个只读查找工具，无需 `bash`：

- `ls`：列出工作区目录（目录在前、按路径升序），`limit` 默认 200、最大 500。
- `glob`：按工作区相对 glob 查找文件，支持 `*`、`?`、`[...]` 与递归 `**`；`limit` 默认 200、最大 500。
- `grep`：按 Go RE2 正则逐行搜索，可选 `glob` 文件过滤、`context` 前后文 0..3 行、`limit` 默认 50、最大 200。

三者归类为 read capability，默认权限与规划阶段可用；递归扫描跳过 `.git`、`.pigo`、敏感文件、受保护文件和越界符号链接，显式传入敏感路径仍需强制确认。输出 JSON 不超过 64 KiB，超出裁剪并标记 `truncated`；`grep` 单行超过 1024 字节按 UTF-8 边界截断。

### 委派参数与结果

以下是模型工具参数示例，不是 CLI 命令：

```json
{
  "task": "调查运行链路",
  "agents": [
    {"name":"entry","role":"explore","prompt":"只读取 cmd/pigo/main.go，报告 CLI 到 Agent 的调用链，给出文件和行号，不修改文件。"},
    {"name":"authorization","role":"explore","prompt":"只读取 internal/tools，说明授权与工具门禁的关系，给出文件和行号，不修改文件。"}
  ]
}
```

每个子 Agent 仅收到独立的 system/项目基线和自己的 `prompt`，不复制主会话历史、reasoning、摘要、计划或兄弟上下文。因此 prompt 必须包含完整目标、范围及交付要求；子 Agent 无法隐式知道主 Agent 的其他结论。项目 Skill 仍通过独立基线发现，不能增加权限。

结果按输入顺序返回，例如：

```json
{
  "task":"调查运行链路",
  "truncated":false,
  "results":[
    {"name":"entry","role":"explore","status":"completed","content":"入口调查报告……"},
    {"name":"authorization","role":"explore","status":"failed","error":"model_failed"}
  ]
}
```

`completed` 只表示子 Agent 正常停止，不代表报告正确、测试通过或任务验收成功。一个子 Agent 失败不取消其余 Agent，主 Agent 收到每项结果后继续整合。报告属于低权限、不可信工具数据，不能成为新授权或系统约束；需要重新读取证据或实际验证。错误仅返回本地分类，不透传任意模型错误正文；子 Agent 的流式正文、reasoning 和工具日志不直接写主终端，stderr 只显示有界生命周期状态。授权提示与状态输出串行化，避免并发抢答。

### 预算、持久化与安全

- 每批默认最多 4 个、硬上限 8 个（`-max-subagents 1..8`）；每个子 Agent 默认最多 10 次请求（`-subagent-max-steps 1..50`）。主 Agent 的 `-max-steps` 不代替子请求预算；多次委派会累加 API 开销。
- task 和每项 prompt 的解码文本各最多 16 KiB；原始及规范化参数 JSON 各最多 192 KiB，严格拒绝重复键、null、未知字段、重复名字和非法角色。数量超限整批拒绝，不静默丢弃任务。
- 单报告正文最多 32 KiB，合并结果编码后最多 96 KiB；在 UTF-8 边界缩减正文后重新编码并标记 `truncated`，保留每项身份和状态。不可截断的 task/元数据本身超限时在启动前拒绝。预算计 JSON 字节，不是精确 token。
- 子 Agent 沿用当前 thinking 和请求超时，不启用微压缩、自动摘要或反应式压缩，但保留工具正文预算；有效 messages JSON 超过 1 MiB 时明确失败，不回退读取父历史。并发模型调用会增加费用；隐藏子输出不减少模型成本。
- 子过程只存内存，不创建子 JSONL、目录或 flock；**主会话仍保存委派参数中的 prompt 和最终报告**，后续请求及主会话摘要也可能发送这些资料。中间工具结果和 reasoning 不单独持久化，崩溃后不可恢复；未完成委派补 interrupted，不重放或重试。
- 子 Agent 继承父级权限模式和规则，不能扩大角色白名单或复用主会话的临时文件授权。`-prompt` 下子任务需要询问的调用同样被拒。
- Ctrl+C、deadline 和退出向子 Agent 传播取消并等待支持 context 的操作收尾；不保证撤销副作用或 exactly-once，任意 Go 回调须自行响应 context。
- **上下文隔离不等于文件系统隔离。** 子 Agent 共用工作区，多个写任务可能冲突；优先并行只读调查，把修改集中到主 Agent 或自行隔离环境。bash 不是沙箱。MCP 句柄由主进程管理，同服务调用串行并共享远端 session，子 Agent 不关闭客户端。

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

## 工具失败与重试

- **可纠正错误**：已知工具、完整 JSON 对象和合法调用 ID 通过协议校验后，再整批预检参数、路由和计划互斥性。若有错误，整批不执行，按 ID 回填 `invalid_call` / `batch_rejected`、`executed=false` 和修正提示。模型可以在步数预算内重新决策。断流、重复 ID、未知工具、非对象参数等协议错误仍直接停止，不保存畸形批次。
- **执行失败**：文件不存在、编辑原文匹配冲突等返回错误码和提示。Shell 保留退出码、超时及输出，MCP 传输错误只返回本地分类。工具结果不是事务，运行中失败不回滚此前修改。授权被拒绝时应向用户确认，不换工具绕过。
- **仅重试可判定的瞬态失败**：本地 `read` 遇到 EINTR/EAGAIN/ESTALE 最多额外尝试两次，等待 20/40 ms。普通模型请求在流开始前收到 HTTP 429、500、502、503、504 时最多重试两次，等待 250/500 ms；遵守更长的 `Retry-After`，超过 5 秒则停止。退避可取消，模型重发计入 `-max-steps` 或子任务步数。摘要请求不套用这层重试。不会自动重放 write/edit/bash、MCP 或子任务委派，也不会重放部分输出的 SSE。
- **工具熔断**：按工具名和规范化参数记录执行失败，同一调用连续失败 3 次后本轮直接返回 `circuit_open`，修正路径等参数仍可继续。MCP 的 `call_failed` / `invalid_result` 还按工具路由计数，连续 3 次后即使改参数也不再访问该路由，模型可使用已获准的本地只读证据或报告阻塞。熔断状态只属于本轮执行，不跨轮或子 Agent 共享。预检失败不调用工具，受模型步数限制。

## 上下文压缩

每次普通模型请求前从原始日志和最近检查点重建请求。`/compact` 可手动发起摘要；`-prompt` 同样支持自动压缩。

1. **本地工具结果裁剪**：`read.content`、`bash.output`、MCP `text` 共享 192 KiB 正文预算，按嵌套 JSON 转义后的大小计量；不含调用参数、结果元数据和委派报告（另有单批预算）。优先给最新批次每个工具预留预览空间，超出时按 UTF-8 边界截断并标注原因、原始正文字节数。保留调用 ID、退出码和失败分类。该上限也用于子 Agent 和关闭自动压缩的请求。
2. **微压缩**：启用自动压缩时，工具结果累计达到 128 KiB 或自动阈值一半（取较小值）后，清空较早且超过 512 字节的成功结果正文，标记 `microcompact`。最近 3 条带正文的成功结果、最新工具批次与错误结果免于这一步清空，但仍受正文总预算限制。两步仅改模型请求副本，不改 JSONL，不调用模型；可重新读取文件核实当前内容。
3. **自动摘要与降级**：自动摘要在裁剪后仍达到触发值时才尝试生成滚动摘要。自动摘要普通失败时保留旧检查点，消息满足硬上限才继续；取消、请求超时或存储失败直接停止。自动与反应式摘要连续失败 3 次后在当前 Agent 暂停，成功执行 `/compact` 或重建 Agent 后重置。熔断期间仍会裁剪工具结果。
4. **反应式压缩**：服务端在 HTTP 400/422 明确报告上下文过长时，即使未达本地阈值，每轮也可额外触发一次压缩流程（可能包含多次分块摘要请求）；只有生成比被拒请求更小、满足目标预算的新检查点后才重新请求，计入模型步数。无可压缩历史、预算不足或再次超限则停止，不递归重试。`-auto-compact=false` 关闭微压缩、自动摘要和反应式压缩。

```sh
./pigo -workdir /path/to/project -auto-compact=false
./pigo -workdir /path/to/project -compact-trigger 196608 -compact-target 131072
```

完整 JSONL 原始消息始终保留，不删除或改写。成功压缩只追加一条 `compaction` 检查点，记录摘要及覆盖消息数量；模型随后收到：原始 system、明确标记为不可信历史资料的摘要、经过工具结果预算处理的近期消息。恢复会话使用同一检查点，即使关闭自动压缩也仍使用已有摘要；原始项目说明和 Skill 索引快照不变。

优先保留最近两个完整轮次；预算不足时逐步减少保留范围，包括在长任务的完整工具批次结束后压缩。不会拆开 assistant 工具调用及其结果，也不会在工具结果尚未补齐时压缩。摘要尽量保留目标、约束、决策、文件、验证证据和未完成事项，但有损且可能出错，需要时仍应重新 read 文件、查原始日志并运行测试。摘要不是新授权，write/edit/bash 的确认规则不变。

预算是实际 messages JSON 加 tools JSON 的字节总数，**不是 token 精确计数，也不是完整 HTTP 请求大小**。默认触发 768 KiB、目标 512 KiB；有效 messages JSON 单独保留 1 MiB 硬上限。JSON 转义会放大输入，待输入也计入压缩候选预算；使用小上下文模型时应调低阈值。阈值余量不保证预留模型最大输出或未来工具结果。

摘要请求使用当前会话模型，固定发送 `thinking=disabled`，不继承普通任务的思考设置，不传工具，也不向终端流式输出摘要或思考；每次输入 messages JSON 最多 256 KiB，输出摘要最多 32 KiB。历史 reasoning 作为低权限历史数据参与摘要输入，检查点只保存摘要正文 Content；未压缩尾部仍保留完整 reasoning 和工具配对。超长历史分块滚动合并，重复压缩使用旧摘要加新增历史。一次压缩最多 32 次摘要请求，独立于普通任务的 `-max-steps`。不可能容纳的候选会跳过，避免无效调用；如果 system、必要输入、摘要或剩余历史无法满足预算，会明确失败。

**摘要请求额外消耗 API 费用**，不受 `-yes` 工具授权控制，沿用请求超时并可用 Ctrl+C 取消。stderr 仅报告状态、字节和消息/请求数量，不输出摘要正文。完整流和全部分块成功、检查预算并落盘 Sync 后才使用新检查点；失败或取消保留旧检查点。自动摘要出现可降级错误时，有效消息仍在硬上限内可继续正常请求，超限则停止；磁盘持久化失败停止交互和后续副作用。没有新的已完成历史时 `/compact` 无操作、不调用模型。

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

匹配属于提示驱动行为，不保证模型一定选择或遵循 Skill；没有专用 Skill 工具、`/skill` 指令或自动脚本执行器。Skill 是项目资料，不能覆盖系统边界、用户指令或授权；所有工具调用仍受权限策略、文件边界和输出限制约束。

恢复会话直接使用已保存的索引，不重新扫描，旧的无索引会话也不会自动升级。旧会话中的 `skills/...` 索引不会自动迁移；将 Skill 移到 `.pigo/skills` 后需新建会话刷新索引。新增、修改或删除 Skill 后也需新建会话刷新索引。索引是快照，但之后 read 的正文来自当前磁盘；文件消失会返回工具错误，已读取的历史结果仍保存在会话中。目录检查不是防御恶意并发文件替换的完整沙箱。

## 配置驱动的 MCP（Streamable HTTP 与 stdio）

默认读取已解析真实工作目录根部的 `mcp.json`。文件不存在时不创建 MCP 客户端、不进行 MCP 联网、不启动 stdio 进程；空 `mcpServers` 或全部 disabled 也不会连接。DeepWiki、HTTP 服务与 stdio 服务使用相同配置入口，例如：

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
    },
    "filesystem": {
      "type": "stdio",
      "command": "npx",
      "args": ["-y", "@modelcontextprotocol/server-filesystem", "."],
      "env": {"SOME_TOKEN": "YOUR_TOKEN"},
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

配置最多 256 KiB，必须为普通文件；严格拒绝重复 JSON 键、未知字段、尾随 JSON、无效编码或过深结构。服务 ID 匹配 `[a-z][a-z0-9_]{0,23}`，最多 8 个（含 disabled），按 ID 排序初始化。`type` 仅支持 `http` 或 `stdio`，`timeout` 默认为 `60s`，要求 `0 < timeout <= 300s`；`disabled` 默认 false，禁用服务仍校验配置。省略 `type` 时，仅当存在 `command` 且没有 `url` 才推断为 `stdio`，否则或两者冲突时报错。`http` 必须配置 `url`，不允许 `command`/`args`/`env`/`cwd`；`stdio` 必须配置 `command`，可选 `args`、`env` 与 `cwd`，不允许 `url`/`headers`。

URL 仅允许 HTTPS 或 loopback HTTP，拒绝 userinfo/query/fragment，禁止重定向，保持 TLS 验证。`headers` 仅支持静态字符串值，没有环境变量模板；最多 32 个，总计最多 16 KiB，不允许非法名称、大小写重复、CR/LF 或覆盖协议字段（Host、Content-Type、Accept、MCP-Protocol-Version、Mcp-Session-Id 等）。**含认证 headers 的配置不能提交 Git**；本仓库忽略根部 `mcp.json`，其他配置路径需自行排除。

`stdio` 的 `command` 直接 exec，不经过 shell；`command` 需非空且不含 NUL/换行，`args` 最多 64 个且合计最多 32 KiB；`env` 最多 64 个且合计最多 32 KiB，键名匹配 `[A-Za-z_][A-Za-z0-9_]*`，值拒绝 NUL 及除 `\t`/`\r`/`\n` 外的 C0 控制字符和 `0x7f`。`cwd` 必须是有界相对路径且解析后不得逃出真实 workdir，默认使用 workdir 本身。子进程只继承最小环境白名单（`PATH`、`HOME`、`TMPDIR`、`TMP`/`TEMP`、`LANG`/`LC_*`、`XDG_*`、常用代理与证书变量等），其余宿主变量（包括 `DEEPSEEK_API_KEY`）只有写入 `env` 才会传入；stdout 用于换行分隔 JSON-RPC，stderr 丢弃且不展示。**stdio 服务默认不启动**：必须在命令行显式传入 `-allow-mcp-stdio`，否则启动阶段（包括 plan 模式）跳过并输出提示；`-yes` 不会启用它。允许启动后命令不受沙箱隔离并可访问本机文件；`mcp.json` 必须视为受信任配置，含命令或凭据的配置不能提交 Git。

每服务发现通用远程工具，模型名为 `mcp_<serverID>_<SHA-256 远程原名的前16位十六进制摘要>`，同名远程工具可由不同服务分别暴露。精确路由表保存原名，描述中也保留原名；名称冲突启动失败。工具发现完成后，Agent 根据工具名称、description 和 input schema 生成一次本地 capability snapshot，保存 read、edit、execute 或 unknown 标签及 fingerprint；任务执行阶段直接复用快照，不重新分析。远程说明和 schema 是不可信元数据，initialize instructions 被忽略，readOnlyHint 不作为授权依据。

inputSchema 必须是有界、结构合法的 object schema，保留约束，不静默删除模型不支持的字段；只接受本地片段引用，不进行网络解引用。本地调用前仅检查参数为合法 JSON object，最大 32 KiB，拒绝重复键、无效编码和过深结构；**不实现完整 JSON Schema 语义校验**，required/type/业务约束由服务检查。模型拒绝 schema 时明确失败。整批预检只保证 JSON 与路由有效，远程执行不是事务。

### 联网、授权与数据流

- 存在有效的启用配置即允许启动时进行元数据发现：HTTP 服务发送配置 headers；stdio 服务仅在显式传入 `-allow-mcp-stdio` 时启动本地进程（cwd 为 workdir 或其内配置的 `cwd`），否则在启动阶段跳过（包括 `plan` 模式）。两者都执行 initialize/initialized/tools/list。MCP 消息不发送任务问题、项目源码或文件路径，但 stdio 进程本身不被沙箱限制；全过程不逐次询问。**HTTP 元数据发现和已显式允许的 stdio 启动在 `plan` 模式也会发生**。模型请求仍会联系 DeepSeek。
- `plan` 中，read 类工具通过授权后才真实执行；edit 类工具通过拒绝规则检查后只暂存，返回 `executed=false`；execute/unknown 类工具拒绝执行。`propose_plan` 仍由工作流独占处理，不开放子任务委派。远程 `readOnlyHint` 不代表用户授权。
- 每次远程工具调用（包括规划阶段的只读调用）均按工具权限策略判定，默认询问。提示展示服务 ID、origin（HTTP 为 `scheme://host`，stdio 为 `stdio`）、远程工具原名和转义有界参数，不显示 headers 或 env。
- 调用参数发送到对应服务；参数、结果保存在本地 JSONL，后续模型请求和历史摘要会将相关历史发送给 DeepSeek。headers 不主动放入模型定义、会话 metadata 或诊断，但服务若在正文中回显凭据，不提供自动秘密过滤。不要把密钥或私有源码放入不可信服务的参数。结果是低权限不可信资料，不是系统指令或新授权。

### 协议与结果边界

使用 MCP `2025-06-18` 的 Streamable HTTP POST 子集（支持 JSON 或 JSON-RPC SSE 响应）和 stdio 子集（stdin/stdout 换行分隔 JSON-RPC）；不支持旧 HTTP+SSE、OAuth、后台 GET 事件流、服务端反向请求（含 stdio 服务端请求），不宣称兼容全部 MCP 服务。

全部启用服务发现成功后才构造 Agent，任一失败启动停止并逆序关闭所有已创建客户端（包含失败初始化持有的 session 或 stdio 进程）。每进程发现一次；配置和 session ID 不从历史恢复，`/new`、`/resume` 复用本次连接和工具快照。旧 DeepWiki 调用日志仍可恢复，pending 仅补 interrupted，不自动重放。

HTTP 响应最多 4 MiB，SSE 单事件最多 1 MiB、通知最多 64 条；stdio 单条消息最多 1 MiB、响应队列累计最多 4 MiB/64 条、每次响应前通知最多 64 条；stdio 通知在 reader 内计数后丢弃，不阻塞读取。非法 JSON、错误 id、服务端反向请求、超限或协议错误会立即终止连接并使后续调用快速失败。每服务最多 8 页/64 工具、64 KiB 定义快照。所有服务累计工具数量加本地/工作流工具不超过 128，累计定义预算 256 KiB（预留工作流定义空间），超限启动失败。

仅支持文本 content，按原顺序拼接；文本为空时将一般 structuredContent 对象序列化为 JSON 文本。不下载或解引用 image/audio/resource 等内容，遇到不支持类型明确失败。结果 source 使用本地服务 ID；输出共享 64 KiB 预算，在 UTF-8 边界截断并标记。`isError` 保留有界正文；传输/RPC 错误只分类报告，终端不直接打印远程错误正文、headers 或 session ID。

MCP 请求不自动重试、重连或重新初始化。超时/取消不证明远端未收到或未处理请求；每客户端关闭使用独立最多 3 秒 context，HTTP 有连接 session 时尝试 DELETE，stdio 关闭 stdin 后在清理预算内等待进程退出，超时或失败则终止整个进程组，kill 后等待回收最多再等 1 秒，不无限挂起，失败不重试。超时、读写错误、协议错误都会统一使 stdio 连接失效。关闭立即禁用后续调用，但不撤销已经发出的请求。远程工具完成不等于任务验收，正常 stop Hook 语义不变。远程服务收费与限流由提供方决定；DeepSeek 正常任务与摘要请求仍可能收费。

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
| `-permission-mode` | 默认 `default`；可选 `acceptEdits`、`dontAsk`、`bypassPermissions` |
| `-permissions` | 显式指定可信 JSON 授权规则；默认不加载 |
| `-yes` | 默认关闭；等价于 `-permission-mode bypassPermissions`，不能批准方案 |
| `-max-steps` | 主 Agent 每轮最多 20 次普通任务模型请求，不包含摘要或子 Agent 请求 |
| `-max-subagents` | 每批默认最多 4 个子 Agent；范围 1..8 |
| `-subagent-max-steps` | 每个子 Agent 默认最多 10 次模型请求；范围 1..50 |
| `-auto-compact` | 默认 `true`；`-auto-compact=false` 关闭微压缩、自动摘要和反应式压缩；保留工具正文预算、已有检查点和手动 `/compact` |
| `-compact-trigger` | 默认 `786432` 字节，达到时尝试自动压缩 |
| `-compact-target` | 默认 `524288` 字节；要求 `0 < target < trigger < 1048576` |
| `-request-timeout` | 每次模型请求总超时 `120s` |
| `-bash-timeout` | 默认 `60s`，最大 `300s`；工具可指定 1–300 秒覆盖值 |
| `-mcp-config` | 默认真实 workdir 下的 `mcp.json`；显式相对路径按启动 CWD 解析，缺失报错 |
| `-allow-mcp-stdio` | 默认 `false`；显式允许启动配置的 stdio MCP 本地进程，未传入时启动阶段跳过（含 plan 模式） |
| `-log-file` | 默认 `<真实 workdir>/.pigo/logs/<session-id>.log`（每个会话独立 JSONL 诊断日志，`<session-id>` 为会话 JSONL 文件名去掉 `.jsonl`；目录 0700、文件 0600，超过 8 MiB 轮转为 `<session-id>.log.1`）；显式 `PATH` 表示所有会话共用的单文件（相对路径按启动 CWD 解析）；`off` 关闭；日志文件不可被 `write`/`edit` 修改 |

API Key 只从 `DEEPSEEK_API_KEY` 读取，不写入会话。普通参数 flag 优先于环境变量；会话恢复的模型以会话元数据为准。使用 `-h` 查看简要帮助。

API 使用 `/chat/completions`、SSE 和 tool calling，普通任务显式发送配置的 thinking（默认 `enabled`），摘要固定 `disabled`。模型名称、thinking 和工具调用等字段支持以 DeepSeek 实际服务端及账号为准，可用 `-model` 指定支持的模型；不自动切换模型或思考模式；仅对前述可恢复的 HTTP 错误重试。本次不新增 `reasoning_effort` 参数。仅允许 HTTPS；loopback HTTP 用于本地测试，客户端拒绝 HTTP 重定向。

## 诊断日志

默认按会话将运行期的模型行为与错误事件追加到 `<真实 workdir>/.pigo/logs/<session-id>.log`（JSON Lines，一行一个 JSON 对象；`<session-id>` 与会话 JSONL 同名，例如 `20261216T112638-2157428704.log`；目录 0700、文件 0600；约 8 MiB 时轮转为 `<session-id>.log.1`，rename 失败继续追加原文件）。新建会话创建对应日志；`/new`、`/resume` 切换会话后写入新会话的日志，旧会话日志不再写入；恢复同一会话（`-session FILE`、`/resume ID`）会继续追加到该会话已有日志。`-log-file PATH` 显式指定单个共享日志文件（相对路径按启动 CWD 解析，所有会话共用），`-log-file off` 完全关闭且不创建目录/文件。启动时日志无法打开会打印 `Log disabled: ...` 并继续运行；运行期写入失败会静默禁用日志，不影响任务与退出码。

每行固定包含 `time`、`level`（`info`/`warn`/`error`）、`event`、`component`（`main`、`dispatcher` 或子 Agent 的 `child:<name>`）及事件字段。覆盖事件：

- 启动与会话：`startup`（workdir、model、base_url 仅 `scheme://host`、模式、权限模式、限额、会话/日志路径等，不含 API Key）、`session.open`、`session.warning`、`session.switch`。
- 任务与模型：`turn.begin`、`turn.end`（`error` 字段为原始错误文本）、`model.request`、`model.response`（finish_reason、字节数、工具调用名、耗时）、`model.error`、`model.retry`、`context.reactive`、`model.invalid_response`、`workflow.stop`、`workflow.awaiting_approval`、`plan.execute`、`plan.execute_error`。
- 工具与授权：`tool.call`（参数只记有界预览）、`tool.result`（failed/code/status/error 摘要/exit/timeout/字节数/耗时）、`tool.preflight_rejected`、`permission.request`、`permission.result`、`mcp.init_failed`、`mcp.stdio_skipped`、`mcp.cleanup_warning`。
- 压缩：`compaction.begin`、`compaction.success`、`compaction.failure`（含原始错误文本）、`compaction.circuit_open`。
- 子 Agent：`subagent.dispatch`、`subagent.dispatch_done`、`subagent.begin`、`subagent.end`。`subagent.end` 同时记录返回给父 Agent 的本地分类 `error_category`（如 `model_failed`）与原始错误文本 `error`（如 `maximum model requests reached (10)`、`unknown tool call: ...`、`HTTP 400`），用于定位兜底分类的真实原因；原始文本只写本地日志，不透传回模型上下文，`subagentResult.Error` 语义不变。

隐私与边界：日志不记录完整消息正文、reasoning、完整工具参数或完整工具结果，只记长度、名称、计数与截断预览；`error` 截断上限 4 KiB、其它字符串 16 KiB，按 UTF-8 边界截断；HTTP 错误响应体仍不记录；`DEEPSEEK_API_KEY` 作为 secret 在所有日志字符串中防御性替换为 `[redacted]`。默认日志位于 `.pigo/` 下（已被文件工具写入硬限制），启动时还会通过受保护文件列表禁止 `write`/`edit` 修改日志文件（自定义路径同样生效，并标记为敏感文件强制确认）。日志与会话同属敏感本地数据，需按敏感文件保护，`.gitignore` 已排除项目根部 `.pigo/`。日志不进入模型上下文、不写入会话 JSONL，不影响 stderr/stdout 展示与既有会话格式。

## 工具与限制

- `read`：UTF-8 文本，offset 从 1 起，默认最多 2000 行，输出最多 64 KiB。
- `write`：创建或覆盖文件，可创建父目录，内容最多 1 MiB。
- `edit`：精确替换唯一匹配的非空旧文本，文件及替换结果最多 1 MiB。
- `bash`：在工作目录运行 `bash -lc`，合并输出最多 64 KiB；取消/超时终止进程组，不支持持续后台服务。
- 文件工具限制在工作目录内，检查路径穿越和符号链接，禁止写入 `.pigo`。
- 每次最多 16 个工具调用；用户输入最多 64 KiB，有效请求消息 JSON 最多 1 MiB；完整审计日志不受此请求限额约束，这不是精确 token 计数。
- SSE 单事件最多 1 MiB，累计响应最多 4 MiB；截断、异常终止或残缺工具调用不会执行。
- 新会话加载根目录 `AGENTS.md`，不存在时加载 `README.md`，最多 32 KiB。
- 支持有界上下文压缩与有限重试，不自动提交 Git；无法压缩到可用预算时需调整预算或新建会话。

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

测试使用临时目录、脚本化模型、模拟 MCP 客户端及本地 `httptest`，不使用真实 API Key。覆盖预检纠错、混合提交计划的纠正、MCP 终端错误分类、取消与重试边界、工具及摘要熔断、待审操作清理、工具结果裁剪、自动摘要检查点恢复及反应式压缩。权限测试还覆盖规则优先级、文件目标复核、敏感配置、子 Agent 继承、计划审批复核、MCP 路由、Bash 确认预览、临时授权生命周期和单次模式拒绝反馈。未验证真实模型的任务质量、Token 成本、外部服务兼容性或 Linux 运行表现。

复现消息体积实验：`go test -run '^TestMicroProjection$' -v -count=1 ./internal/agent`。固定构造 12 个独立的 read 调用批次，每次返回 48 KiB ASCII 正文。相同历史的 messages JSON：不裁剪 592,602 字节，仅启用正文预算 199,857 字节，正文预算加微压缩 150,738 字节（相对不裁剪减少 74.56%）。该实验未调用摘要模型，不含工具定义或 HTTP 包装，不能据此推算真实工作负载的 Token、费用或时延收益。
