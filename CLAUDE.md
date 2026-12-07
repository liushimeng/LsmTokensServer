# CLAUDE.md - LsmTokensServer 工程约束与代码规范（Claude Code 上下文）

> 供 Claude Code / Claude Agent 工具加载使用（当前版本 v2.0.78）。
> 通用 AI Agent 入口与 SubAgent 规则见 [`AGENTS.md`](AGENTS.md)；完整源码索引见 [`docs/开发指南/AGENT_INDEX.md`](docs/开发指南/AGENT_INDEX.md)。

## 1. 工程定位

LsmTokensServer 是开源 AI Tokens 代理与管理服务，前后端分离架构。

- 后端：`ServerGo/`（Go，按业务域分包）
- 前端：`ClientWeb/`（React + Vite，管理端/用户端双构建）
- 文档：`docs/`
- 脚本：`rebuild_restart_app.sh`

## 2. 必须遵守的规则

### 2.1 编译 / 启动必须走脚本
所有涉及编译、启动、重启的操作，必须且只能使用 `./rebuild_restart_app.sh`（不带任何参数）：
```bash
./rebuild_restart_app.sh                         # 完整重启（编译 + 运行）
```
禁止直接 `go build` 或 `nohup ./LsmTokensServer`。禁止带 `--build-only`、`--skip-web` 等参数（完整重启即可，脚本内部已处理前后端编译与服务启停）。

**⚠️ 服务中断规则（rebuild 会 kill 旧进程 + 重启新进程）**：
- rebuild 会**终止所有在线服务**（9101/29001/29000+29003/29002），中断窗口通常 **5–15 秒**。
- 前端 chunk hash 变化时，正在访问页面的浏览器会触发 404 → 主页面"全局错误监听"自动 `location.reload()`。
- **禁止在自动化测试循环、Agent 调用 API、用户登录使用页面期间调用 rebuild**。
- **同一阶段只允许一个 Agent 调用 rebuild**（并发 rebuild 会导致端口冲突与雪崩）。
- 完整规则、禁止场景、多 Agent 协调规则见 [`AGENTS.md`](AGENTS.md) §「rebuild_restart_app.sh 服务中断规则」。

### 2.2 端口规范
管理端 `9101`、AI 代理 `29000`（HTTP）/`29003`（HTTPS）、用户端 `29001`、MCP `29002`、爬虫 CDP `9222`（**按需启动**：服务启动后没有爬虫任务时该端口不监听、没有爬虫 Chrome 进程，属正常，见 §2.7）。

### 2.3 敏感信息严禁提交
以下文件/目录绝不能提交到 git（已在 `.gitignore` 中）：
- `LsmTokensServer.conf`（MySQL 密码、openClaw API Key 等）
- `server.crt` / `server.key`（TLS 证书私钥）
- `*.log`、二进制、pid 文件
- `go-web-debug-tool/`、`python-generate-image-tool/`（本地私有子模块）
- `node_modules/`、`ClientWeb/dist*/`

### 2.4 提交规范
- 中文 commit message，分阶段提交，格式：`阶段X：简要说明`
- 每阶段完成后必须保证 `go build ./...` 通过、`go test ./...` 全绿（新增测试用例）。

### 2.5 管理员/用户 Web 服务双构建隔离（阶段T/v2.0.57 起强制）
- **前端必须双构建**：`npm run build` 一条命令产出 `ClientWeb/dist-manager`（管理员 Web，`managerWebListenPort`）与 `ClientWeb/dist-user`（用户 Web，`userWebListenPort`）两套产物；`webserver` 按角色绑定目录，**禁止共享目录或跨目录回落**。
- **角色由构建期常量决定**：前端代码用 `__APP_ROLE__`（vite `define` 静态替换为 `'manager'`/`'user'`）判断角色，**禁止运行时嗅探端口/localStorage**。
- **用户端产物零管理代码**：管理员专属页面（`UserManage`、`ManagerLogin`）必须动态 `import()` 懒加载且经 `__APP_ROLE__ === 'manager'` 常量门控注册；管理接口调用（`UserManageInterface`、`ManagerLoginInterface` 等）同样门控，确保经 Rollup 死代码消除后 `dist-user` 不含任何管理端字样（构建后需 grep 复验）。
- 管理员 Web 为超级管理员权限（无需用户登录，走 `ManagerLoginInterface` + 管理端 JWT）；用户 Web 支持用户名+密码 / 模型名+API Key 登录，数据按用户/模型维度（JWT claims）过滤，无创建用户/模型能力，可配置本人路由。
- 方案详见 [`docs/项目迁移解决方案/管理员与用户Web服务双构建隔离升级方案_20260825.md`](docs/项目迁移解决方案/管理员与用户Web服务双构建隔离升级方案_20260825.md)。

