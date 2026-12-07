package proxy

import (
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lishimeng/LsmTokensServer/config"
	"github.com/lishimeng/LsmTokensServer/database"
	modelsdb "github.com/lishimeng/LsmTokensServer/models"
	"github.com/lishimeng/LsmTokensServer/protocol"
)

// 20261207 阶段DJ: 源站内容块兼容（能力记忆 + 原站降级重试）回归测试
//
// 事故链路：会话粘在智谱（glm-5.4）→ 智谱 429 触发故障转移 → 落到 MiniMax → 对话历史里的
// mcp_tool_use / mcp_tool_result 被 MiniMax 400 (2013) 拒绝 → 400 不算故障转移错误，
// 会话映射一直留在 MiniMax 上，反复「继续」均失败。

// v2086MiniMaxRejectUseError MiniMax-M4 Anthropic 兼容端点的真实 400 响应体（2026-12-07 抓取）
const v2086MiniMaxRejectUseError = `{"type":"error","error":{"type":"invalid_request_error","message":"invalid params, messages.299.content.2: unsupported content type 'mcp_tool_use' (2013)"},"request_id":"0765386d1fc8bfc903fcb77dfc33f46f"}`

// v2086MiniMaxRejectResultError 只带 mcp_tool_result 时 MiniMax 的真实 400 响应体
const v2086MiniMaxRejectResultError = `{"type":"error","error":{"type":"invalid_request_error","message":"invalid params, messages.1.content.0: unsupported content type 'mcp_tool_result' (2013)"},"request_id":"07653d6616ffad21c3623338fe45c649"}`

// v2086OKResponse 源站接受请求时的非流式应答
const v2086OKResponse = `{"id":"msg_ok","type":"message","role":"assistant","model":"dst","content":[{"type":"text","text":"ok from upstream"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":3}}`

// v2086SessionID Claude Code 会话 ID（经 metadata.user_id 原生识别）
const v2086SessionID = "ea3584b9-0270-414e-9ff6-a7b2f8cbe0c3"

// v2086MCPToolUseBlock 智谱内置服务端 MCP 工具的调用块
const v2086MCPToolUseBlock = `{"type":"mcp_tool_use","id":"call_44a646747ba742d3b164c1ea","name":"webReader","server_name":"web_reader","input":{"url":"https://www.mapbox.com/blog/x","timeout":30}},`

// v2086MCPToolResultBlock 与之配对的结果块
const v2086MCPToolResultBlock = `{"type":"mcp_tool_result","tool_use_id":"call_44a646747ba742d3b164c1ea","is_error":false,"content":[{"type":"text","text":"{\"title\": \"Top announcements\"}"}]}`

// v2086Request 按给定 assistant 内容块构造 Claude Code 形态的请求体（带原生 session）
func v2086Request(modelName, assistantBlocks string) string {
	return `{"model":"` + modelName + `","max_tokens":64,"stream":false,` +
		`"metadata":{"user_id":"{\"device_id\":\"e70e\",\"account_uuid\":\"\",\"session_id\":\"` + v2086SessionID + `\"}"},` +
		`"messages":[{"role":"user","content":"查资料"},` +
		`{"role":"assistant","content":[` + assistantBlocks + `]},` +
		`{"role":"user","content":"继续"}]}`
}

// v2086HasMCPBlocks 请求体里是否仍有 MCP 内容块（按线格式判断，不做 JSON 解析）
func v2086HasMCPBlocks(body string) bool {
	return strings.Contains(body, `"type":"mcp_tool_use"`) || strings.Contains(body, `"type":"mcp_tool_result"`)
}

// v2086Upstream 假源站：记录收到的请求体并逐次应答。handle 为 nil 时用默认规则。
type v2086Upstream struct {
	server *httptest.Server
	mu     sync.Mutex
	bodies []string
	// handle 自定义应答：(状态码, 响应体, 是否 chunked)；hit 从 1 开始
	handle func(body string, hit int) (int, string, bool)
}

// v2086DefaultReply 默认应答规则，行为与 MiniMax 一致：请求体仍带 MCP 块就 400 点名拒绝，降级成 text 就接受
func v2086DefaultReply(body string) (int, string, bool) {
	if strings.Contains(body, `"type":"mcp_tool_use"`) {
		return http.StatusBadRequest, v2086MiniMaxRejectUseError, false
	}
	if strings.Contains(body, `"type":"mcp_tool_result"`) {
		return http.StatusBadRequest, v2086MiniMaxRejectResultError, false
	}
	return http.StatusOK, v2086OKResponse, false
}

