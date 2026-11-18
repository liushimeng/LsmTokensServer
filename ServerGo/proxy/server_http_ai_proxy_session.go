package proxy

import (
	"net/http"

	modelsdb "github.com/lishimeng/LsmTokensServer/models"
	"github.com/lishimeng/LsmTokensServer/recognizer"
)

// ============================================================================
// 请求会话（Session）统一解析 —— v2.0.80 阶段DE
// ============================================================================
//
// 设计目标：把「原生识别 → 服务端合成 → unknown 占位」三段逻辑收敛到**一次**解析，
// 由「经济型路由粘性」与「事务落库」共用同一份结果。
//
// 为什么要统一（修复项 P4）：
//   改造前，落库路径（server_http_ai_proxy.go）与路由路径（server_http_ai_proxy_utils.go）
//   各自独立识别/合成一次，同一请求会被处理两遍。引入「连续请求数」轮换后，
//   双倍计数会让 120 次阈值实际只服务 60 个请求；两处取值时机不同还可能拿到不同的
//   session（轮换边界上路由与落库不一致）。
//
// 解析优先级：
//  1. Agent 工具原生识别（recognizer）：请求头 / metadata.user_id / client_metadata 等
//  2. 服务端合成（modelsdb.GetOrSynthesizeSessionID）：
//     - OpenAI 协议：识别不出来的 Agent 一律合成（需求 3）
//     - Anthropic 协议：仅合成名单内 Agent（保持既有行为）
//     - 合成 Session 按「空闲超时 / 绝对存活 20 分钟 / 连续请求 120 次」轮换（需求 4、5）
//  3. 兜底占位："unknown_session_id"（落库可见，路由侧按无 session 处理）
//
// ============================================================================

// UnknownSessionID 未识别且无法合成时的占位 Session ID（落库用）。
const UnknownSessionID = "unknown_session_id"

// sessionResolution 单次请求的会话解析结果。
type sessionResolution struct {
	// AgentToolSessionID：Agent 工具原生识别值；未识别为空字符串（便于统计 session 透传率）。
	AgentToolSessionID string
	// EffectiveSessionID：生效值 = 原生识别值 或 合成值 或 "unknown_session_id"。
	EffectiveSessionID string
	// Synthetic：EffectiveSessionID 是否为服务端合成（self_generate_ 前缀）。
	Synthetic bool
}

// resolveRequestSession 解析请求的 Session ID（识别 → 合成 → 占位）。
//
// 参数：
//   - body：请求体字节（用于原生识别）
//   - protocolType：协议类型（protocol.AgentProtocolType_*）
//   - headers：原始请求头（用于原生识别与 Agent 名称识别）
//   - userName / modelName：合成 Session 的缓存键维度（任一为空则无法合成）
//
// 说明：合成路径会为缓存条目「请求计数 +1」，因此**每个请求只能调用一次**本函数。
func resolveRequestSession(body []byte, protocolType int, headers http.Header, userName, modelName string) sessionResolution {
	// 1. 原生识别（请求头 / body）
	rec := recognizer.RecognizeSessionIDWithSource(body, protocolType, headers)
	if rec.EffectiveSessionID != "" {
		return sessionResolution{
			AgentToolSessionID: rec.AgentToolSessionID,
			EffectiveSessionID: rec.EffectiveSessionID,
		}
	}

	// 2. 服务端合成（OpenAI 协议恒合成；Anthropic 协议按白名单）
	ua := ""
	if headers != nil {
		ua = headers.Get("User-Agent")
		if ua == "" {
			ua = headers.Get("X-Client-Name")
		}
	}
	agentName := recognizer.RecognizeAgentTool(ua).AgentToolName
	if modelsdb.ShouldSynthesizeSession(protocolType, agentName) {
		if synthID, ok := modelsdb.GetOrSynthesizeSessionID(userName, modelName, agentName); ok {
			return sessionResolution{
				AgentToolSessionID: "",
				EffectiveSessionID: synthID,
				Synthetic:          true,
			}
		}
	}

	// 3. 占位
	return sessionResolution{
		AgentToolSessionID: "",
		EffectiveSessionID: UnknownSessionID,
	}
}
