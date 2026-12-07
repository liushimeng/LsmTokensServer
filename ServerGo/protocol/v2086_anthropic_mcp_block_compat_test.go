package protocol

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// 20261207 阶段DJ: 源站专属 MCP 内容块（mcp_tool_use / mcp_tool_result）降级回归测试
//
// 背景：智谱 GLM 的 Anthropic 兼容端点在 assistant 消息里返回内置服务端 MCP 工具块
// （mcp_tool_use / mcp_tool_result），Claude Code 原样写入对话历史并逐请求回放；
// 会话故障转移到 MiniMax 后稳定 400 (2013) "unsupported content type 'mcp_tool_use'"。

// v2086MiniMaxRejectedUseError MiniMax-M4 Anthropic 兼容端点对生产请求的真实 400 响应体（2026-12-07 抓取）
const v2086MiniMaxRejectedUseError = `{"type":"error","error":{"type":"invalid_request_error","message":"invalid params, messages.299.content.2: unsupported content type 'mcp_tool_use' (2013)"},"request_id":"0765386d1fc8bfc903fcb77dfc33f46f"}`

// v2086MiniMaxRejectedResultError 只带 mcp_tool_result 的最小请求的真实 400 响应体（同日抓取）
const v2086MiniMaxRejectedResultError = `{"type":"error","error":{"type":"invalid_request_error","message":"invalid params, messages.1.content.0: unsupported content type 'mcp_tool_result' (2013)"},"request_id":"07653d6616ffad21c3623338fe45c649"}`

// v2086ProductionShapeRequest 按生产事故请求（会话 ea3584b9…，messages[299]）的块序列 1:1 裁剪：
// thinking → text → mcp_tool_use → mcp_tool_result → text → thinking → text → tool_use，
// 其后是承载 tool_use 结果的 user 消息，以及 Claude Code 的 mid-conversation system 消息。
const v2086ProductionShapeRequest = `{"model":"liusm191-ai-model","max_tokens":32000,"stream":true,` +
	`"output_config":{"effort":"high"},` +
	`"system":[{"type":"text","text":"You are Claude Code <v>2.1.296</v>","cache_control":{"type":"ephemeral"}},{"type":"text","text":"second"}],` +
	`"metadata":{"user_id":"{\"device_id\":\"e70e\",\"account_uuid\":\"\",\"session_id\":\"ea3584b9-0270-414e-9ff6-a7b2f8cbe0c3\"}"},` +
	`"tools":[{"name":"Bash","description":"Run a command","input_schema":{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}}],` +
	`"messages":[` +
	`{"role":"user","content":"看看 Mapbox BUILD 2026 的数据"},` +
	`{"role":"assistant","content":[` +
	`{"type":"thinking","thinking":"Can't pin the date from the static HTML.","signature":"a42Lyucn9xY8veTJTinBmpBF7W+4Wv72KXchzHTo2kOELqsPrawchblsGue91w"},` +
	`{"type":"text","text":"**Z.ai Built-in Tool: webReader**\n\n**Input:**\n{\"url\":\"https://www.mapbox.com/blog/top-announcements-from-build-with-mapbox-2026\"}\n*Executing on server...*\n"},` +
	`{"type":"mcp_tool_use","id":"call_44a646747ba742d3b164c1ea","name":"webReader","server_name":"web_reader","input":{"url":"https://www.mapbox.com/blog/top-announcements-from-build-with-mapbox-2026","return_format":"text","retain_images":false,"timeout":30}},` +
	`{"type":"mcp_tool_result","tool_use_id":"call_44a646747ba742d3b164c1ea","is_error":false,"content":[{"type":"text","text":"{\"title\": \"Top announcements from BUILD with Mapbox 2026\", \"stats\": [\"45,000 apps\", \"98%\"] }"}]},` +
	`{"type":"text","text":"**Output:**\n**webReader_result_summary:** [{\"text\": {\"title\": \"Top announcements from BUILD with Mapbox 2026\""},` +
	`{"type":"thinking","thinking":"The reader confirms all the Mapbox numbers but no date.","signature":"gS3nJnexePpT34bn58DI7isoFCbt0n12RGe4x2B2S3gFCLcW32iS32dzSv29PA"},` +
	`{"type":"text","text":"Mapbox 数字全部复核一致，但页面日期两路读到的不一样。"},` +
	`{"type":"tool_use","id":"call_fdcfe123cca04e008bafd6ac","name":"Bash","input":{"command":"PYTHONPATH=src .venv/bin/python - <<'PY'\np='inputs/a.md'\nPY","timeout":600000}}` +
	`]},` +
	`{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_fdcfe123cca04e008bafd6ac","is_error":false,"content":"article 22.2 expanded"}]},` +
	`{"role":"system","content":"<total_tokens>14671029 tokens left>"}` +
	`]}`

