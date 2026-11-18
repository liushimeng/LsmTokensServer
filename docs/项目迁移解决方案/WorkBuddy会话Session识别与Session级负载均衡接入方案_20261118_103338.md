# WorkBuddy 会话 Session 识别与 Session 级负载均衡接入方案

- 版本：v2.0.79（阶段DD）
- 日期：2026-11-18
- 涉及包：`ServerGo/recognizer`、`ServerGo/models`
- 涉及文件：
  - `ServerGo/recognizer/recognizer_session_id.go`
  - `ServerGo/recognizer/recognizer_agent_name.go`
  - `ServerGo/models/agent_algorithm_economic.go`
  - `ServerGo/recognizer/v2079_workbuddy_session_test.go`（新增）
  - `ServerGo/models/v2079_workbuddy_agent_test.go`（新增）
  - `ServerGo/recognizer/recognizer_session_id_tool_test.go`（测试隔离修复）

---

## 1. 问题背景

生产库中 Agent 工具 `WorkBuddy` 共 **41 297** 条代理事务（`TAgentHttpTransactionDataItem_01`），
全部 `session_id = unknown_session_id`、`agent_tool_session_id = ''`，即**一个 Session ID 都没识别出来**。
后果：经济型算法无法走 Session 粘性路由，WorkBuddy 流量只能退化到
「知识问答随机挑源站」或「固定打第一个源站」，**无法参与 Session 级负载均衡**。

对比：`opencode` 共 2 077 条事务，`agent_tool_session_id` **100% 非空**（如 `ses_e17b2ef63ffebLjWK8aswmFS1d`），
粘性路由完全正常。

---

## 2. 现有 Session 识别机制全面分析

### 2.1 调用链

```
proxy/server_http_ai_proxy.go:391          → recognizer.RecognizeSessionIDWithSource(body, protocolType, headers)
proxy/server_http_ai_proxy_utils.go:301    → 同上（经济型算法选址用）
    └─ recognizer.RecognizeSessionID
         └─ sessionRecognizers[protocolType].Recognize(body, headers)
              ├─ openAISessionRecognizer
              └─ anthropicSessionRecognizer
```

落库：`session_id` = 生效值（识别 → 合成兜底 `self_generate_*` → `unknown_session_id` 占位）；
`agent_tool_session_id` = Agent 工具**原生**识别值（未识别为空串，用于统计 session 透传率）。

### 2.2 OpenAI 协议识别顺序（命中即返回）

| 顺序 | 来源 | 说明 |
|---|---|---|
| 1 | Agent 工具级识别器 | 按 UA 匹配注册表，目前仅 `OpenClaw`（UA 含 `OpenAI/JS`），从 system message 里取 `sessionId=` |
| 2 | `x-codex-turn-metadata` JSON 头 | Codex CLI 原生嵌套 JSON 头，取 `session_id` / `thread_id` |
| 3 | `x-grok-conv-id` / `x-grok-session-id` | Grok Build 专用头 |
| 4 | Agent 工具专用会话头 | `X-OpenCode-Session-Id`、`X-Aider-Session-Id`、`X-Continue-Session-Id`、`X-Cursor-Session-Id`、`X-Cline-Session-Id`、`X-Github-Copilot-Session-Id`、`X-Kilo-Code-Session-Id`、`X-Windsurf-Session-Id` |
| 5 | 通用会话头 | `X-Session-Id`、`Session-Id` |
| 6 | `metadata.user_id` 内嵌 JSON | `{"session_id":"..."}`，严格 JSON 失败时回退启发式扫描 `session_id`/`sessionId`/`conversation_id`/`thread_id` |
| 7 | `client_metadata.session_id` / `.thread_id` | Codex 系新型客户端 |
| 8 | 顶层 `prompt_cache_key` | 与 `client_metadata.session_id` 同值 |
| 9 | 顶层 `session_id` | 非标准客户端兜底 |

长度阈值统一为 `sessionIDMinHeaderLen = 10`（头来源）。

### 2.3 Anthropic 协议识别顺序

`X-Claude-Code-Session-Id` / `Claude-Code-Session-Id` → `anthropic-beta: ...; session-id=xxx` →
`X-Session-Id` / `X-Anthropic-Session-Id` → `metadata.user_id` 内嵌 JSON → 顶层 `session_id`。

### 2.4 opencode 为什么能识别出来

线上 opencode 请求头（实测样本）：