func v2086NewUpstream(t *testing.T, handle func(body string, hit int) (int, string, bool)) *v2086Upstream {
	t.Helper()
	up := &v2086Upstream{handle: handle}
	up.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		up.mu.Lock()
		up.bodies = append(up.bodies, string(bodyBytes))
		hit := len(up.bodies)
		up.mu.Unlock()

		status, respBody, chunked := v2086DefaultReply(string(bodyBytes))
		if up.handle != nil {
			status, respBody, chunked = up.handle(string(bodyBytes), hit)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if chunked {
			// 先刷出响应头，响应体只能走 chunked（源站不给出 Content-Length）
			w.(http.Flusher).Flush()
		}
		_, _ = w.Write([]byte(respBody))
	}))
	t.Cleanup(up.server.Close)
	return up
}

// ReceivedBodies 返回收到的请求体快照
func (u *v2086Upstream) ReceivedBodies() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.bodies...)
}

// v2086Fixture 一套「用户 + 模型 + 路由 + 源站」
type v2086Fixture struct {
	model     *modelsdb.TAgentHttpUserModelInfo
	route     *modelsdb.TAgentHttpAIRoute
	endpoints []*modelsdb.TAgentDstEndPoint
}

// v2086SerializeTestDB 把本用例的 SQLite 连接池收敛为单连接。
// initTestEnv 用的是 shared-cache 内存库：测试轮询查询持有的读锁一旦撞上异步落库 goroutine 的写入，
// 写入就以 "database table is locked" 失败且不重试（记录直接丢失，用例偶发少一条）。
// 单连接下读写天然串行，等待落库才是确定性的。生产是 MySQL，不存在这个问题。
func v2086SerializeTestDB(t *testing.T) {
	t.Helper()
	sqlDB, err := database.DB.DB()
	if err != nil || sqlDB == nil {
		t.Fatalf("get raw database failed: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
}

// v2086NewFixture 创建用户 / 模型 / 源站 / 路由并加载缓存。
// routeProtocol：路由（客户端）协议；endpointProtocol：源站协议；strategy：路由算法；
// algorithmTypes：与源站一一对应的算法类型（如 "1,2"），空则全部协议直连。
func v2086NewFixture(t *testing.T, routeProtocol, endpointProtocol, strategy int, algorithmTypes string, upstreams ...*v2086Upstream) *v2086Fixture {
	t.Helper()
	v2086SerializeTestDB(t)
	user := &modelsdb.TAgentHttpUserInfo{UserName: "mcpcompatuser", AnthropicEnabled: true, OpenAIEnabled: true}
	if err := modelsdb.AddUser(user); err != nil {
		t.Fatalf("add user failed: %v", err)
	}
	model := &modelsdb.TAgentHttpUserModelInfo{UserID: user.ID, ModelName: "liusm191-ai-model"}
	if err := modelsdb.AddUserModel(model); err != nil {
		t.Fatalf("add user model failed: %v", err)
	}

	ids := make([]string, 0, len(upstreams))
	fx := &v2086Fixture{model: model}
	for i, up := range upstreams {
		endpoint := &modelsdb.TAgentDstEndPoint{
			UserID:       user.ID,
			PlatformName: "MockPlatform",
			ModelName:    fmt.Sprintf("dst-model-%d", i+1),
			ProtocolType: endpointProtocol,
			URLAddress:   up.server.URL,
			APIKey:       fmt.Sprintf("sk-dst-mcpcompat-%d", i+1),
			Status:       1,
		}
		if err := modelsdb.AddDstEndPoint(endpoint); err != nil {
			t.Fatalf("add dst endpoint failed: %v", err)
		}
		fx.endpoints = append(fx.endpoints, endpoint)
		ids = append(ids, strconv.FormatUint(endpoint.ID, 10))
	}
	if algorithmTypes == "" {
		algorithmTypes = strings.TrimSuffix(strings.Repeat("1,", len(upstreams)), ",")
	}
	route := &modelsdb.TAgentHttpAIRoute{
		UserID:                       user.ID,
		UserModelID:                  model.ID,
		ProtocolType:                 routeProtocol,
		DstEndPointIDList:            strings.Join(ids, ","),
		DstEndPointIDNumber:          len(ids),
		DstEndPointAlgorithmTypeList: algorithmTypes,
		AlgorithmStrategyType:        strategy,
	}
	if err := modelsdb.AddAIRoute(route); err != nil {
		t.Fatalf("add ai route failed: %v", err)
	}
	// 经济型算法状态按 routeID 全局驻留内存，而每个测试的路由 ID 都从 1 起：清掉上个测试的残留
	modelsdb.ResetEconomicRouteState(route.ID)
	t.Cleanup(func() { modelsdb.ResetEconomicRouteState(route.ID) })
	if err := modelsdb.LoadAgentCacheFromDB(); err != nil {
		t.Fatalf("load cache failed: %v", err)
	}
	fx.route = route
	return fx
}

// v2086Send 经代理处理器发送一次请求
func v2086Send(fx *v2086Fixture, clientProtocol int, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+fx.model.APIKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "claude-cli/2.1.296 (external, cli)")
	rec := httptest.NewRecorder()
	handleAIProxyRequest(rec, req, clientProtocol)
	return rec
}

// v2086SendOK 发送请求并断言客户端拿到 200（降级重试对客户端必须无感）
func v2086SendOK(t *testing.T, fx *v2086Fixture, step, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := v2086Send(fx, protocol.AgentProtocolType_Anthropic, "/Anthropic/v1/messages", body)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "ok from upstream") {
		t.Fatalf("%s: expected 200 with the upstream response, got %d body: %s", step, rec.Code, rec.Body.String())
	}
	return rec
}