### 2.6 安全红线（v2.0.56 全面安全加固起强制）
- **禁止硬编码密钥/密码/生产 IP**：JWT 密钥与管理端登录凭证只放 `LsmTokensServer.conf` 的 `security` 段（`jwtSecret`/`managerUserName`/`managerPassword`/`trustProxyHeaders`）；Python 分析脚本 DB 凭证走环境变量 `LSM_MYSQL_*`。
- **管理端（9101）所有业务接口必须经过 `api.ManagerAuthMiddleware`**：新接口在 `api.RegisterManagerAPIRoutes` 内注册即自动受保护；登录走 `/ManagerLoginInterface`。
- **用户密码只存 bcrypt 哈希**：写库前 `api.HashPassword`，校验 `api.VerifyPassword`（自动兼容旧明文并升级）。
- **接口响应禁止明文密码/完整手机号**：密码字段置空，手机号用 `api.MaskPhone`。
- **前端禁止持久化 API Key**："记住我"仅存模型名；对话历史 localStorage 上限 200 条 + 30 天过期。
- **API Key / JWT 密钥生成禁止时间戳降级**：`crypto/rand` 失败必须返回错误。
- `tmpPlan/`、`.env` 已加入 `.gitignore`，方案文档与本地密钥文件严禁入库。
- 完整规范见 [`docs/开发指南/SECURITY.md`](docs/开发指南/SECURITY.md)。

### 2.7 爬虫 Chrome 按需启动（阶段DF/v2.0.81 起强制）
- **没有爬虫任务就不保留爬虫 Chrome 进程**：`SpiderEngine.Start()` 只启动引擎（健康检查 / 孤儿清理循环），**禁止**在其中或任何服务启动路径拉起 Chrome。
- **需要浏览器的新路径必须先经 `engine.ensureBrowser()`**（`waitReady` / `dispatchCDPAction` 已接入）；直接使用 `engine.rootCtx` 的代码须保证此前调用过它。
- **空闲回收**：无在途爬虫任务且距最近一次任务满 `spiderIdleShutdownSec`（默认 600，下限 600 与 session TTL 对齐）自动停止 Chrome；新增长驻在途操作时用 `beginTask()`/`endTask()` 登记，否则可能被回收打断。
- **chromedp 上下文取消只走 `cancelCDPContextsLocked()`**：`chromedp.NewContext` 的 CancelFunc 同一代只能调用一次，第二次会永久阻塞并持有引擎锁。
- **禁止用 `os.NewFile(0, …)` 给子进程当输出**：`*os.File` 带 finalizer，对象被 GC 回收时会关掉服务进程的 fd 0，之后复用该 fd 的连接会被误关（`write: bad file descriptor`）。`exec.Cmd` 的 `Stdout`/`Stderr` 留 nil 即接到 `/dev/null`。
- **排查 `chrome` 进程**：`--user-data-dir=/tmp/lsm-spider-chrome` 才是本工程爬虫（父进程 `LsmTokensServer`）；其它 `user-data-dir` 的 headless Chrome 不是本工程的（多为 Agent 会话遗留的验收浏览器）。`/healthz` 在 Chrome 未拉起时返回 200 + `chrome_state=idle`，不是故障。
- 方案详见 [`docs/项目迁移解决方案/爬虫Chrome按需启动与空闲回收方案_20261125_160812.md`](docs/项目迁移解决方案/爬虫Chrome按需启动与空闲回收方案_20261125_160812.md)。

## 3. 代码结构速查

**后端 `ServerGo/` 业务域分包**（迁移已完成，旧单体文件全部按域拆分）：

| 包 | 职责 |
|---|---|
| `config/` | 配置加载（`LsmTokensServer.conf`） |
| `logger/` | 日志轮转 |
| `database/` + `models/` | DB 基础 + 业务模型 + 路由选择算法（与 cache 同包避免循环依赖） |
| `recognizer/` | agent / session / tool 识别 |
| `protocol/` | Anthropic↔OpenAI 协议转换 + SSE |
| `proxy/` | AI 代理转发 + 安全限流 |
| `api/` | REST 接口（用户端 + 管理端） |
| `spider/` | 爬虫 CDP + MCP 接口（同包避免循环依赖） |
| `websocket/` | WS 推送（ChatTotal 流式） |
| `system/` | 系统辅助（连通性 / git 信息 / 系统信息） |
| `webserver/` | SPA 静态托管 + API 路由挂载（双构建目录绑定，不再有 HTML 生成） |