```
User-Agent: opencode/latest/2.3.0/cli
X-Opencode-Session-Id: ses_e17b2ef63ffebLjWK8aswmFS1d
X-Session-Id:           ses_e17b2ef63ffebLjWK8aswmFS1d
X-Opencode-Session:     ses_e17b2ef63ffebLjWK8aswmFS1d
X-Session-Affinity:     ses_e17b2ef63ffebLjWK8aswmFS1d
```

命中上表第 4 步（`X-OpenCode-Session-Id`）→ **原生识别**，`agent_tool_session_id` 与 `session_id` 同值。
**注意**：opencode 并不走「合成 session」路径——`EconomicSyntheticSessionEligibleAgents` 里的 `opencode`
只是「请求头缺失时」的兜底；线上 opencode 实际全部命中原生头识别。

### 2.5 WorkBuddy 为什么识别不出来

线上 WorkBuddy 请求头（实测样本，`X-Conversation-Id` 等为业务头）：

```
User-Agent: WorkBuddy/5.9.3 WorkBuddy/5.9.3 CLI/2.165.0
X-Client-Product: WorkBuddy
X-Ide-Type: WorkBuddy
X-Ide-Name: WorkBuddy
X-Conversation-Id:         c160f666-6411-4ef7-89c9-24b491b2fe1f   ← 对话级、稳定
X-Conversation-Request-Id: 01a1ec0bc0e276e4990f5fa32e2f7f20        ← 逐轮变化
X-Conversation-Message-Id: 01a1ec760fef731d8217643561fad6aa        ← 逐消息变化
X-Request-Id:              01a1ec760fef731d8217643561fad6aa        ← 逐请求变化
Acp-Connection-Id:         01a1ec0b-bb6a-76e1-8881-89567791f670    ← 连接级（51.8% 有）
X-User-Id:                 713801db-4f60-46fd-9fe6-1f33b35d6333
```

协议：`protocol_type = 2`（OpenAI），100%（41 297/41 297）。

**没有任何一个头命中上表 2.2 的识别清单**（既没有 `X-Session-Id`，也没有 `metadata.user_id` / `client_metadata` /
`prompt_cache_key` / 顶层 `session_id`），且 User-Agent 也不是 `OpenAI/JS`（OpenClaw 触发条件），
因此 `RecognizeSessionID` 返回空串。

### 2.6 识别失败后的降级链路（为何失去负载均衡）

`proxy/server_http_ai_proxy_utils.go:299-330`：

```
economicSessionID = RecognizeSessionIDWithSource(...).EffectiveSessionID   // = ""
  ↓ 未命中合成名单（WorkBuddy 不在 EconomicSyntheticSessionEligibleAgents）
IsKnowledgeBaseRequest(sessionID="", toolNames, agentName="WorkBuddy")
  ├─ toolNames == "" 且 agentName 不在高阶白名单 → true → KB 分支：随机挑源站（无粘性）
  └─ toolNames != ""（WorkBuddy body 带 tools）→ false → 兜底 selector.Select()
                                                            → 固定打第一个可用源站
```

两种降级都**没有 Session 粘性**，因此：
1. 同一对话的多轮请求会打到不同源站 → 破坏 prompt cache 命中、上游上下文连续性；
2. 流量分布无法按会话维度均衡。

日志实证：`LsmTokensServer.log` 中 105 行
`[ECONOMIC] Route N: KB request detected (ua="WorkBuddy/5.9.3 ...", agent="WorkBuddy"), will pick random endpoint`。

---

## 3. 方案

### 3.1 核心结论

WorkBuddy **自带对话级会话标识**：`X-Conversation-Id`（UUID）。
生产库近 3 000 条抽样统计：

| 头 | 覆盖率 | 语义 | 可否用于会话聚合 |
|---|---|---|---|
| `X-Conversation-Id` | **100%** | 对话级，同一对话多轮不变（25 个会话 / 3 000 请求） | ✅ |
| `X-Conversation-Request-Id` | 100% | 逐轮 | ❌ |
| `X-Conversation-Message-Id` | 100% | 逐消息 | ❌ |
| `X-Request-Id` / `X-Trace-Id` | 100% | 逐请求 | ❌ |
| `Acp-Connection-Id` | 51.8% | 连接级 | ❌ |

因此采用**原生识别**（而非合成 session），使 WorkBuddy 与 opencode 一样获得真正的会话粘性。

### 3.2 改动清单