// v2086WaitTransactions 等待事务落库（异步写入）并返回记录。
// 转发过请求的用例结束前必须等落库完成：initTestEnv 的清理会关闭数据库并把 config.G 置空，
// 还在运行的落库 goroutine 会空指针崩溃（既有测试也是靠轮询落库来收尾的）。
func v2086WaitTransactions(t *testing.T, modelName string, want int64) []modelsdb.TAgentHttpTransactionDataItem {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		records, total, err := modelsdb.QueryAgentHttpTransactions("mcpcompatuser", modelName, config.G.DBMysqlSubTableNumber, 1, 50, "", "", "", false, 0, "", "", "", 3, 0, 0, 0)
		if err == nil && total >= want {
			return records
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected %d transaction log(s), got %d (err=%v)", want, total, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// v2086DecodeStoredBody 解码落库的请求体（base64）
func v2086DecodeStoredBody(t *testing.T, encoded string) string {
	t.Helper()
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("decode stored request body failed: %v", err)
	}
	return string(decoded)
}

// v2086FakeClock 可拨动的时钟（能力记忆有效期判定用）
type v2086FakeClock struct {
	now time.Time
}

func (c *v2086FakeClock) install() {
	blockCompatNow = func() time.Time { return c.now }
}

// v2086ResetBlockCompatMemory 每个用例前后都清空能力记忆并恢复默认时钟
func v2086ResetBlockCompatMemory(t *testing.T) {
	t.Helper()
	resetBlockCompatMemoryForTest()
	t.Cleanup(resetBlockCompatMemoryForTest)
}

// TestV2086_MCPBlockCompat_RetriesSameEndpointWithDowngradedBody 事故链路复现：
// 原始请求体被 400 拒绝 → 同一源站用降级后的请求体重试成功，客户端无感
func TestV2086_MCPBlockCompat_RetriesSameEndpointWithDowngradedBody(t *testing.T) {
	v2086ResetBlockCompatMemory(t)
	cleanup := initTestEnv(t)
	defer cleanup()

	upstream := v2086NewUpstream(t, nil) // 默认规则 = MiniMax 行为
	fx := v2086NewFixture(t, protocol.AgentProtocolType_Anthropic, protocol.AgentProtocolType_Anthropic, modelsdb.AlgorithmStrategyType_Economic, "", upstream)

	v2086SendOK(t, fx, "request", v2086Request(fx.model.ModelName, v2086MCPToolUseBlock+v2086MCPToolResultBlock))

	bodies := upstream.ReceivedBodies()
	if len(bodies) != 2 {
		t.Fatalf("upstream hits = %d, want 2 (raw then downgraded)", len(bodies))
	}
	if !v2086HasMCPBlocks(bodies[0]) {
		t.Fatalf("first attempt should carry the raw MCP blocks, got: %s", bodies[0])
	}
	if v2086HasMCPBlocks(bodies[1]) {
		t.Fatalf("retry must not carry MCP blocks, got: %s", bodies[1])
	}
	// 线格式断言：降级文本里的换行 / 引号在 JSON 里是转义形态
	for _, want := range []string{
		`[Server MCP tool call] server=web_reader name=webReader id=call_44a646747ba742d3b164c1ea\nInput:\n{\"timeout\":30,\"url\":\"https://www.mapbox.com/blog/x\"}`,
		`[Server MCP tool result] id=call_44a646747ba742d3b164c1ea\nOutput:\n{\"title\": \"Top announcements\"}`,
		`"content":"继续"`,
	} {
		if !strings.Contains(bodies[1], want) {
			t.Errorf("downgraded body missing %q, got: %s", want, bodies[1])
		}
	}
	if !strings.Contains(bodies[1], `"model":"dst-model-1"`) {
		t.Errorf("model name should still be replaced, got: %s", bodies[1])
	}
	if !endpointRejectsMCPContentBlocks(fx.endpoints[0].ID) {
		t.Errorf("rejection should be remembered for the endpoint")
	}

	// 事务落库的是最终发给源站的请求体（降级后），状态为成功
	records := v2086WaitTransactions(t, fx.model.ModelName, 1)
	if len(records) != 1 {
		t.Fatalf("transaction count = %d, want 1", len(records))
	}
	if records[0].ResponseStatus != "200 OK" || records[0].DstEndPointID != fx.endpoints[0].ID {
		t.Errorf("transaction = status %q on endpoint %d, want 200 OK on endpoint %d",
			records[0].ResponseStatus, records[0].DstEndPointID, fx.endpoints[0].ID)
	}
	// 列表查询不带大字段，请求体要按 ID 单取
	full, err := modelsdb.GetAgentHttpTransactionByID("mcpcompatuser", fx.model.ModelName, config.G.DBMysqlSubTableNumber, records[0].ID)
	if err != nil || full == nil {
		t.Fatalf("load transaction by id failed: %v", err)
	}
	if stored := v2086DecodeStoredBody(t, full.RequestBody); v2086HasMCPBlocks(stored) || !strings.Contains(stored, "[Server MCP tool result]") {
		t.Errorf("stored request body should be the downgraded one, got: %s", stored)
	}
	if full.SessionID != v2086SessionID || full.AgentToolSessionID != v2086SessionID {
		t.Errorf("session ids = %q / %q, want %q", full.SessionID, full.AgentToolSessionID, v2086SessionID)
	}
}

// TestV2086_MCPBlockCompat_ResultBlockRejectedAlone 只有结果块时同样被拒（源站点名 mcp_tool_result）并恢复
func TestV2086_MCPBlockCompat_ResultBlockRejectedAlone(t *testing.T) {
	v2086ResetBlockCompatMemory(t)
	cleanup := initTestEnv(t)
	defer cleanup()

	upstream := v2086NewUpstream(t, nil)
	fx := v2086NewFixture(t, protocol.AgentProtocolType_Anthropic, protocol.AgentProtocolType_Anthropic, modelsdb.AlgorithmStrategyType_FirstID, "", upstream)

	v2086SendOK(t, fx, "request", v2086Request(fx.model.ModelName, v2086MCPToolResultBlock))

	bodies := upstream.ReceivedBodies()
	if len(bodies) != 2 {
		t.Fatalf("upstream hits = %d, want 2", len(bodies))
	}
	if v2086HasMCPBlocks(bodies[1]) || !strings.Contains(bodies[1], `[Server MCP tool result] id=call_44a646747ba742d3b164c1ea`) {
		t.Errorf("retry should carry the result block as text, got: %s", bodies[1])
	}
	v2086WaitTransactions(t, fx.model.ModelName, 1)
}

// TestV2086_MCPBlockCompat_RemembersRejection 记住拒绝后，后续请求首次发送前就降级
func TestV2086_MCPBlockCompat_RemembersRejection(t *testing.T) {
	v2086ResetBlockCompatMemory(t)
	cleanup := initTestEnv(t)
	defer cleanup()

	upstream := v2086NewUpstream(t, nil)
	fx := v2086NewFixture(t, protocol.AgentProtocolType_Anthropic, protocol.AgentProtocolType_Anthropic, modelsdb.AlgorithmStrategyType_FirstID, "", upstream)
	body := v2086Request(fx.model.ModelName, v2086MCPToolUseBlock+v2086MCPToolResultBlock)

	// 第 1 次：原始请求体被拒 → 原站降级重试
	v2086SendOK(t, fx, "request 1", body)
	// 第 2、3 次：记忆有效期内直接发降级后的请求体（每个请求只打源站一次）
	v2086SendOK(t, fx, "request 2", body)
	v2086SendOK(t, fx, "request 3", body)

	bodies := upstream.ReceivedBodies()
	if len(bodies) != 4 {
		t.Fatalf("upstream hits = %d, want 4 (2 for request 1, then 1 each)", len(bodies))
	}
	for i, got := range bodies {
		if wantMCP := i == 0; v2086HasMCPBlocks(got) != wantMCP {
			t.Errorf("upstream request %d: hasMCPBlocks = %v, want %v", i+1, !wantMCP, wantMCP)
		}
	}
	v2086WaitTransactions(t, fx.model.ModelName, 3)
}

// TestV2086_MCPBlockCompat_MemoryExpires 记忆过期后先发原始请求体，源站仍拒绝则再学一次
func TestV2086_MCPBlockCompat_MemoryExpires(t *testing.T) {
	v2086ResetBlockCompatMemory(t)
	cleanup := initTestEnv(t)
	defer cleanup()

	base := time.Now()
	clock := &v2086FakeClock{now: base}
	clock.install()
	upstream := v2086NewUpstream(t, nil)
	fx := v2086NewFixture(t, protocol.AgentProtocolType_Anthropic, protocol.AgentProtocolType_Anthropic, modelsdb.AlgorithmStrategyType_FirstID, "", upstream)
	body := v2086Request(fx.model.ModelName, v2086MCPToolUseBlock+v2086MCPToolResultBlock)
	endpointID := fx.endpoints[0].ID

	v2086SendOK(t, fx, "request 1", body) // 原始 → 400 → 降级重试：在 base 时刻记住
	if hits := len(upstream.ReceivedBodies()); hits != 2 {
		t.Fatalf("after request 1: upstream hits = %d, want 2", hits)
	}

	clock.now = base.Add(upstreamBlockCompatMemoryTTL - time.Second)
	v2086SendOK(t, fx, "request 2", body) // 记忆仍有效：直接降级
	if hits := len(upstream.ReceivedBodies()); hits != 3 {
		t.Fatalf("after request 2: upstream hits = %d, want 3 (downgraded up front)", hits)
	}

	clock.now = base.Add(upstreamBlockCompatMemoryTTL + time.Second)
	if endpointRejectsMCPContentBlocks(endpointID) {
		t.Fatalf("memory should have expired after the TTL")
	}
	v2086SendOK(t, fx, "request 3", body) // 记忆已过期：先发原始请求体，被拒后再学一次
	bodies := upstream.ReceivedBodies()
	if len(bodies) != 5 {
		t.Fatalf("after request 3: upstream hits = %d, want 5 (raw then downgraded)", len(bodies))
	}
	if !v2086HasMCPBlocks(bodies[3]) || v2086HasMCPBlocks(bodies[2]) {
		t.Errorf("request 3 should start from the raw body again: bodies[2] hasMCP=%v bodies[3] hasMCP=%v",
			v2086HasMCPBlocks(bodies[2]), v2086HasMCPBlocks(bodies[3]))
	}
	if v2086HasMCPBlocks(bodies[4]) {
		t.Errorf("request 3 retry should be downgraded, got: %s", bodies[4])
	}

	v2086SendOK(t, fx, "request 4", body) // 重新学到的记忆继续生效
	if hits := len(upstream.ReceivedBodies()); hits != 6 {
		t.Fatalf("after request 4: upstream hits = %d, want 6", hits)
	}
	v2086WaitTransactions(t, fx.model.ModelName, 4)
}

// TestV2086_MCPBlockCompat_StaysOnStickyEndpoint 经济型路由：原站降级重试不换源、不清 session 映射
// （事故现场正是因为换了源才落到不认识 MCP 块的源站上，修复后不能再因为降级把会话带走）
func TestV2086_MCPBlockCompat_StaysOnStickyEndpoint(t *testing.T) {
	v2086ResetBlockCompatMemory(t)
	cleanup := initTestEnv(t)
	defer cleanup()

	base := time.Now()
	clock := &v2086FakeClock{now: base}
	clock.install()
	upA := v2086NewUpstream(t, nil)
	upB := v2086NewUpstream(t, nil)
	fx := v2086NewFixture(t, protocol.AgentProtocolType_Anthropic, protocol.AgentProtocolType_Anthropic, modelsdb.AlgorithmStrategyType_Economic, "", upA, upB)
	body := v2086Request(fx.model.ModelName, v2086MCPToolUseBlock+v2086MCPToolResultBlock)

	for i := 1; i <= 3; i++ {
		v2086SendOK(t, fx, fmt.Sprintf("request %d", i), body)
	}
	clock.now = base.Add(upstreamBlockCompatMemoryTTL + time.Second) // 让记忆过期，逼出「原始 → 400 → 原站重试」
	v2086SendOK(t, fx, "request 4", body)

	hitsA, hitsB := len(upA.ReceivedBodies()), len(upB.ReceivedBodies())
	if hitsA+hitsB != 2+1+1+2 {
		t.Fatalf("total upstream hits = %d, want 6 (A=%d B=%d)", hitsA+hitsB, hitsA, hitsB)
	}
	if (hitsA == 0) == (hitsB == 0) {
		t.Fatalf("all requests must stay on one endpoint, got A=%d B=%d", hitsA, hitsB)
	}
	info, _, err := modelsdb.GetEconomicStateInfo(fx.route.ID)
	if err != nil || info == nil {
		t.Fatalf("economic state unavailable: %v", err)
	}
	if info.SessionCount != 1 {
		t.Errorf("session mapping count = %d, want 1 (the downgrade retry must not re-route the session)", info.SessionCount)
	}
	v2086WaitTransactions(t, fx.model.ModelName, 4)
}

// TestV2086_MCPBlockCompat_FailoverAfterDowngradeRetry 降级重试后源站返回故障转移错误（如 429）：
// 仍按既有逻辑切到下一个源站，且下一个源站收到的是原始请求体（它没有「拒绝 MCP 块」的记忆）
func TestV2086_MCPBlockCompat_FailoverAfterDowngradeRetry(t *testing.T) {
	v2086ResetBlockCompatMemory(t)
	cleanup := initTestEnv(t)
	defer cleanup()

	upA := v2086NewUpstream(t, func(body string, hit int) (int, string, bool) {
		if hit == 1 {
			return http.StatusBadRequest, v2086MiniMaxRejectUseError, false // 原始请求体：拒绝 MCP 块
		}
		return http.StatusTooManyRequests, `{"type":"error","error":{"type":"rate_limit_error","message":"too many requests"}}`, false
	})
	upB := v2086NewUpstream(t, func(string, int) (int, string, bool) {
		return http.StatusOK, v2086OKResponse, false // 模拟原生支持 MCP 块的源站：原样接受
	})
	fx := v2086NewFixture(t, protocol.AgentProtocolType_Anthropic, protocol.AgentProtocolType_Anthropic, modelsdb.AlgorithmStrategyType_FirstID, "", upA, upB)

	v2086SendOK(t, fx, "request", v2086Request(fx.model.ModelName, v2086MCPToolUseBlock+v2086MCPToolResultBlock))

	bodiesA, bodiesB := upA.ReceivedBodies(), upB.ReceivedBodies()
	if len(bodiesA) != 2 || len(bodiesB) != 1 {
		t.Fatalf("hits: A=%d B=%d, want A=2 (raw, downgraded) B=1", len(bodiesA), len(bodiesB))
	}
	if v2086HasMCPBlocks(bodiesA[1]) {
		t.Errorf("A's second attempt should be the downgraded body, got: %s", bodiesA[1])
	}
	if !v2086HasMCPBlocks(bodiesB[0]) {
		t.Errorf("B has no rejection memory and must receive the original body, got: %s", bodiesB[0])
	}
	if !endpointRejectsMCPContentBlocks(fx.endpoints[0].ID) || endpointRejectsMCPContentBlocks(fx.endpoints[1].ID) {
		t.Errorf("only A should be remembered as rejecting MCP blocks")
	}
	v2086WaitTransactions(t, fx.model.ModelName, 1)
}

// TestV2086_MCPBlockCompat_ErrorsPassThroughUnchanged 不该降级的 4xx 响应必须原样透传：只打源站一次、
// 状态码 / 响应体 / Content-Length 语义不变、不留下能力记忆
func TestV2086_MCPBlockCompat_ErrorsPassThroughUnchanged(t *testing.T) {
	tests := []struct {
		name          string
		body          string
		handle        func(body string, hit int) (int, string, bool)
		wantStatus    int
		wantHasLength bool // 源站是否给出了 Content-Length
	}{
		{
			name: "400 与 MCP 块无关",
			body: v2086MCPToolUseBlock + v2086MCPToolResultBlock,
			handle: func(string, int) (int, string, bool) {
				return http.StatusBadRequest, `{"type":"error","error":{"type":"invalid_request_error","message":"input length and max_tokens exceed context limit: 150000"}}`, false
			},
			wantStatus:    http.StatusBadRequest,
			wantHasLength: true,
		},
		{
			name:          "400 空响应体",
			body:          v2086MCPToolUseBlock + v2086MCPToolResultBlock,
			handle:        func(string, int) (int, string, bool) { return http.StatusBadRequest, "", false },
			wantStatus:    http.StatusBadRequest,
			wantHasLength: true,
		},
		{
			name:          "400 超长响应体且 chunked（无 Content-Length）",
			body:          v2086MCPToolUseBlock + v2086MCPToolResultBlock,
			handle:        func(string, int) (int, string, bool) { return http.StatusBadRequest, strings.Repeat("x", 200000), true },
			wantStatus:    http.StatusBadRequest,
			wantHasLength: false,
		},
		{
			name: "429 属于故障转移错误，优先级高于降级重试",
			body: v2086MCPToolUseBlock + v2086MCPToolResultBlock,
			handle: func(string, int) (int, string, bool) {
				return http.StatusTooManyRequests, `{"type":"error","error":{"type":"rate_limit_error","message":"slow down mcp_tool_use"}}`, false
			},
			wantStatus:    http.StatusServiceUnavailable, // 单源站路由：故障转移无源可切 → 503（既有行为）
			wantHasLength: false,
		},
		{
			name:          "请求里没有 MCP 块：不探测错误体",
			body:          `{"type":"text","text":"plain"}`,
			handle:        func(string, int) (int, string, bool) { return http.StatusBadRequest, v2086MiniMaxRejectUseError, false },
			wantStatus:    http.StatusBadRequest,
			wantHasLength: true,
		},
		{
			name:          "预检误报（类型名只是字符串值，不是内容块）：不降级",
			body:          `{"type":"tool_use","id":"call_1","name":"mcp_tool_use","input":{}}`,
			handle:        func(string, int) (int, string, bool) { return http.StatusBadRequest, v2086MiniMaxRejectUseError, false },
			wantStatus:    http.StatusBadRequest,
			wantHasLength: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v2086ResetBlockCompatMemory(t)
			cleanup := initTestEnv(t)
			defer cleanup()

			upstream := v2086NewUpstream(t, tt.handle)
			fx := v2086NewFixture(t, protocol.AgentProtocolType_Anthropic, protocol.AgentProtocolType_Anthropic, modelsdb.AlgorithmStrategyType_FirstID, "", upstream)

			rec := v2086Send(fx, protocol.AgentProtocolType_Anthropic, "/Anthropic/v1/messages", v2086Request(fx.model.ModelName, tt.body))
			if rec.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d, body: %s", rec.Code, tt.wantStatus, rec.Body.String())
			}
			bodies := upstream.ReceivedBodies()
			if len(bodies) != 1 {
				t.Fatalf("upstream hits = %d, want 1 (no retry)", len(bodies))
			}
			if v2086HasMCPBlocks(bodies[0]) != v2086HasMCPBlocks(tt.body) {
				t.Errorf("the single upstream attempt must carry the original body, got: %s", bodies[0])
			}
			if endpointRejectsMCPContentBlocks(fx.endpoints[0].ID) {
				t.Errorf("no capability memory should be recorded")
			}
			if tt.wantStatus == http.StatusServiceUnavailable {
				return // 503 由代理自己生成，透传断言不适用
			}
			_, wantBody, _ := tt.handle("", 1)
			if rec.Body.String() != wantBody {
				t.Errorf("response body changed:\n got=%q\nwant=%q", rec.Body.String(), wantBody)
			}
			gotLength, hasLength := rec.Header().Get("Content-Length"), rec.Header().Get("Content-Length") != ""
			if hasLength != tt.wantHasLength {
				t.Errorf("Content-Length header present = %v, want %v (value %q)", hasLength, tt.wantHasLength, gotLength)
			}
			if hasLength && gotLength != strconv.Itoa(len(wantBody)) {
				t.Errorf("Content-Length = %q, want %d", gotLength, len(wantBody))
			}
			v2086WaitTransactions(t, fx.model.ModelName, 1)
		})
	}
}