// v2086DecodeUseNumber 按 DowngradeAnthropicMCPContentBlocks 的方式解码（数值保留字面量），供对比。
func v2086DecodeUseNumber(t *testing.T, body []byte) map[string]any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var payload map[string]any
	if err := dec.Decode(&payload); err != nil {
		t.Fatalf("decode failed: %v", err)
	}
	return payload
}

// v2086AssistantBlocks 取 messages[0]（assistant）的内容块数组。
func v2086AssistantBlocks(t *testing.T, body []byte) []any {
	t.Helper()
	messages := v2086DecodeUseNumber(t, body)["messages"].([]any)
	return messages[0].(map[string]any)["content"].([]any)
}

// TestV2086_Downgrade_ProductionShape 生产请求形态：只把两个 MCP 块换成 text，其余逐块、逐字段不变
func TestV2086_Downgrade_ProductionShape(t *testing.T) {
	body := []byte(v2086ProductionShapeRequest)
	downgraded, count, err := DowngradeAnthropicMCPContentBlocks(body)
	if err != nil {
		t.Fatalf("downgrade failed: %v", err)
	}
	if count != 2 {
		t.Fatalf("downgraded block count = %d, want 2", count)
	}
	if bytes.HasSuffix(downgraded, []byte("\n")) {
		t.Fatalf("downgraded body must not end with a newline")
	}

	want := v2086DecodeUseNumber(t, body)
	got := v2086DecodeUseNumber(t, downgraded)

	// 顶层其它字段原样保留（system / tools / metadata / output_config / model / max_tokens / stream）
	for _, key := range []string{"model", "max_tokens", "stream", "output_config", "system", "metadata", "tools"} {
		if !reflect.DeepEqual(got[key], want[key]) {
			t.Errorf("top-level field %q changed:\n got=%v\nwant=%v", key, got[key], want[key])
		}
	}

	wantMessages := want["messages"].([]any)
	gotMessages := got["messages"].([]any)
	if len(gotMessages) != len(wantMessages) {
		t.Fatalf("message count = %d, want %d", len(gotMessages), len(wantMessages))
	}

	// messages[0]：字符串 content 的 user 消息不变
	if !reflect.DeepEqual(gotMessages[0], wantMessages[0]) {
		t.Errorf("messages[0] changed:\n got=%v\nwant=%v", gotMessages[0], wantMessages[0])
	}

	// messages[1]：assistant，块数量与顺序不变，仅 content[2] / content[3] 被替换
	wantBlocks := wantMessages[1].(map[string]any)["content"].([]any)
	gotBlocks := gotMessages[1].(map[string]any)["content"].([]any)
	if len(gotBlocks) != len(wantBlocks) {
		t.Fatalf("assistant block count = %d, want %d", len(gotBlocks), len(wantBlocks))
	}
	if got := gotMessages[1].(map[string]any)["role"]; got != "assistant" {
		t.Errorf("assistant role = %v", got)
	}
	var gotTypes []string
	for _, block := range gotBlocks {
		gotTypes = append(gotTypes, block.(map[string]any)["type"].(string))
	}
	wantTypes := []string{"thinking", "text", "text", "text", "text", "thinking", "text", "tool_use"}
	if !reflect.DeepEqual(gotTypes, wantTypes) {
		t.Fatalf("assistant block types = %v, want %v", gotTypes, wantTypes)
	}
	for i := range wantBlocks {
		if i == 2 || i == 3 {
			continue
		}
		if !reflect.DeepEqual(gotBlocks[i], wantBlocks[i]) {
			t.Errorf("assistant content[%d] changed:\n got=%v\nwant=%v", i, gotBlocks[i], wantBlocks[i])
		}
	}

	wantCallText := "[Server MCP tool call] server=web_reader name=webReader id=call_44a646747ba742d3b164c1ea\n" +
		"Input:\n" +
		`{"retain_images":false,"return_format":"text","timeout":30,"url":"https://www.mapbox.com/blog/top-announcements-from-build-with-mapbox-2026"}`
	if got := gotBlocks[2].(map[string]any)["text"]; got != wantCallText {
		t.Errorf("content[2] text:\n got=%q\nwant=%q", got, wantCallText)
	}
	if got := len(gotBlocks[2].(map[string]any)); got != 2 {
		t.Errorf("content[2] should only have type+text, got %d keys", got)
	}
	wantResultText := "[Server MCP tool result] id=call_44a646747ba742d3b164c1ea\n" +
		"Output:\n" +
		`{"title": "Top announcements from BUILD with Mapbox 2026", "stats": ["45,000 apps", "98%"] }`
	if got := gotBlocks[3].(map[string]any)["text"]; got != wantResultText {
		t.Errorf("content[3] text:\n got=%q\nwant=%q", got, wantResultText)
	}

	// messages[2]（tool_result）与 messages[3]（mid-conversation system 消息）不变
	if !reflect.DeepEqual(gotMessages[2], wantMessages[2]) {
		t.Errorf("messages[2] changed:\n got=%v\nwant=%v", gotMessages[2], wantMessages[2])
	}
	if !reflect.DeepEqual(gotMessages[3], wantMessages[3]) {
		t.Errorf("messages[3] changed:\n got=%v\nwant=%v", gotMessages[3], wantMessages[3])
	}

	// 原始请求体不被修改
	if string(body) != v2086ProductionShapeRequest {
		t.Errorf("input body must not be mutated")
	}
}

