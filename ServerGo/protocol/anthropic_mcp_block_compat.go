package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// ============================================================================
// Anthropic 源站专属内容块降级（跨源站兼容）—— 20261207 阶段DJ
// ============================================================================
//
// 背景（2026-12-04 生产事故，Claude Code 会话 ea3584b9…）：
//   智谱 GLM 的 Anthropic 兼容端点会在一条 assistant 消息里返回「内置服务端 MCP 工具」的
//   内容块 —— mcp_tool_use（调用）与 mcp_tool_result（结果，如 webReader 读回的网页全文）。
//   Claude Code 把它们原样写进对话历史，此后每个请求都会回放。该会话因源站 429 故障
//   转移到 MiniMax 后，MiniMax 对这两个块类型直接返回 400 (2013)
//   "unsupported content type 'mcp_tool_use'"；400 又不属于故障转移错误，会话粘性映射
//   一直停在 MiniMax 上，用户反复「继续」均失败。
//
// 处理：把这两个块降级为标准 text 块（任何 Anthropic 兼容源站都认），信息不丢：
//   - mcp_tool_use    → "[Server MCP tool call] server=… name=… id=…\nInput:\n{…}"
//   - mcp_tool_result → "[Server MCP tool result] id=…[ is_error]\nOutput:\n…"
//   何时降级由调用方（proxy）决定：只对「明确拒绝该块类型」的源站执行，
//   原生支持它的源站（如智谱）仍收到原始块。

const (
	// AnthropicBlockTypeMCPToolUse 源站内置服务端 MCP 工具的「调用」内容块（位于 assistant 消息）：
	// {"type":"mcp_tool_use","id":"call_…","name":"webReader","server_name":"web_reader","input":{…}}
	AnthropicBlockTypeMCPToolUse = "mcp_tool_use"
	// AnthropicBlockTypeMCPToolResult 与调用块配对的「结果」内容块（同一条 assistant 消息内，
	// tool_use_id 对应调用块的 id）：
	// {"type":"mcp_tool_result","tool_use_id":"call_…","is_error":false,"content":"…" 或 [内容块]}
	AnthropicBlockTypeMCPToolResult = "mcp_tool_result"
)

// AnthropicMCPContentBlockTypes 可降级的源站专属 MCP 内容块类型。
// 调用块与结果块必须成对出现，降级时作为一个整体处理（源站通常只报第一个不认识的块类型）。
var AnthropicMCPContentBlockTypes = []string{
	AnthropicBlockTypeMCPToolUse,
	AnthropicBlockTypeMCPToolResult,
}

// IsAnthropicMCPContentBlockType 判断块类型是否属于可降级的源站专属 MCP 内容块。
func IsAnthropicMCPContentBlockType(blockType string) bool {
	return blockType == AnthropicBlockTypeMCPToolUse || blockType == AnthropicBlockTypeMCPToolResult
}

// AnthropicRequestHasMCPContentBlocks 快速预检：请求体里是否出现 mcp_tool_use / mcp_tool_result 字样。
// 只做字节级子串匹配、不解析 JSON，因此可能误报（如工具输出文本里恰好出现该字符串）——
// 误报只会让调用方多做一次精确解析（DowngradeAnthropicMCPContentBlocks 返回 0 个块），不会改变请求。
func AnthropicRequestHasMCPContentBlocks(body []byte) bool {
	for _, blockType := range AnthropicMCPContentBlockTypes {
		if bytes.Contains(body, []byte(`"`+blockType+`"`)) {
			return true
		}
	}
	return false
}

// MCPContentBlockTypesInUpstreamError 从源站 4xx 错误体中识别其拒绝的 MCP 内容块类型。
// 判定规则：错误体（不区分大小写）里出现块类型名即算。例如 MiniMax 的真实错误体
// {"type":"error","error":{"type":"invalid_request_error","message":"invalid params, messages.299.content.2:
// unsupported content type 'mcp_tool_use' (2013)"}} 命中 mcp_tool_use。
// 未出现任何 MCP 块类型名时返回 nil。
func MCPContentBlockTypesInUpstreamError(errBody []byte) []string {
	if len(errBody) == 0 {
		return nil
	}
	lower := strings.ToLower(string(errBody))
	var rejected []string
	for _, blockType := range AnthropicMCPContentBlockTypes {
		if strings.Contains(lower, blockType) {
			rejected = append(rejected, blockType)
		}
	}
	return rejected
}