// TestV2086_MCPBlockCompat_OpenAIProtocolUntouched OpenAI 协议路径不做 MCP 块兼容
func TestV2086_MCPBlockCompat_OpenAIProtocolUntouched(t *testing.T) {
	v2086ResetBlockCompatMemory(t)
	cleanup := initTestEnv(t)
	defer cleanup()

	upstream := v2086NewUpstream(t, func(string, int) (int, string, bool) {
		return http.StatusBadRequest, `{"error":{"message":"unsupported content type 'mcp_tool_use'","type":"invalid_request_error"}}`, false
	})
	fx := v2086NewFixture(t, protocol.AgentProtocolType_OpenAI, protocol.AgentProtocolType_OpenAI, modelsdb.AlgorithmStrategyType_FirstID, "", upstream)
	body := `{"model":"` + fx.model.ModelName + `","messages":[{"role":"user","content":"hi","name":"mcp_tool_use"}]}`
	if !protocol.AnthropicRequestHasMCPContentBlocks([]byte(body)) {
		t.Fatalf("test body should trip the byte-level pre-check (the protocol guard is what must keep this path untouched)")
	}

	rec := v2086Send(fx, protocol.AgentProtocolType_OpenAI, "/OpenAI/chat/completions", body)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400, body: %s", rec.Code, rec.Body.String())
	}
	if hits := len(upstream.ReceivedBodies()); hits != 1 {
		t.Fatalf("upstream hits = %d, want 1", hits)
	}
	if endpointRejectsMCPContentBlocks(fx.endpoints[0].ID) {
		t.Errorf("no capability memory should be recorded on the OpenAI path")
	}
	v2086WaitTransactions(t, fx.model.ModelName, 1)
}