1. **`recognizer/recognizer_session_id.go`**
   - 新增 `workBuddyUserAgentMarker = "workbuddy"`、`isWorkBuddyUserAgent(ua)`（大小写不敏感）。
   - 新增 `parseSessionIDFromWorkBuddyHeaders(headers)`：UA 命中 WorkBuddy 时取 `X-Conversation-Id`，
     长度需 ≥ `sessionIDMinHeaderLen`（10），否则返回空串交由合成兜底。
   - `openAISessionRecognizer.Recognize`：在所有通用头之前插入 WorkBuddy 专用头识别（步骤 2a）。
   - `anthropicSessionRecognizer.Recognize`：同样接入（WorkBuddy 亦存在走 Anthropic 端点的形态）。

2. **`recognizer/recognizer_agent_name.go`**
   - `knownAgentPrefixes` 增加 `"workbuddy": "WorkBuddy"`，
     规范名沿用线上历史数据的 `WorkBuddy`（41 297 条存量记录），避免 Agent 统计分裂。

3. **`models/agent_algorithm_economic.go`**
   - `EconomicAdvancedAgentWhiteList` 增加 `"workbuddy"`：WorkBuddy 不再被误判为「知识问答」流量。
   - `EconomicSyntheticSessionEligibleAgents` 增加 `"workbuddy"`：
     当 `X-Conversation-Id` 缺失时，用 `userName+modelName` 维度合成 session（15 分钟 TTL）兜底，
     避免退化到「固定打第一个源站」。

### 3.3 设计要点

- **UA 门控**：`X-Conversation-Id` 属业务方自定义头，只有 UA 明确是 WorkBuddy 时才采信，
  避免其它客户端同名头造成误识别（用例 4 覆盖）。
- **长度校验**：沿用 `sessionIDMinHeaderLen = 10`，过滤异常短值。
- **优先级**：WorkBuddy 专用头放在通用头之前，且在 OpenAI 路径中位于 Agent 工具级识别器之后 ——
  openclaw（UA `OpenAI/JS`）与 WorkBuddy UA 互斥，不会互相遮蔽。
- **兜底链路完整**：原生识别 → 合成 session → `unknown_session_id`，三级都覆盖，
  WorkBuddy 任何形态下都不会再退化成无粘性随机/固定源站。

---

## 4. 预期效果

| 指标 | 改动前 | 改动后 |
|---|---|---|
| WorkBuddy `agent_tool_session_id` 命中率 | 0 / 41 297 | 期望 ≈ 100%（`X-Conversation-Id` 覆盖率 100%） |
| WorkBuddy `session_id` | 全 `unknown_session_id` | 原生 UUID（合成兜底为 `self_generate_*`） |
| 路由行为 | 随机挑源站 / 固定打第一个源站 | `SelectForSession` 会话粘性 + livePool 消费式均衡 |
| 同会话多轮是否同源站 | 否 | 是 |

---

## 5. 测试

- `ServerGo/recognizer/v2079_workbuddy_session_test.go`（新增，9 组用例）
  - OpenAI / Anthropic 双协议识别命中；
  - 缺失 `X-Conversation-Id` → 不识别；
  - 非 WorkBuddy UA 携带同名头 → 不误识别；
  - 过短值 → 长度校验拦截；
  - `headers == nil` → 不 panic；
  - `RecognizeSessionIDWithSource` 原生值 = 生效值；
  - UA 大小写不敏感；
  - Agent 名称规范化为 `WorkBuddy`。
- `ServerGo/models/v2079_workbuddy_agent_test.go`（新增，3 组用例）
  - 高阶 Agent 白名单、合成 session 名单命中 `WorkBuddy`；
  - `IsKnowledgeBaseRequest` 对 WorkBuddy 恒为 false，普通 Agent 回归仍为 true。
- `ServerGo/recognizer/recognizer_session_id_tool_test.go`（修复）
  - `TestRegisterAgentToolSessionRecognizer` 注册的 mock 识别器对任意 UA 命中且未还原，
    污染同包后续所有依赖 session 识别的用例；现通过 `t.Cleanup` 还原注册表。

验证：`go build ./...`、`go vet ./...`、`go test ./...` 全绿。

---

## 6. 回归与验证清单

1. `go build ./... && go test ./...` 全绿；
2. `./rebuild_restart_app.sh` 完整重启（服务中断 5–15 秒）；
3. 观察 `LsmTokensServer.log`：WorkBuddy 请求不再出现
   `KB request detected (ua="WorkBuddy...")`，而是走 Session 粘性路径；
4. Web 端「对话分析」页按 Agent=WorkBuddy 过滤，`Session ID` 列应显示对话级 UUID 且不再为空；
5. `TAgentHttpTransactionDataItem_*.agent_tool_session_id` 非空占比应接近 100%。
