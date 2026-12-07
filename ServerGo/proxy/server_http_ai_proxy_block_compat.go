package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/lishimeng/LsmTokensServer/logger"
	modelsdb "github.com/lishimeng/LsmTokensServer/models"
	"github.com/lishimeng/LsmTokensServer/protocol"
)

// ============================================================================
// 源站内容块兼容：能力记忆 + 原站降级重试 —— 20261207 阶段DJ
// ============================================================================
//
// 适用范围：Anthropic 协议直连路径（客户端 Anthropic 协议 + 源站算法「协议直连」）。
//
// 对话历史里可能带有某个源站专属的内容块（如智谱 GLM 返回的 mcp_tool_use / mcp_tool_result，
// 见 protocol.DowngradeAnthropicMCPContentBlocks）。同一会话故障转移到不认识该块的源站
// （如 MiniMax）时会稳定拿到 400，而 400 不触发故障转移，会话就此卡死。
//
// 处理方式（两层）：
//  1. 反应式：源站 4xx 且错误体点名 MCP 块类型 → 记住「该源站拒绝 MCP 块」，
//     把请求体里的 MCP 块降级为 text 后在**同一源站**重试一次（不换源、不计源站失败）。
//  2. 主动式：记忆有效期内的后续请求，首次发送前就降级，不再每个请求都先吃一次 4xx。
//
// 记忆按源站 ID 隔离：原生支持 MCP 块的源站（智谱）不受影响，仍收到原始请求体。

const (
	// upstreamBlockCompatMemoryTTL 「源站拒绝 MCP 内容块」记忆的有效期。
	// 有效期内带 MCP 块的请求直接降级发送；过期后先发原始请求体 —— 源站仍拒绝就再学一次
	// （多付一次 4xx 往返），源站若已支持则自动恢复原生块。
	upstreamBlockCompatMemoryTTL = time.Hour

	// upstreamErrorBodyPeekLimit 探测源站错误体时的缓存上限（校验类错误体通常只有几百字节）
	upstreamErrorBodyPeekLimit = 64 * 1024

	// upstreamErrorLogSnippetLimit 写日志时保留的源站错误信息长度上限（字符数）
	upstreamErrorLogSnippetLimit = 200
)

var (
	// blockCompatNow 记忆有效期判定用的时钟（测试可替换）
	blockCompatNow = time.Now

	blockCompatMu sync.Mutex
	// endpointRejectsMCPBlocksAt 源站 ID → 最近一次明确拒绝 MCP 内容块的时间
	endpointRejectsMCPBlocksAt = make(map[uint64]time.Time)
)

// endpointRejectsMCPContentBlocks 源站在记忆有效期内是否明确拒绝过 MCP 内容块。
func endpointRejectsMCPContentBlocks(endpointID uint64) bool {
	blockCompatMu.Lock()
	defer blockCompatMu.Unlock()
	learnedAt, ok := endpointRejectsMCPBlocksAt[endpointID]
	return ok && blockCompatNow().Sub(learnedAt) < upstreamBlockCompatMemoryTTL
}

// rememberEndpointRejectsMCPContentBlocks 记住「该源站拒绝 MCP 内容块」。
func rememberEndpointRejectsMCPContentBlocks(endpointID uint64) {
	blockCompatMu.Lock()
	defer blockCompatMu.Unlock()
	endpointRejectsMCPBlocksAt[endpointID] = blockCompatNow()
}

// resetBlockCompatMemoryForTest 清空能力记忆并恢复默认时钟（仅供测试使用）。
func resetBlockCompatMemoryForTest() {
	blockCompatMu.Lock()
	endpointRejectsMCPBlocksAt = make(map[uint64]time.Time)
	blockCompatMu.Unlock()
	blockCompatNow = time.Now
}

// mcpBlockDowngradeApplicable 本次转发是否属于需要做 MCP 内容块兼容的路径：
// 仅 Anthropic 协议直连（协议转换器路径由转换器自行处理，OpenAI 协议没有此类块）。
func mcpBlockDowngradeApplicable(clientProtocolType, endpointAlgorithmType int) bool {
	return endpointAlgorithmType == modelsdb.DstEndPointAlgorithmType_Direct &&
		clientProtocolType == protocol.AgentProtocolType_Anthropic
}