// TestV2086_MCPBlockCompat_ConverterPathHandledByConverter 协议转换器路径不进直连降级分支：
// MCP 块由转换器转成文本，源站的其它 4xx 照常透传
func TestV2086_MCPBlockCompat_ConverterPathHandledByConverter(t *testing.T) {
	v2086ResetBlockCompatMemory(t)
	cleanup := initTestEnv(t)
	defer cleanup()

	upstream := v2086NewUpstream(t, func(string, int) (int, string, bool) {
		return http.StatusBadRequest, `{"error":{"message":"bad request after conversion","type":"invalid_request_error"}}`, false
	})
	fx := v2086NewFixture(t, protocol.AgentProtocolType_Anthropic, protocol.AgentProtocolType_OpenAI, modelsdb.AlgorithmStrategyType_FirstID, "2", upstream)

	rec := v2086Send(fx, protocol.AgentProtocolType_Anthropic, "/Anthropic/v1/messages", v2086Request(fx.model.ModelName, v2086MCPToolUseBlock+v2086MCPToolResultBlock))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400, body: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "bad request after conversion") {
		t.Errorf("upstream error not passed through: %s", rec.Body.String())
	}
	bodies := upstream.ReceivedBodies()
	if len(bodies) != 1 {
		t.Fatalf("upstream hits = %d, want 1", len(bodies))
	}
	if v2086HasMCPBlocks(bodies[0]) || !strings.Contains(bodies[0], "[Server MCP tool call]") {
		t.Errorf("converter should turn MCP blocks into text, got: %s", bodies[0])
	}
	if endpointRejectsMCPContentBlocks(fx.endpoints[0].ID) {
		t.Errorf("no capability memory should be recorded on the converter path")
	}
	v2086WaitTransactions(t, fx.model.ModelName, 1)
}