**前端 `ClientWeb/`**：React + Vite 双构建；模块化页面范例 `src/pages/chat-analysis/`——ChatAnalysis 由单文件拆分为 `index.jsx` + `ChatAnalysisToolbar.jsx` + `InlineDetailRow.jsx` + `Detail{Header,Tabs,Body,Footer}.jsx` + `useChatAnalysis{Filters,Data}.js` + `constants.js` + 自检脚本 `agentToolFields.test.js`；详情展示为 DataTable 内联展开行（替代 Modal）。

**ChatAnalysis「Agent工具定义」**：列表列与详情块数据源均为交易表 `RequestTools` 字段（`request_tools`，请求体解析出的工具列表，逗号分隔）；详情块中该项独占一行、多行换行完整展示。

**Session 识别与合成（`ServerGo/recognizer/recognizer_session_id.go` + `ServerGo/proxy/server_http_ai_proxy_session.go` + `models/agent_algorithm_economic.go`）**：每个请求**只解析一次**会话（`resolveRequestSession`：原生识别 → 服务端合成 → `unknown_session_id` 占位），路由粘性与事务落库共用同一份结果——重复解析会让合成 Session 的连续请求计数翻倍。OpenAI 路径优先级为 Agent 工具级识别器（OpenClaw）→ WorkBuddy `X-Conversation-Id`（v2.0.79 阶段DD，UA 门控 + 长度 ≥10）→ Codex `x-codex-turn-metadata` → Grok 头 → 各 Agent 专用会话头（opencode/claude-code/aider/cline/cursor/copilot/kilo-code/windsurf）→ 通用 `X-Session-Id`/`Session-Id` → `metadata.user_id` 内嵌 JSON → `client_metadata` → `prompt_cache_key` → 顶层 `session_id`；Anthropic 路径为 Claude Code 头 / `anthropic-beta` session-id / 通用头 → `metadata.user_id` → 顶层。**识别失败时**：OpenAI 协议**一律**合成 `self_generate_*` session（v2.0.80 阶段DE，`ShouldSynthesizeSession`），Anthropic 协议仍按 `EconomicSyntheticSessionEligibleAgents` 白名单。合成 Session 缓存键为 `userName|modelName|agentName`，任一轮换条件命中即重新生成（新 Session 在 `SelectForSession` 重新哈希分配源站 → 会话级粘性 + 窗口级均衡）：空闲超时 `agentSessionIdleTimeoutMinutes`（默认 15 分钟）/ 绝对存活 `agentSyntheticSessionMaxMinutes`（默认 20 分钟）/ 连续请求数 `agentSyntheticSessionMaxRequests`（默认 120 次）。

**源站内容块兼容（`ServerGo/proxy/server_http_ai_proxy_block_compat.go` + `ServerGo/protocol/anthropic_mcp_block_compat.go`，阶段DJ）**：对话历史可能带有某个源站写入的专属内容块（智谱 GLM 内置服务端 MCP 工具的 `mcp_tool_use` / `mcp_tool_result`，Claude Code 会原样回放），会话因 429 故障转移到不认识它的源站（MiniMax）时会稳定 400，而 400 **不触发故障转移**，会话就此卡死。Anthropic 协议直连路径上：源站 4xx 错误体点名 MCP 块类型 → 记住「该源站拒绝 MCP 块」（按源站 ID 隔离，有效 1 小时）并把块降级为标准 `text` 块后在**同一源站**重试一次（不换源、不计源站失败）；记忆期内首次发送前就降级。**只对明确拒绝的源站执行**，原生支持的源站仍收到原始块。新增源站专属块类型时在 `protocol` 包补充降级规则与真实错误体样本，**不要**改 `IsFailoverError` 的 400 语义、不要在响应侧改写内容块；方案见 [`docs/项目迁移解决方案/Anthropic源站专属MCP内容块跨源站兼容方案_20261207_095416.md`](docs/项目迁移解决方案/Anthropic源站专属MCP内容块跨源站兼容方案_20261207_095416.md)。

