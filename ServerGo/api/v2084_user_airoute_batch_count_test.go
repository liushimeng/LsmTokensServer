package api

// 20261126 阶段DI: /UserAIRouteInterface action=batch_count_record_by_protocol 回归测试
//
// 背景：用户端 /AIRouteManage 切换时间跨度时，旧实现逐模型调用 count_record_by_protocol
// （20 个模型 = 20 请求/次切换），用户端限流 100 次/分钟/IP，连续切换几次即被 429 拦截
// 且前端静默吞错。新增批量 action：一次请求返回本人全部路由的 Anthropic / OpenAI 计数。
//
// 守护：
//  1. 批量结果与逐模型 count_record_by_protocol 等价（anthropic / openai）
//  2. 用户隔离：其它用户同名模型的记录不计入
//  3. 天档（正 span）与小时档（负 span）过滤语义与逐模型接口一致
//  4. 未登录 → success=false

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/lishimeng/LsmTokensServer/config"
	"github.com/lishimeng/LsmTokensServer/database"
	modelsdb "github.com/lishimeng/LsmTokensServer/models"
	"github.com/lishimeng/LsmTokensServer/protocol"
)

type batchRouteFixture struct {
	token   string
	userID  uint64            // alice
	otherID uint64            // mallory
	routes  map[string]uint64 // "<model>|<protocol>" -> route_id
}

func setupBatchRouteUser(t *testing.T) *batchRouteFixture {
	t.Helper()

	user := &modelsdb.TAgentHttpUserInfo{UserName: "alice", AnthropicEnabled: true, OpenAIEnabled: true}
	if err := modelsdb.AddUser(user); err != nil {
		t.Fatalf("add user failed: %v", err)
	}
	other := &modelsdb.TAgentHttpUserInfo{UserName: "mallory", AnthropicEnabled: true, OpenAIEnabled: true}
	if err := modelsdb.AddUser(other); err != nil {
		t.Fatalf("add other user failed: %v", err)
	}
	// model_name 全平台唯一（UNIQUE 约束），其它用户须使用不同的模型名
	for _, m := range []string{"batch-model-A", "batch-model-B"} {
		// APIKey 需 32~128 位且全平台唯一
		if err := modelsdb.AddUserModel(&modelsdb.TAgentHttpUserModelInfo{UserID: user.ID, ModelName: m, APIKey: "sk-alice-" + m + "-0123456789abcdef0123456789", Status: 1}); err != nil {
			t.Fatalf("add model %s failed: %v", m, err)
		}
	}
	if err := modelsdb.AddUserModel(&modelsdb.TAgentHttpUserModelInfo{UserID: other.ID, ModelName: "mallory-model-M", APIKey: "sk-mallory-model-M-0123456789abcdef012345", Status: 1}); err != nil {
		t.Fatalf("add other model failed: %v", err)
	}
	if err := modelsdb.LoadAgentCacheFromDB(); err != nil {
		t.Fatalf("reload cache failed: %v", err)
	}

	aliceModels, err := modelsdb.GetUserModelsByUserID(user.ID)
	if err != nil || len(aliceModels) != 2 {
		t.Fatalf("alice models=%v err=%v, want 2", aliceModels, err)
	}
	modelID := map[string]uint64{}
	for _, m := range aliceModels {
		modelID[m.ModelName] = m.ID
	}
	otherModels, _ := modelsdb.GetUserModelsByUserID(other.ID)
	if len(otherModels) != 1 {
		t.Fatalf("mallory models=%v, want 1", otherModels)
	}

	fx := &batchRouteFixture{routes: map[string]uint64{}, userID: user.ID, otherID: other.ID}
	// api 包的 initTestEnv 不建路由表：这里显式初始化后直接写库（绕过 AddAIRoute 的源站校验）
	if err := modelsdb.InitAgentHttpAIRouteTable(); err != nil {
		t.Fatalf("init route table failed: %v", err)
	}
	mkRoute := func(key string, userID, userModelID uint64, pt int) {
		r := &modelsdb.TAgentHttpAIRoute{UserID: userID, UserModelID: userModelID, ProtocolType: pt,
			DstEndPointIDList: "1", DstEndPointIDNumber: 1, AlgorithmStrategyType: 1}
		// 必须显式指定表名常量：GORM 默认命名（t_agent_http_ai_routes）与生产表名大小写不同
		if err := database.DB.Table(modelsdb.AgentHttpAIRouteTableName).Create(r).Error; err != nil {
			t.Fatalf("create route %s failed: %v", key, err)
		}
		fx.routes[key] = r.ID
	}
	mkRoute("batch-model-A|1", user.ID, modelID["batch-model-A"], 1)
	mkRoute("batch-model-A|2", user.ID, modelID["batch-model-A"], 2)
	mkRoute("batch-model-B|2", user.ID, modelID["batch-model-B"], 2)
	mkRoute("mallory|mallory-model-M|1", other.ID, otherModels[0].ID, 1)

	token, err := generateUserToken(user, "user", "")
	if err != nil {
		t.Fatalf("generate token failed: %v", err)
	}
	fx.token = token
	return fx
}