// TestV2086_Downgrade_ResultContentVariants 各形态 mcp_tool_result.content 的文本表示
func TestV2086_Downgrade_ResultContentVariants(t *testing.T) {
	tests := []struct {
		name     string
		block    string
		wantText string
	}{
		{
			name:     "content 为字符串 + is_error",
			block:    `{"type":"mcp_tool_result","tool_use_id":"call_1","is_error":true,"content":"boom"}`,
			wantText: "[Server MCP tool result] id=call_1 is_error\nOutput:\nboom",
		},
		{
			name:     "content 缺省",
			block:    `{"type":"mcp_tool_result","tool_use_id":"call_2"}`,
			wantText: "[Server MCP tool result] id=call_2\nOutput:\n",
		},
		{
			name:     "content 为多个 text 块（空块跳过）",
			block:    `{"type":"mcp_tool_result","tool_use_id":"call_3","content":[{"type":"text","text":"first"},{"type":"text","text":""},{"type":"text","text":"second"}]}`,
			wantText: "[Server MCP tool result] id=call_3\nOutput:\nfirst\nsecond",
		},
		{
			name:     "content 含 URL 图片：保留链接",
			block:    `{"type":"mcp_tool_result","tool_use_id":"call_4","content":[{"type":"image","source":{"type":"url","url":"https://example.com/a.png"}}]}`,
			wantText: "[Server MCP tool result] id=call_4\nOutput:\n[image] https://example.com/a.png",
		},
		{
			name:     "content 含 base64 图片：只留占位，不把 base64 塞进上下文",
			block:    `{"type":"mcp_tool_result","tool_use_id":"call_5","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}]}`,
			wantText: "[Server MCP tool result] id=call_5\nOutput:\n[image image/png, 12 bytes base64 omitted]",
		},
		{
			name:     "content 含其它类型块：保留紧凑 JSON",
			block:    `{"type":"mcp_tool_result","tool_use_id":"call_6","is_error":false,"content":[{"type":"resource","uri":"file:///a.txt","text":"x < y"}]}`,
			wantText: "[Server MCP tool result] id=call_6\nOutput:\n{\"text\":\"x < y\",\"type\":\"resource\",\"uri\":\"file:///a.txt\"}",
		},
		{
			name:     "content 不是字符串也不是数组：保留紧凑 JSON",
			block:    `{"type":"mcp_tool_result","tool_use_id":"call_7","content":{"nested":true}}`,
			wantText: "[Server MCP tool result] id=call_7\nOutput:\n{\"nested\":true}",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := []byte(`{"model":"m","messages":[{"role":"assistant","content":[` + tt.block + `]}]}`)
			downgraded, count, err := DowngradeAnthropicMCPContentBlocks(body)
			if err != nil {
				t.Fatalf("downgrade failed: %v", err)
			}
			if count != 1 {
				t.Fatalf("downgraded block count = %d, want 1", count)
			}
			blocks := v2086AssistantBlocks(t, downgraded)
			if len(blocks) != 1 {
				t.Fatalf("block count = %d, want 1", len(blocks))
			}
			got := blocks[0].(map[string]any)
			if got["type"] != "text" {
				t.Fatalf("block type = %v, want text", got["type"])
			}
			if got["text"] != tt.wantText {
				t.Errorf("text:\n got=%q\nwant=%q", got["text"], tt.wantText)
			}
			// is_error / tool_use_id / content 等原字段不得残留在 text 块上
			for _, key := range []string{"is_error", "tool_use_id", "content", "id", "name", "server_name", "input"} {
				if _, exists := got[key]; exists {
					t.Errorf("downgraded block should not keep field %q: %v", key, got)
				}
			}
		})
	}
}