**服务质量监控页（`ClientWeb/src/pages/service-quality/`）**：统计窗口 / 趋势窗口 / 趋势指标三组筛选按钮与「全模型逐时段明细表」折叠状态均以 localStorage 记忆（key 前缀 `lsm:serviceQuality:`，按角色 `manager`/`user` 隔离，记忆纯函数见 `prefs.js`）；方案见 [`docs/项目迁移解决方案/源站模型服务质量监控逐时段明细矩阵与筛选记忆方案_20261023_101030.md`](docs/项目迁移解决方案/源站模型服务质量监控逐时段明细矩阵与筛选记忆方案_20261023_101030.md)。

**DataTable 两套行内语义（勿混用）**：`collapsedIds + renderCollapsedRow` = 摘要行**替换**整行（AIRouteManage 紧凑摘要）；`expandedIds + renderExpandedRow` = 原数据行**保留**、详情在该行下方整行展开（ChatAnalysis 对话详情）。把展开集合传给 `collapsedIds` 会让数据行消失、收起入口不对称。

**对话详情「全屏」**：走 Element Fullscreen API（`shared/fullscreen.js` 适配层 + `shared/useFullscreen.js` 状态机），面板进入 top layer 铺满整屏；浏览器不支持或被 reject 时自动降级为页面内最大化。状态以 `document.fullscreenElement` 为唯一事实来源，原生全屏下**不要**注册 Esc 按键（交给浏览器退出）。

## 4. 工作流

1. 先读 `docs/项目迁移解决方案/` 对应阶段文档，确认设计。
2. 在对应包内实现/修改，保持包内自洽，减少跨包循环依赖。
3. 单元测试 + `go vet` 通过。
4. `./rebuild_restart_app.sh` 完整重启验证。
5. 中文 commit 提交。

## 5. 敏感配置获取

- 实际配置文件路径：工程根目录 `LsmTokensServer.conf`（勿提交）
- 脱敏模板：`LsmTokensServer.conf.example`

## 6. 本地私有 Python 工具（AI Agent 加载使用）

> 这些工具以本地私有子模块形式存在（gitlink 提交到本仓库，实体库位于本地 `/usr/local/git-local-repos/`，不开源）。
> AI Agent（Claude Code / Codex / OpenCode / pi / Hermes / OpenClaw）启动时会自动扫描项目根目录，结合本节说明即可加载。

### 6.1 python-generate-image-tool 快速用法

火山引擎方舟大模型图片生成 SDK：`ArkImageGenerator().generate_and_save(prompt, size, watermark=False)`；默认输出 `ImageOutput/{prefix}_{timestamp}_{seq:03d}.png`；最小像素 3,686,400；小图标先 `2048x2048` 生成再 `resize_image()` 二次缩放。

```bash
cd python-generate-image-tool
pip install -r requirements.txt
python -m pytest tests/ -v        # 单元测试（mock，不消耗 API 配额）
python test_generate_e2e.py       # 端到端测试（调用真实 API）
```

```python
from src import ArkImageGenerator

gen = ArkImageGenerator()
path = gen.generate_and_save(
    prompt="赛博朋克风格城市夜景，霓虹灯光",
    size="2560x1440",          # 默认；最小像素 3,686,400
    response_format="url",
    watermark=False,
    filename_prefix="cover",
)
```

- **API Key 加载优先级**（高→低）：环境变量 `ARK_API_KEY` > `.env` 中 `ARK_API_KEY` > 代码内置 `DEFAULT_API_KEY`（仓库已埋默认值，本机可直接调用）。
- **异常层级**：`ArkBaseError` → `ConfigError` / `ValidationError` / `ArkAPIError` / `NetworkError`，捕获基类即可统一处理。
- **Agent 调用约束**：模型固定 `doubao-seedream-5-0-pro-260628`（禁止修改）；HTTP 超时 120 秒；图片/音频/视频处理优先使用本机 `ffmpeg`。

## 7. SubAgent 角色定义与使用规则

统一维护在 [`AGENTS.md`](AGENTS.md)「SubAgent 角色定义与使用规则」：五类强制场景（Web 端游戏设计 / 服务器端游戏设计 / 产品设计 / 界面设计与图片生成 / 复杂功能测试与独立游戏产品），含触发条件、角色、系统词要点与四条使用原则（角色隔离、系统词定制、结果整合、并行优先）。Claude Code 同样适用。