// TestV2086_MCPBlockDowngradeApplicable 仅 Anthropic 协议直连路径适用
func TestV2086_MCPBlockDowngradeApplicable(t *testing.T) {
	tests := []struct {
		clientProtocol int
		algorithmType  int
		want           bool
	}{
		{protocol.AgentProtocolType_Anthropic, modelsdb.DstEndPointAlgorithmType_Direct, true},
		{protocol.AgentProtocolType_Anthropic, modelsdb.DstEndPointAlgorithmType_ProtocolConverter, false},
		{protocol.AgentProtocolType_OpenAI, modelsdb.DstEndPointAlgorithmType_Direct, false},
		{protocol.AgentProtocolType_OpenAI, modelsdb.DstEndPointAlgorithmType_ProtocolConverter, false},
	}
	for _, tt := range tests {
		if got := mcpBlockDowngradeApplicable(tt.clientProtocol, tt.algorithmType); got != tt.want {
			t.Errorf("mcpBlockDowngradeApplicable(client=%d, algorithm=%d) = %v, want %v",
				tt.clientProtocol, tt.algorithmType, got, tt.want)
		}
	}
}

// TestV2086_PeekAndRestoreResponseBody 探测错误体后响应体必须可再次完整读取，Content-Length 语义不变
func TestV2086_PeekAndRestoreResponseBody(t *testing.T) {
	big := strings.Repeat("y", 3*upstreamErrorBodyPeekLimit+7)
	tests := []struct {
		name          string
		body          string
		contentLength int64
	}{
		{name: "小响应体", body: "hello", contentLength: 5},
		{name: "空响应体", body: "", contentLength: 0},
		{name: "超过探测上限", body: big, contentLength: int64(len(big))},
		{name: "chunked（源站未给 Content-Length）", body: big, contentLength: -1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := &http.Response{
				StatusCode:    http.StatusBadRequest,
				ContentLength: tt.contentLength,
				Body:          io.NopCloser(strings.NewReader(tt.body)),
			}
			got, err := peekAndRestoreResponseBody(resp)
			if err != nil {
				t.Fatalf("peek failed: %v", err)
			}
			if string(got) != tt.body {
				t.Fatalf("peeked body length = %d, want %d", len(got), len(tt.body))
			}
			if resp.ContentLength != tt.contentLength {
				t.Errorf("ContentLength = %d, want %d", resp.ContentLength, tt.contentLength)
			}
			restored, err := io.ReadAll(resp.Body)
			if err != nil || string(restored) != tt.body {
				t.Errorf("restored body mismatch (len=%d, err=%v)", len(restored), err)
			}
		})
	}
}