// TestV2086_Downgrade_ToolUseVariants mcp_tool_use 的文本表示
func TestV2086_Downgrade_ToolUseVariants(t *testing.T) {
	tests := []struct {
		name     string
		block    string
		wantText string
	}{
		{
			name:     "缺省 server_name / input",
			block:    `{"type":"mcp_tool_use","id":"call_1","name":"webReader"}`,
			wantText: "[Server MCP tool call] server= name=webReader id=call_1\nInput:\n{}",
		},
		{
			name:     "input 为 null",
			block:    `{"type":"mcp_tool_use","id":"call_2","name":"webReader","server_name":"web_reader","input":null}`,
			wantText: "[Server MCP tool call] server=web_reader name=webReader id=call_2\nInput:\n{}",
		},
		{
			name:     "input 里的 < > & 不转义",
			block:    `{"type":"mcp_tool_use","id":"call_3","name":"search","server_name":"s","input":{"q":"a < b && c > d"}}`,
			wantText: "[Server MCP tool call] server=s name=search id=call_3\nInput:\n{\"q\":\"a < b && c > d\"}",
		},
		{
			name:     "字段值不是字符串时按空串处理",
			block:    `{"type":"mcp_tool_use","id":123,"name":["x"],"server_name":"s","input":{}}`,
			wantText: "[Server MCP tool call] server=s name= id=\nInput:\n{}",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := []byte(`{"model":"m","messages":[{"role":"assistant","content":[` + tt.block + `]}]}`)
			downgraded, count, err := DowngradeAnthropicMCPContentBlocks(body)
			if err != nil {
				t.Fatalf("downgrade failed: %v", err)
			}
			if count != 1 {
				t.Fatalf("downgraded block count = %d, want 1", count)
			}
			got := v2086AssistantBlocks(t, downgraded)[0].(map[string]any)
			if got["type"] != "text" || got["text"] != tt.wantText {
				t.Errorf("downgraded block:\n got=%v\nwant type=text text=%q", got, tt.wantText)
			}
		})
	}
}