// downgradeBodyForRejectedMCPBlocks 判断源站的 4xx 响应是否在拒绝 MCP 内容块；是则返回降级后的请求体。
//
// 未命中（状态码不符 / 错误体没有点名 MCP 块类型 / 请求体里其实没有 MCP 块）时返回 (nil, 0)，
// resp 的响应体已原样复位，调用方照常透传给客户端。
// 命中时 resp 的响应体已被关闭丢弃，调用方必须用返回的请求体重试，不能再把 resp 返回给客户端。
func downgradeBodyForRejectedMCPBlocks(resp *http.Response, body []byte, endpointID uint64) ([]byte, int) {
	if resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusUnprocessableEntity {
		return nil, 0
	}
	errBody, err := peekAndRestoreResponseBody(resp)
	if err != nil {
		logger.Printf("[PROXY] Failed to read upstream error body from endpointID=%d (status %d): %v",
			endpointID, resp.StatusCode, err)
	}
	rejected := protocol.MCPContentBlockTypesInUpstreamError(errBody)
	if len(rejected) == 0 {
		return nil, 0
	}

	downgraded, count, downgradeErr := protocol.DowngradeAnthropicMCPContentBlocks(body)
	if downgradeErr != nil || count == 0 {
		// 无法降级（请求体不合法，或预检把正文里出现的块类型字符串误当成了内容块）：
		// 不记能力（下次还得重新判断），保持原错误响应透传。
		logger.Printf("[PROXY] endpointID=%d rejected %s but request has no downgradable MCP content block(s) (count=%d, err=%v), forwarding error as-is",
			endpointID, strings.Join(rejected, ","), count, downgradeErr)
		return nil, 0
	}

	rememberEndpointRejectsMCPContentBlocks(endpointID)
	resp.Body.Close()
	logger.Printf("[PROXY] endpointID=%d rejected MCP content block(s) [%s] with status %d (%s), retrying same endpoint with %d block(s) downgraded to text",
		endpointID, strings.Join(rejected, ","), resp.StatusCode, upstreamErrorLogSnippet(errBody), count)
	return downgraded, count
}

// peekAndRestoreResponseBody 读完响应体供调用方检查，并把响应体在 resp 上原样复位
// （Content-Length 保持复位前的值），之后仍可照常透传给客户端。
func peekAndRestoreResponseBody(resp *http.Response) ([]byte, error) {
	contentLength := resp.ContentLength
	peek, err := io.ReadAll(io.LimitReader(resp.Body, upstreamErrorBodyPeekLimit+1))
	if len(peek) > upstreamErrorBodyPeekLimit {
		// 超出探测上限：peek 里已有「上限 + 1」字节，剩余部分同样读完，
		// 保证复位后透传给客户端的响应体一字节不少
		rest, restErr := io.ReadAll(resp.Body)
		peek = append(peek, rest...)
		if restErr != nil {
			err = restErr
		}
	}
	resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(peek))
	resp.ContentLength = contentLength
	return peek, err
}

// upstreamErrorLogSnippet 从源站错误体里取出错误信息，压成单行并截断，供写日志。
// 依次尝试 error.message / message / error（字符串）/ msg；取不到（如 SSE 错误事件）时回退为整个响应体。
func upstreamErrorLogSnippet(errBody []byte) string {
	message := ""
	var payload map[string]any
	if json.Unmarshal(errBody, &payload) == nil {
		if nested, _ := payload["error"].(map[string]any); nested != nil {
			message, _ = nested["message"].(string)
		}
		if message == "" {
			message, _ = payload["error"].(string)
		}
		if message == "" {
			message, _ = payload["message"].(string)
		}
		if message == "" {
			message, _ = payload["msg"].(string)
		}
	}
	if message == "" {
		message = string(errBody)
	}

	// 源站返回的是外部文本：控制字符（含换行）统一压成空格，避免破坏日志行格式
	message = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, message)
	message = strings.Join(strings.Fields(message), " ")

	runes := []rune(message)
	if len(runes) > upstreamErrorLogSnippetLimit {
		return string(runes[:upstreamErrorLogSnippetLimit]) + "…"
	}
	return message
}