// DowngradeAnthropicMCPContentBlocks 把 Anthropic Messages 请求体 messages[*].content[*] 中的
// 源站专属 MCP 内容块（mcp_tool_use / mcp_tool_result）降级为标准 text 块。
//
// 返回值：
//   - downgraded：降级后的请求体；不含此类块时原样返回 body（字节级不变）
//   - count：降级的块数量
//   - err：请求体不是合法 JSON 对象（此时不降级，调用方应按原始请求体处理）
//
// 只改写命中的内容块，其余字段原值保留；数值按原始字面量回写（不经过 float64），
// 不错误转义 < > &，尽量贴近原始请求体。
func DowngradeAnthropicMCPContentBlocks(body []byte) (downgraded []byte, count int, err error) {
	if !AnthropicRequestHasMCPContentBlocks(body) {
		return body, 0, nil
	}

	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber() // 数值保留原始字面量：超过 float64 精度的整数（如雪花 ID）不会被改写
	var payload any
	if err := dec.Decode(&payload); err != nil {
		return nil, 0, fmt.Errorf("invalid anthropic request body: %w", err)
	}
	if dec.More() {
		// 顶层对象之后还有内容：请求体本身不合法，不降级，交给源站按原样判定
		return nil, 0, fmt.Errorf("invalid anthropic request body: unexpected trailing data")
	}

	root, ok := payload.(map[string]any)
	if !ok {
		return body, 0, nil
	}
	messages, _ := root["messages"].([]any)
	downgradedCount := 0
	for _, message := range messages {
		msg, ok := message.(map[string]any)
		if !ok {
			continue
		}
		blocks, ok := msg["content"].([]any)
		if !ok {
			continue // 字符串形态的 content 不含内容块
		}
		for i, item := range blocks {
			block, ok := item.(map[string]any)
			if !ok {
				continue
			}
			blockType, _ := block["type"].(string)
			if !IsAnthropicMCPContentBlockType(blockType) {
				continue
			}
			blocks[i] = downgradeAnthropicMCPContentBlock(blockType, block)
			downgradedCount++
		}
	}
	if downgradedCount == 0 {
		return body, 0, nil
	}

	var buf bytes.Buffer
	buf.Grow(len(body) + downgradedCount*128)
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(root); err != nil {
		return nil, 0, err
	}
	// json.Encoder.Encode 会在末尾追加换行，请求体不需要
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), downgradedCount, nil
}

// downgradeAnthropicMCPContentBlock 把单个 MCP 内容块降级为 text 块。
// 块上的 cache_control 原样带过去（text 块同样支持），避免丢掉缓存断点。
func downgradeAnthropicMCPContentBlock(blockType string, block map[string]any) map[string]any {
	downgraded := map[string]any{"type": "text"}
	if cacheControl, ok := block["cache_control"]; ok {
		downgraded["cache_control"] = cacheControl
	}
	if blockType == AnthropicBlockTypeMCPToolUse {
		downgraded["text"] = mcpToolUseBlockText(
			jsonStringField(block, "server_name"), jsonStringField(block, "name"), jsonStringField(block, "id"), block["input"])
		return downgraded
	}
	isError, _ := block["is_error"].(bool)
	downgraded["text"] = mcpToolResultBlockText(jsonStringField(block, "tool_use_id"), isError, block["content"])
	return downgraded
}

// mcpToolUseBlockText mcp_tool_use 块的文本表示（直连降级与协议转换器共用）。
func mcpToolUseBlockText(serverName, name, id string, input any) string {
	if input == nil {
		input = map[string]any{} // 缺省 input 等价于无参调用
	}
	return fmt.Sprintf("[Server MCP tool call] server=%s name=%s id=%s\nInput:\n%s", serverName, name, id, compactJSONNoEscape(input))
}

// mcpToolResultBlockText mcp_tool_result 块的文本表示（直连降级与协议转换器共用）。
func mcpToolResultBlockText(toolUseID string, isError bool, content any) string {
	errorFlag := ""
	if isError {
		errorFlag = " is_error"
	}
	return fmt.Sprintf("[Server MCP tool result] id=%s%s\nOutput:\n%s", toolUseID, errorFlag, flattenMCPToolResultContent(content))
}

// jsonStringField 读取对象里的字符串字段；缺失或不是字符串时返回空串。
func jsonStringField(object map[string]any, key string) string {
	value, _ := object[key].(string)
	return value
}

// flattenMCPToolResultContent 把 mcp_tool_result 的 content 拍平为纯文本。
// content 可以是字符串，也可以是内容块数组（text / image 等）。
func flattenMCPToolResultContent(content any) string {
	switch value := content.(type) {
	case nil:
		return ""
	case string:
		return value
	case []any:
		parts := make([]string, 0, len(value))
		for _, item := range value {
			if text := mcpToolResultItemText(item); text != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n")
	default:
		return compactJSONNoEscape(content)
	}
}

// mcpToolResultItemText 把 mcp_tool_result.content 数组里的单个项转成文本。
func mcpToolResultItemText(item any) string {
	block, ok := item.(map[string]any)
	if !ok {
		if text, ok := item.(string); ok {
			return text
		}
		return compactJSONNoEscape(item)
	}
	blockType, _ := block["type"].(string)
	switch blockType {
	case "", "text":
		if text, ok := block["text"].(string); ok {
			return text
		}
	case "image":
		return mcpResultImageAsText(block)
	}
	return compactJSONNoEscape(item)
}

// mcpResultImageAsText 把结果里的图片项转成文本占位。
// text 块里的图片无法再作为图片呈现：URL 形态保留链接；base64 形态只留占位 ——
// 把几十万字符的 base64 塞进上下文除了浪费 token，还可能把请求顶出上下文窗口。
func mcpResultImageAsText(block map[string]any) string {
	source, _ := block["source"].(map[string]any)
	sourceType, _ := source["type"].(string)
	switch sourceType {
	case "url":
		if url, _ := source["url"].(string); url != "" {
			return "[image] " + url
		}
	case "base64":
		mediaType, _ := source["media_type"].(string)
		if mediaType == "" {
			mediaType = "image"
		}
		data, _ := source["data"].(string)
		return fmt.Sprintf("[image %s, %d bytes base64 omitted]", mediaType, len(data))
	}
	return "[image]"
}

// compactJSONNoEscape 紧凑序列化为单行 JSON，且不额外转义小于号、大于号、与号这三个字符。
func compactJSONNoEscape(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return ""
	}
	return strings.TrimSuffix(buf.String(), "\n")
}