// TestV2086_Downgrade_NoBlocksReturnsOriginalBytes 不含 MCP 块时请求体字节级不变
func TestV2086_Downgrade_NoBlocksReturnsOriginalBytes(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{
			name: "普通请求",
			body: `{"model":"m","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"text","text":"hello"}]}]}`,
		},
		{
			name: "块类型名只出现在正文里（预检误报）",
			body: `{"model":"m","messages":[{"role":"user","content":"The API rejected \"mcp_tool_use\" and 'mcp_tool_result' blocks"}]}`,
		},
		{
			name: "类型名只是 tool_use 的字符串值（预检误报），不是内容块",
			body: `{"model":"m","messages":[{"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"mcp_tool_use","input":{"q":"mcp_tool_result"}}]}]}`,
		},
		{
			name: "同为 mcp_ 前缀的其它块类型不处理",
			body: `{"model":"m","messages":[{"role":"assistant","content":[{"type":"mcp_tool_usex","text":"keep"},{"type":"mcp_tool_user","id":"u"}]}]}`,
		},
		{
			name: "MCP 块嵌在标准 tool_result.content 里（不是消息顶层块）不处理",
			body: `{"model":"m","messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":[{"type":"mcp_tool_use","id":"call_1","name":"n","input":{}}]}]}]}`,
		},
		{
			name: "顶层不是 JSON 对象",
			body: `[{"type":"mcp_tool_use"}]`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := []byte(tt.body)
			downgraded, count, err := DowngradeAnthropicMCPContentBlocks(body)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if count != 0 {
				t.Errorf("downgraded block count = %d, want 0", count)
			}
			if !bytes.Equal(downgraded, body) {
				t.Errorf("body should be returned unchanged:\n got=%s\nwant=%s", downgraded, body)
			}
		})
	}
}

// TestV2086_Downgrade_PreservesNumbersAndEscapes 降级需要整体重新序列化：数值字面量、非 ASCII、< > & 都不能被改写
func TestV2086_Downgrade_PreservesNumbersAndEscapes(t *testing.T) {
	body := []byte(`{"model":"m","max_tokens":32000,"messages":[{"role":"assistant","content":[` +
		`{"type":"text","text":"<b>&中文😀 ok</b>"},` +
		`{"type":"tool_use","id":"call_1","name":"Bash","input":{"big":12345678901234567890,"f":1.0,"e":1e21,"E":1E+2,"neg":-0.5,"zero":-0}},` +
		`{"type":"mcp_tool_use","id":"call_2","name":"webReader","server_name":"web_reader","input":{"big":98765432109876543210,"f":1.250,"q":"a < b && c > d"}},` +
		`{"type":"mcp_tool_result","tool_use_id":"call_2","content":[{"type":"text","text":"ok"}]}` +
		`]}]}`)
	downgraded, count, err := DowngradeAnthropicMCPContentBlocks(body)
	if err != nil {
		t.Fatalf("downgrade failed: %v", err)
	}
	if count != 2 {
		t.Fatalf("downgraded block count = %d, want 2", count)
	}

	out := string(downgraded)
	// 未命中的 tool_use 块：数值字面量原样（不经 float64 往返）
	for _, literal := range []string{`"big":12345678901234567890`, `"f":1.0`, `"e":1e21`, `"E":1E+2`, `"neg":-0.5`, `"zero":-0`} {
		if !strings.Contains(out, literal) {
			t.Errorf("untouched tool_use input should keep number literal %s, got: %s", literal, out)
		}
	}
	// 降级块 input 的数值同样保留字面量
	if !strings.Contains(out, `98765432109876543210`) || !strings.Contains(out, `1.250`) {
		t.Errorf("downgraded input should keep number literals, got: %s", out)
	}
	// 不额外转义 < > &，非 ASCII 原样输出：输出里不得出现对应的转义序列
	for _, hex := range []string{"003c", "003e", "0026", "4e2d", "1f600"} {
		if strings.Contains(out, "\\u"+hex) {
			t.Errorf("output must not contain the escape sequence for U+%s, got: %s", hex, out)
		}
	}
	for _, raw := range []string{`<b>&中文😀 ok</b>`, `a < b && c > d`} {
		if !strings.Contains(out, raw) {
			t.Errorf("output should contain %q, got: %s", raw, out)
		}
	}

	// 语义等价性：重新解码后，未命中的块与原始请求一致
	want := v2086AssistantBlocks(t, body)
	got := v2086AssistantBlocks(t, downgraded)
	for i := 0; i < 2; i++ {
		if !reflect.DeepEqual(got[i], want[i]) {
			t.Errorf("content[%d] changed:\n got=%v\nwant=%v", i, got[i], want[i])
		}
	}
}