// saveRouteTxn 落一条代理记录（SaveAgentHttpTransaction 的 created_at = now）
func saveRouteTxn(t *testing.T, userID uint64, userName, modelName string, pt int) {
	t.Helper()
	if err := modelsdb.SaveAgentHttpTransaction(
		userName, modelName,
		int64(userID), "sk-test", 1, modelsdb.DstEndPointAlgorithmType_Direct, "dst",
		pt,
		"POST", "https://api.test/v1/messages", "127.0.0.1:1",
		100, "h", "h", "b", "",
		"200 OK", 200, "h", "h", "ok", "",
		time.Now(), time.Now(), time.Now(), time.Now(),
		10, "tool", "", "",
		"unknown_session_id", // 测试使用占位 session_id
		"",                   // agentToolSessionID: 测试占位空值
		config.G.DBMysqlSubTableNumber,
		1, 1, 2,
	); err != nil {
		t.Fatalf("save %s pt=%d failed: %v", modelName, pt, err)
	}
}

// saveRouteTxnAged 直接写分表：指定 created_at（造窗口外的过期记录）
func saveRouteTxnAged(t *testing.T, userName, modelName string, age time.Duration) {
	t.Helper()
	table := modelsdb.GetAgentHttpTableName(userName, modelName, config.G.DBMysqlSubTableNumber)
	row := &modelsdb.TAgentHttpTransactionDataItem{
		UserName: userName, ModelName: modelName, ProtocolType: 1,
		CreatedAt: time.Now().Add(-age), RequestMethod: "POST", ResponseStatus: "200 OK",
	}
	if err := database.DB.Table(table).Create(row).Error; err != nil {
		t.Fatalf("insert aged row into %s failed: %v", table, err)
	}
}

type routeCount struct {
	Anthropic int64 `json:"anthropic"`
	OpenAI    int64 `json:"openai"`
	Total     int64 `json:"total"`
}

func callUserRoute(t *testing.T, token, action string, extra map[string]interface{}) (int, map[string]json.RawMessage, string) {
	t.Helper()
	body, _ := json.Marshal(func() map[string]interface{} {
		m := map[string]interface{}{"action": action}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}())
	req := httptest.NewRequest("POST", "/UserAIRouteInterface", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.AddCookie(&http.Cookie{Name: userLoginCookieName, Value: token})
	}
	rec := httptest.NewRecorder()
	userAIRouteInterfaceHandle(rec, req)
	var parsed map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal %s: %v body=%s", action, err, rec.Body.String())
	}
	return rec.Code, parsed, rec.Body.String()
}

// TestUserAIRouteBatchCount_EquivalentToPerModel 批量结果与逐模型接口等价，且用户隔离
func TestUserAIRouteBatchCount_EquivalentToPerModel(t *testing.T) {
	cleanup := initTestEnv(t)
	defer cleanup()
	fx := setupBatchRouteUser(t)

	// alice: model-A 3 条 Anthropic + 2 条 OpenAI；model-B 1 条 OpenAI
	// mallory: 5 条 Anthropic（其路由与记录都不得出现在 alice 的批量结果里）
	for i := 0; i < 3; i++ {
		saveRouteTxn(t, fx.userID, "alice", "batch-model-A", protocol.AgentProtocolType_Anthropic)
	}
	for i := 0; i < 2; i++ {
		saveRouteTxn(t, fx.userID, "alice", "batch-model-A", protocol.AgentProtocolType_OpenAI)
	}
	saveRouteTxn(t, fx.userID, "alice", "batch-model-B", protocol.AgentProtocolType_OpenAI)
	for i := 0; i < 5; i++ {
		saveRouteTxn(t, fx.otherID, "mallory", "mallory-model-M", protocol.AgentProtocolType_Anthropic)
	}

	code, _, raw := callUserRoute(t, fx.token, "batch_count_record_by_protocol", map[string]interface{}{"days": 0})
	if code != http.StatusOK {
		t.Fatalf("status=%d body=%s", code, raw)
	}
	var bresp struct {
		Success bool                       `json:"success"`
		Message string                     `json:"message"`
		Stats   map[string]json.RawMessage `json:"stats"`
	}
	if err := json.Unmarshal([]byte(raw), &bresp); err != nil {
		t.Fatalf("unmarshal batch: %v", err)
	}
	if !bresp.Success {
		t.Fatalf("batch success=false: %s", bresp.Message)
	}

	// 逐模型接口作为基准
	perModel := map[string]routeCount{}
	for _, m := range []string{"batch-model-A", "batch-model-B"} {
		_, one, oneRaw := callUserRoute(t, fx.token, "count_record_by_protocol", map[string]interface{}{"model_name": m, "days": 0})
		var d struct {
			Success bool       `json:"success"`
			Data    routeCount `json:"data"`
		}
		if err := json.Unmarshal([]byte(oneRaw), &d); err != nil || !d.Success {
			t.Fatalf("per-model %s: err=%v raw=%s (one=%v)", m, err, oneRaw, one)
		}
		perModel[m] = d.Data
	}
	if perModel["batch-model-A"].Anthropic != 3 || perModel["batch-model-A"].OpenAI != 2 {
		t.Fatalf("基准异常 model-A=%+v, want anthropic=3 openai=2", perModel["batch-model-A"])
	}

	// 本人 3 条路由都必须出现在批量结果里，且同模型的两条路由计数相同
	want := map[string]routeCount{
		"batch-model-A|1": perModel["batch-model-A"],
		"batch-model-A|2": perModel["batch-model-A"],
		"batch-model-B|2": perModel["batch-model-B"],
	}
	if len(bresp.Stats) != len(want) {
		t.Errorf("批量结果路由数=%d, want %d: %s", len(bresp.Stats), len(want), raw)
	}
	for key, routeID := range fx.routes {
		if key == "mallory|mallory-model-M|1" {
			if _, ok := bresp.Stats[utoa(routeID)]; ok {
				t.Errorf("批量结果泄露了其它用户的路由 #%d", routeID)
			}
			continue
		}
		var got routeCount
		rawStat, ok := bresp.Stats[utoa(routeID)]
		if !ok {
			t.Errorf("路由 %s (#%d) 缺失于批量结果", key, routeID)
			continue
		}
		if err := json.Unmarshal(rawStat, &got); err != nil {
			t.Fatalf("unmarshal stat %s: %v", key, err)
		}
		if got != want[key] {
			t.Errorf("路由 %s = %+v, want %+v（应与逐模型接口一致）", key, got, want[key])
		}
		if got.Total != got.Anthropic+got.OpenAI {
			t.Errorf("路由 %s total=%d != anthropic+openai=%d", key, got.Total, got.Anthropic+got.OpenAI)
		}
	}
}