// TestV2086_UpstreamErrorLogSnippet 写日志用的源站错误信息：取 message、压成单行、截断
func TestV2086_UpstreamErrorLogSnippet(t *testing.T) {
	tests := []struct {
		name    string
		errBody string
		want    string
	}{
		{
			name:    "MiniMax 真实错误体",
			errBody: v2086MiniMaxRejectUseError,
			want:    "invalid params, messages.299.content.2: unsupported content type 'mcp_tool_use' (2013)",
		},
		{name: "OpenAI 风格 error.message", errBody: `{"error":{"message":"bad mcp_tool_use"}}`, want: "bad mcp_tool_use"},
		{name: "error 为字符串", errBody: `{"error":"plain error"}`, want: "plain error"},
		{name: "顶层 message", errBody: `{"message":"top level"}`, want: "top level"},
		{name: "顶层 msg", errBody: `{"msg":"short"}`, want: "short"},
		{name: "SSE 错误事件（非 JSON）：回退为整个响应体", errBody: "event: error\ndata: {\"type\":\"error\"}\n\n", want: `event: error data: {"type":"error"}`},
		{name: "换行 / 制表等控制字符压成空格", errBody: "{\"message\":\"line1\\nline2\\ttab\\r\\nend\"}", want: "line1 line2 tab end"},
		{name: "超长截断", errBody: `{"message":"` + strings.Repeat("z", 300) + `"}`, want: strings.Repeat("z", 200) + "…"},
		{name: "空响应体", errBody: ``, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := upstreamErrorLogSnippet([]byte(tt.errBody)); got != tt.want {
				t.Errorf("snippet:\n got=%q\nwant=%q", got, tt.want)
			}
			if strings.ContainsAny(upstreamErrorLogSnippet([]byte(tt.errBody)), "\r\n\t") {
				t.Errorf("snippet must be a single line")
			}
		})
	}
}