// TestV2086_Downgrade_CacheControlPreserved MCP 块上的 cache_control 断点随 text 块保留
func TestV2086_Downgrade_CacheControlPreserved(t *testing.T) {
	body := []byte(`{"model":"m","messages":[{"role":"assistant","content":[` +
		`{"type":"mcp_tool_use","id":"call_1","name":"n","server_name":"s","input":{},"cache_control":{"type":"ephemeral"}}]}]}`)
	downgraded, count, err := DowngradeAnthropicMCPContentBlocks(body)
	if err != nil {
		t.Fatalf("downgrade failed: %v", err)
	}
	if count != 1 {
		t.Fatalf("downgraded block count = %d, want 1", count)
	}
	got := v2086AssistantBlocks(t, downgraded)[0].(map[string]any)
	wantCacheControl := map[string]any{"type": "ephemeral"}
	if !reflect.DeepEqual(got["cache_control"], wantCacheControl) {
		t.Errorf("cache_control = %v, want %v", got["cache_control"], wantCacheControl)
	}
	if got["type"] != "text" {
		t.Errorf("block type = %v, want text", got["type"])
	}
}

// TestV2086_Downgrade_InvalidJSON 请求体不合法时不降级（交给源站按原样判定）
func TestV2086_Downgrade_InvalidJSON(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{name: "截断的 JSON", body: `{"model":"m","messages":[{"role":"assistant","content":[{"type":"mcp_tool_use"`},
		{name: "顶层对象之后有多余内容", body: `{"model":"m","messages":[{"role":"assistant","content":[{"type":"mcp_tool_use","id":"c"}]}]} trailing`},
		{name: "不是 JSON", body: `{not json "mcp_tool_use"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			downgraded, count, err := DowngradeAnthropicMCPContentBlocks([]byte(tt.body))
			if err == nil {
				t.Fatalf("expected error, got downgraded=%s count=%d", downgraded, count)
			}
			if downgraded != nil || count != 0 {
				t.Errorf("on error must return (nil, 0), got (%s, %d)", downgraded, count)
			}
		})
	}
}

// TestV2086_AnthropicRequestHasMCPContentBlocks 快速预检
func TestV2086_AnthropicRequestHasMCPContentBlocks(t *testing.T) {
	tests := []struct {
		body string
		want bool
	}{
		{body: `{"type":"mcp_tool_use"}`, want: true},
		{body: `{"type" : "mcp_tool_result"}`, want: true},
		{body: `{"type":"mcp_tool_usex"}`, want: false},
		{body: `{"type":"tool_use","name":"mcp_tool_use"}`, want: true},                       // 误报（字符串值恰为类型名）：由精确解析兜底
		{body: `{"type":"text","text":"mentions \"mcp_tool_result\" in prose"}`, want: false}, // 转义引号隔开了首尾引号，不匹配
		{body: `{"type":"text","text":"'mcp_tool_result' in prose"}`, want: false},            // 单引号包裹，不匹配
		{body: `{"model":"m"}`, want: false},
		{body: ``, want: false},
	}
	for _, tt := range tests {
		if got := AnthropicRequestHasMCPContentBlocks([]byte(tt.body)); got != tt.want {
			t.Errorf("AnthropicRequestHasMCPContentBlocks(%q) = %v, want %v", tt.body, got, tt.want)
		}
	}
}

// TestV2086_MCPContentBlockTypesInUpstreamError 用 MiniMax 的真实错误体验验识别规则
func TestV2086_MCPContentBlockTypesInUpstreamError(t *testing.T) {
	tests := []struct {
		name    string
		errBody string
		want    []string
	}{
		{name: "MiniMax 真实错误：拒绝 mcp_tool_use", errBody: v2086MiniMaxRejectedUseError, want: []string{"mcp_tool_use"}},
		{name: "MiniMax 真实错误：拒绝 mcp_tool_result", errBody: v2086MiniMaxRejectedResultError, want: []string{"mcp_tool_result"}},
		{name: "同时点名两个类型", errBody: `unsupported content types: mcp_tool_use, mcp_tool_result`, want: []string{"mcp_tool_use", "mcp_tool_result"}},
		{name: "大小写不敏感", errBody: `Unsupported Content Type 'MCP_TOOL_USE'`, want: []string{"mcp_tool_use"}},
		{name: "SSE 错误事件形态", errBody: "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"invalid_request_error\",\"message\":\"unsupported content type 'mcp_tool_use'\"}}\n\n", want: []string{"mcp_tool_use"}},
		{name: "与 MCP 块无关的 400", errBody: `{"type":"error","error":{"type":"invalid_request_error","message":"max_tokens: must be greater than zero"}}`, want: nil},
		{name: "标准 tool_use 块被拒不算", errBody: `{"error":{"message":"messages.3: unexpected tool_use_id for tool_use"}}`, want: nil},
		{name: "空响应体", errBody: ``, want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := MCPContentBlockTypesInUpstreamError([]byte(tt.errBody))
			if len(got) != len(tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("got %v, want %v", got, tt.want)
				}
			}
		})
	}
}

// TestV2086_AnthropicToOpenAI_MCPBlocksBecomeText 协议转换器路径：MCP 块转为文本，不再被静默丢弃
func TestV2086_AnthropicToOpenAI_MCPBlocksBecomeText(t *testing.T) {
	body := []byte(`{"model":"liusm191-ai-model","max_tokens":1024,"messages":[` +
		`{"role":"user","content":"查资料"},` +
		`{"role":"assistant","content":[` +
		`{"type":"thinking","thinking":"need to read the page"},` +
		`{"type":"mcp_tool_use","id":"call_44a646747ba742d3b164c1ea","name":"webReader","server_name":"web_reader","input":{"url":"https://www.mapbox.com/blog/x","timeout":30}},` +
		`{"type":"mcp_tool_result","tool_use_id":"call_44a646747ba742d3b164c1ea","is_error":false,"content":[{"type":"text","text":"{\"title\": \"Top announcements\"}"}]},` +
		`{"type":"tool_use","id":"call_fdcfe123cca04e008bafd6ac","name":"Bash","input":{"command":"ls"}}` +
		`]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_fdcfe123cca04e008bafd6ac","content":"a.md"}]}` +
		`]}`)

	converted, _, _, err := ConvertProtocolRequestBody(body, "a2o")
	if err != nil {
		t.Fatalf("convert failed: %v", err)
	}
	req, ok := converted.(*OpenAIChatCompletionRequest)
	if !ok {
		t.Fatalf("converted type = %T", converted)
	}
	// 无 system：user → user；assistant → assistant（本消息没有 tool_result，不拆出 tool 消息）；
	// 仅含 tool_result 的 user → 只有 tool 消息
	if len(req.Messages) != 3 {
		t.Fatalf("message count = %d, want 3 (user, assistant, tool), got %+v", len(req.Messages), req.Messages)
	}
	assistant := req.Messages[1]
	if assistant.Role != "assistant" {
		t.Fatalf("messages[1] role = %q", assistant.Role)
	}
	content, _ := assistant.Content.(string)
	for _, want := range []string{
		"need to read the page",
		"[Server MCP tool call] server=web_reader name=webReader id=call_44a646747ba742d3b164c1ea\nInput:\n{\"timeout\":30,\"url\":\"https://www.mapbox.com/blog/x\"}",
		"[Server MCP tool result] id=call_44a646747ba742d3b164c1ea\nOutput:\n{\"title\": \"Top announcements\"}",
	} {
		if !strings.Contains(content, want) {
			t.Errorf("assistant content missing %q, got:\n%s", want, content)
		}
	}
	// 块的相对顺序：thinking → 调用 → 结果
	callIdx, resultIdx, thinkingIdx := strings.Index(content, "[Server MCP tool call]"), strings.Index(content, "[Server MCP tool result]"), strings.Index(content, "need to read the page")
	if !(thinkingIdx < callIdx && callIdx < resultIdx) {
		t.Errorf("block order not preserved (thinking=%d call=%d result=%d):\n%s", thinkingIdx, callIdx, resultIdx, content)
	}
	// 同一消息里的标准 tool_use 不受影响
	if len(assistant.ToolCalls) != 1 || assistant.ToolCalls[0].ID != "call_fdcfe123cca04e008bafd6ac" || assistant.ToolCalls[0].Function.Name != "Bash" {
		t.Errorf("tool_calls = %+v, want the Bash call", assistant.ToolCalls)
	}
	if req.Messages[2].Role != "tool" || req.Messages[2].ToolCallID != "call_fdcfe123cca04e008bafd6ac" {
		t.Errorf("messages[2] = %+v, want tool message for the Bash call", req.Messages[2])
	}
}