// TestUserAIRouteBatchCount_SpanFiltering 天档 / 小时档过滤与逐模型接口一致
func TestUserAIRouteBatchCount_SpanFiltering(t *testing.T) {
	cleanup := initTestEnv(t)
	defer cleanup()
	fx := setupBatchRouteUser(t)

	// 近期（窗口内）3 条 + 4 天前（窗口外）2 条
	for i := 0; i < 3; i++ {
		saveRouteTxn(t, fx.userID, "alice", "batch-model-A", protocol.AgentProtocolType_Anthropic)
	}
	for i := 0; i < 2; i++ {
		saveRouteTxnAged(t, "alice", "batch-model-A", 4*24*time.Hour)
	}

	for _, span := range []int{9, 2, 1, -1, -12} {
		_, _, raw := callUserRoute(t, fx.token, "batch_count_record_by_protocol", map[string]interface{}{"days": span})
		var bresp struct {
			Success bool                       `json:"success"`
			Stats   map[string]json.RawMessage `json:"stats"`
		}
		if err := json.Unmarshal([]byte(raw), &bresp); err != nil || !bresp.Success {
			t.Fatalf("span=%d batch: err=%v raw=%s", span, err, raw)
		}
		var got routeCount
		if err := json.Unmarshal(bresp.Stats[utoa(fx.routes["batch-model-A|1"])], &got); err != nil {
			t.Fatalf("span=%d unmarshal: %v", span, err)
		}
		_, _, oneRaw := callUserRoute(t, fx.token, "count_record_by_protocol", map[string]interface{}{"model_name": "batch-model-A", "days": span})
		var d struct {
			Data routeCount `json:"data"`
		}
		if err := json.Unmarshal([]byte(oneRaw), &d); err != nil {
			t.Fatalf("span=%d unmarshal per-model: %v", span, err)
		}
		if got.Anthropic != d.Data.Anthropic || got.OpenAI != d.Data.OpenAI {
			t.Errorf("span=%d 批量=%+v 与逐模型=%+v 不一致", span, got, d.Data)
		}
		// 窗口内恒为 3 条（4 天前的记录仅在 9 天档出现）
		if span != 9 && got.Anthropic != 3 {
			t.Errorf("span=%d anthropic=%d, want 3（4 天前的记录应在窗口外）", span, got.Anthropic)
		}
		if span == 9 && got.Anthropic != 5 {
			t.Errorf("span=9 anthropic=%d, want 5（含 4 天前的 2 条）", got.Anthropic)
		}
	}
}

// TestUserAIRouteBatchCount_RequiresLogin 未登录 → success=false
func TestUserAIRouteBatchCount_RequiresLogin(t *testing.T) {
	cleanup := initTestEnv(t)
	defer cleanup()

	code, parsed, raw := callUserRoute(t, "", "batch_count_record_by_protocol", map[string]interface{}{"days": 1})
	if code != http.StatusOK {
		t.Fatalf("status=%d body=%s", code, raw)
	}
	if string(parsed["success"]) != "false" {
		t.Errorf("未登录应 success=false, got %s", raw)
	}
}

func utoa(v uint64) string { return strconv.FormatUint(v, 10) }
