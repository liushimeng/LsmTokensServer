package proxy

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"github.com/lishimeng/LsmTokensServer/config"
	"github.com/lishimeng/LsmTokensServer/database"
	"github.com/lishimeng/LsmTokensServer/logger"
	modelsdb "github.com/lishimeng/LsmTokensServer/models"
	"github.com/lishimeng/LsmTokensServer/protocol"
	"github.com/lishimeng/LsmTokensServer/recognizer"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// extractAPIKey 从请求头提取 API Key。
// 优先取 Authorization: Bearer（优先级最高，双头并存时以此为准）；
// Authorization 缺失时回退 x-api-key（Anthropic 官方 SDK / DSH anthropic-messages
// 等客户端的标准做法）。回退提取的 key 仅用于本服务鉴权与模型路由查询，
// 不会作为上游出站头转发（x-api-key/authorization 在上游转发层始终丢弃改写给源站凭据）。
// 注意：Authorization 存在但格式非法时不回退——显式携带非法头应报错而非静默回退，
// 避免掩盖客户端配置错误。
func extractAPIKey(r *http.Request) (string, error) {
	if auth := r.Header.Get("Authorization"); auth != "" {
		parts := strings.SplitN(auth, " ", 2)
		if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
			return "", fmt.Errorf("invalid Authorization format, expected 'Bearer {api_key}'")
		}
		key := strings.TrimSpace(parts[1])
		if key == "" {
			return "", fmt.Errorf("empty API Key")
		}
		return key, nil
	}
	if apiKey := r.Header.Get("X-Api-Key"); apiKey != "" {
		// 兼容整行粘贴 "Bearer sk-..." 的客户端，剥离 Bearer 前缀
		// （与 system/ai_api_connectivity.go resolveAuthHeaders 既有约定对齐）
		key := strings.TrimSpace(apiKey)
		key = strings.TrimPrefix(key, "Bearer ")
		key = strings.TrimPrefix(key, "bearer ")
		if key == "" {
			return "", fmt.Errorf("empty API Key")
		}
		return key, nil
	}
	return "", fmt.Errorf("missing Authorization or x-api-key header")
}

// isValidProtocol 验证用户是否启用了指定协议
func isValidProtocol(user *modelsdb.TAgentHttpUserInfo, protocolType int) bool {
	switch protocolType {
	case protocol.AgentProtocolType_Anthropic:
		return user.AnthropicEnabled
	case protocol.AgentProtocolType_OpenAI:
		return user.OpenAIEnabled
	default:
		return false
	}
}

// getRelativePath 提取相对路径（去掉 Anthropic 或 OpenAI 前缀）
func getRelativePath(path string, protocolType int) string {
	prefix := "/" + config.G.AgentAnthropicListenURL
	if protocolType == protocol.AgentProtocolType_OpenAI {
		prefix = "/" + config.G.AgentOpenAIListenURL
	}
	rel, ok := strings.CutPrefix(path, prefix)
	if ok {
		if rel == "" {
			return "/"
		}
		return rel
	}
	return path
}

// parseModelFromBody 从请求体 JSON 中解析 model 字段
func parseModelFromBody(body []byte) (string, error) {
	var req map[string]any
	if err := json.Unmarshal(body, &req); err != nil {
		return "", err
	}
	model, ok := req["model"].(string)
	if !ok || model == "" {
		return "", fmt.Errorf("model field not found or empty")
	}
	return model, nil
}

// replaceModelInBody 字节级精准替换请求体 JSON 中的 model 字段
// 完全保留其他字段的原始格式、字段顺序、缩进、空格，不做任何 JSON 解析
func replaceModelInBody(body []byte, oldModel, newModel string) []byte {
	if oldModel == newModel {
		return body
	}

	// 处理 JSON 中 key-value 周围可能存在 0-N 个空格的各种情况
	// 先生成基础字符串，再转为 []byte
	patterns := []struct{ search, replace []byte }{
		{[]byte(`"model":"` + oldModel + `"`), []byte(`"model":"` + newModel + `"`)},
		{[]byte(`"model": "` + oldModel + `"`), []byte(`"model": "` + newModel + `"`)},
		{[]byte(`"model" :"` + oldModel + `"`), []byte(`"model" :"` + newModel + `"`)},
		{[]byte(`"model" : "` + oldModel + `"`), []byte(`"model" : "` + newModel + `"`)},
	}

	for _, p := range patterns {
		if bytes.Contains(body, p.search) {
			return bytes.Replace(body, p.search, p.replace, 1)
		}
	}

	return body
}

// parseTokensFromResponseBody 从响应体中解析 Tokens 使用量
// 支持非流式 JSON 和流式 SSE 两种格式
// Anthropic 协议: usage.input_tokens / usage.output_tokens
// OpenAI 协议: usage.prompt_tokens / usage.completion_tokens / usage.total_tokens
func parseTokensFromResponseBody(respBody string, protocolType int) (input, output, total uint64) {
	if respBody == "" || strings.Contains(respBody, "[truncated]") {
		return 0, 0, 0
	}

	// 1. 尝试直接解析 JSON（非流式响应）
	input, output, total = parseTokensFromJSONResponse(respBody, protocolType)
	if input > 0 || output > 0 || total > 0 {
		return
	}

	// 2. 尝试 SSE 解析（流式响应）
	input, output, total = parseTokensFromSSEResponse(respBody, protocolType)
	return
}

// parseTokensFromJSONResponse 从非流式 JSON 响应中解析 Tokens
func parseTokensFromJSONResponse(respBody string, protocolType int) (input, output, total uint64) {
	var data map[string]interface{}
	if err := json.Unmarshal([]byte(respBody), &data); err != nil {
		return 0, 0, 0
	}

	usageRaw, ok := data["usage"]
	if !ok {
		return 0, 0, 0
	}
	usage, ok := usageRaw.(map[string]interface{})
	if !ok {
		return 0, 0, 0
	}

	switch protocolType {
	case protocol.AgentProtocolType_Anthropic:
		if v, ok := usage["input_tokens"].(float64); ok {
			input = uint64(v)
		}
		if v, ok := usage["output_tokens"].(float64); ok {
			output = uint64(v)
		}
	case protocol.AgentProtocolType_OpenAI:
		if v, ok := usage["prompt_tokens"].(float64); ok {
			input = uint64(v)
		}
		if v, ok := usage["completion_tokens"].(float64); ok {
			output = uint64(v)
		}
		if v, ok := usage["total_tokens"].(float64); ok {
			total = uint64(v)
		}
	}

	if total == 0 {
		total = input + output
	}
	return
}

// parseTokensFromSSEResponse 从 SSE 流式响应中解析 Tokens
func parseTokensFromSSEResponse(respBody string, protocolType int) (input, output, total uint64) {
	events := protocol.ParseSSEEvents(respBody)
	if len(events) == 0 {
		return 0, 0, 0
	}

	switch protocolType {
	case protocol.AgentProtocolType_Anthropic:
		input, output = extractTokensFromAnthropicSSE(events)
	case protocol.AgentProtocolType_OpenAI:
		input, output, total = extractTokensFromOpenAISSE(events)
	}

	if total == 0 {
		total = input + output
	}
	return
}

// parseSSEEvents 已迁至 protocol/sse.go，统一通过 protocol.ParseSSEEvents 调用。
// 旧工程迁移期遗留的重复定义已移除。

// extractTokensFromAnthropicSSE 从 Anthropic SSE 事件流中提取 Tokens
// 等效于 JS aggregateSSE 中的 usage 提取逻辑
func extractTokensFromAnthropicSSE(events []protocol.SSEEvent) (input, output uint64) {
	for _, ev := range events {
		if ev.Data == "" {
			continue
		}
		var data map[string]interface{}
		if err := json.Unmarshal([]byte(ev.Data), &data); err != nil {
			continue
		}

		switch ev.Event {
		case "message_start":
			if msgRaw, ok := data["message"].(map[string]interface{}); ok {
				if usageRaw, ok := msgRaw["usage"].(map[string]interface{}); ok {
					if v, ok := usageRaw["input_tokens"].(float64); ok {
						input = uint64(v)
					}
				}
			}
		case "message_delta":
			if usageRaw, ok := data["usage"].(map[string]interface{}); ok {
				if v, ok := usageRaw["output_tokens"].(float64); ok {
					output = uint64(v)
				}
			}
		}
	}
	return
}

// extractTokensFromOpenAISSE 从 OpenAI SSE 事件流中提取 Tokens
// 等效于 JS aggregateOpenAI 中的 usage 提取逻辑
func extractTokensFromOpenAISSE(events []protocol.SSEEvent) (input, output, total uint64) {
	for _, ev := range events {
		if ev.Data == "" {
			continue
		}
		var data map[string]interface{}
		if err := json.Unmarshal([]byte(ev.Data), &data); err != nil {
			continue
		}

		if usageRaw, ok := data["usage"].(map[string]interface{}); ok {
			if v, ok := usageRaw["prompt_tokens"].(float64); ok {
				input = uint64(v)
			}
			if v, ok := usageRaw["completion_tokens"].(float64); ok {
				output = uint64(v)
			}
			if v, ok := usageRaw["total_tokens"].(float64); ok {
				total = uint64(v)
			}
		}
	}
	return
}

// estimateTokensFromSize 根据请求/响应体大小估算 Tokens 数量（兜底策略）
// 粗略估算：约 4 字符 = 1 token
func estimateTokensFromSize(reqSize, respSize uint64) (input, output, total uint64) {
	const charsPerToken = 4
	if reqSize > 0 {
		input = reqSize / charsPerToken
	}
	if respSize > 0 {
		output = respSize / charsPerToken
	}
	total = input + output
	return
}

// forwardWithRetry 带透明重试的代理转发
// 根据路由的算法策略选择源站，遇到可切换错误时自动重试下一个源站
// 返回：最终响应、使用的目标源站、目标URL、转发请求体、错误
//
// sessionID：本次请求的生效 Session ID（由调用方统一解析：原生识别 → 服务端合成 → 占位）。
// v2.0.80 阶段DE：本函数不再自行识别/合成，避免同一请求重复处理导致合成 Session
// 的连续请求计数翻倍（轮换阈值失真）。
func forwardWithRetry(
	r *http.Request,
	cachedRoute *modelsdb.CachedAIRoute,
	protocolType int,
	bodyBytes []byte,
	reqModelName string,
	relativePath string,
	sessionID string,
) (*proxyForwardResult, error) {
	selector := modelsdb.GetAlgorithmSelector(cachedRoute.AlgorithmStrategyType)
	stableSelector, isStable := selector.(*modelsdb.StableAlgorithmSelector)
	economicSelector, isEconomic := selector.(*modelsdb.EconomicAlgorithmSelector)

	// 经济型算法：使用调用方传入的生效 session_id 走 session 粘性路径
	var economicSessionID string
	// economicKBRequest: true 表示走「知识问答」分支（v2.0.17），从 DstEndPointIDs 随机挑源站
	var economicKBRequest bool
	if isEconomic {
		economicSessionID = sessionID
		// v2.0.80 阶段DE：OpenAI 协议下识别失败的请求已由 resolveRequestSession 合成 session，
		// 因此「无 session」仅剩两类：Anthropic 协议非白名单 Agent、合成失败（用户/模型名为空）。
		if economicSessionID == "" {
			logger.Printf("[ECONOMIC] Route %d: no session_id in body (protocol=%d), fallback to round-robin logic", cachedRoute.ID, protocolType)
			// v2.0.17：识别本次请求是否属于「知识问答」（无 session / 无 tool / 非高阶 Agent）
			ua := r.Header.Get("User-Agent")
			if ua == "" {
				ua = r.Header.Get("X-Client-Name")
			}
			agentName := recognizer.RecognizeAgentTool(ua).AgentToolName
			toolNames := modelsdb.ExtractRequestToolNamesForAlgorithm(bodyBytes)
			if modelsdb.IsKnowledgeBaseRequest(economicSessionID, toolNames, agentName) {
				economicKBRequest = true
				logger.Printf("[ECONOMIC] Route %d: KB request detected (ua=%q, agent=%q), will pick random endpoint from DstEndPointIDs", cachedRoute.ID, ua, agentName)
			}
		}
	}

	var lastErr error
	maxRetries := len(cachedRoute.DstEndPointIDs)
	if maxRetries == 0 {
		return nil, fmt.Errorf("no destination endpoints configured")
	}

	// 经济型算法：OnEndpointFailure 返回 shouldCooldown 时，
	// 把该源站加入待冷却集合；循环结束后统一调 economicSelector.CooldownEndpoint。
	// v2.0.75 起冷却为纯内存状态（默认 10 分钟后自动回归 livePool 恢复负载均衡），
	// 不再调 modelsdb.RemoveEndpointFromAIRoute 持久化删除源站——
	// 源站的最终去留由管理员在 Web 端决定，避免偶发 429/503 的源站被永久剔除、
	// 路由池逐渐缩水到单源站导致 Session 级负载均衡失效。
	// v2.0.78 对齐稳定型「连续 3 次失败自动切换到下一个」语义：
	//   1) 达到冷却阈值不再中断当前请求的重试循环——稳定型滚动列表后仍会继续
	//      尝试下一个源站，经济型同样继续遍历切换（triedEndpoints 已保证不会
	//      重复选中已失败源站），当前请求尽量无感成功；
	//   2) 待冷却对象由单值改为集合：同一请求内多个源站先后达阈值时全部冷却。
	var economicCooldownIDs map[uint64]bool

	// noteFailure 统一处理一次失败的副作用：调用对应算法的失败回调。
	noteFailure := func(endpointID uint64) {
		if isStable {
			stableSelector.OnRequestFailure(cachedRoute.ID, cachedRoute)
		} else if isEconomic {
			if shouldCooldown, cooledID := economicSelector.OnEndpointFailure(cachedRoute.ID, endpointID); shouldCooldown {
				if economicCooldownIDs == nil {
					economicCooldownIDs = make(map[uint64]bool)
				}
				economicCooldownIDs[cooledID] = true
			}
		}
	}

	// 循环结束后的收尾：经济型若标记了冷却摘除，在锁外执行内存级冷却。
	defer func() {
		for id := range economicCooldownIDs {
			economicSelector.CooldownEndpoint(cachedRoute.ID, id)
		}
	}()

	// triedEndpoints 记录本次请求内已触发故障转移的源站（v2.0.74）。
	// 经济型 session 粘性命中后无条件返回同一源站；若不排除已失败源站，
	// 重试循环会反复打在同一源站上（如 402 余额不足时永远切不走）。
	triedEndpoints := make(map[uint64]bool)

	// attemptLoop 供「同源站降级重试」内层循环在换源时直接进入下一轮外层循环（20261207 阶段DJ）
attemptLoop:
	for attempt := 0; attempt < maxRetries; attempt++ {
		// 选择目标源站（排除本次请求内已失败的源站）
		var selectedID uint64
		var ok bool
		switch {
		case isEconomic && economicSessionID != "":
			// 有 session：走 session 粘性分配（livePool 消费语义）。
			// 若映射的源站本轮已失败，先清掉映射让下一次分配落到其它源站。
			selectedID, ok = economicSelector.SelectForSession(cachedRoute, economicSessionID)
			if ok && triedEndpoints[selectedID] {
				economicSelector.InvalidateSessionMapping(cachedRoute.ID, economicSessionID)
				selectedID, ok = economicSelector.SelectForSession(cachedRoute, economicSessionID)
			}
		case isEconomic && economicKBRequest:
			// v2.0.17：知识问答分支，从 DstEndPointIDs 随机挑可用源站，不消费 livePool
			selectedID, ok = economicSelector.SelectForKBRequest(cachedRoute)
			if ok && triedEndpoints[selectedID] {
				// 随机可能重复命中已失败源站，最多重选 maxRetries 次
				for i := 0; i < maxRetries && triedEndpoints[selectedID]; i++ {
					selectedID, ok = economicSelector.SelectForKBRequest(cachedRoute)
					if !ok {
						break
					}
				}
			}
		default:
			// 兜底：稳定型 / 指定型 / 无 session 的经济型走原逻辑。
			// 队首已失败时（稳定型达阈值滚动前）向后找第一个未试过的可用源站。
			selectedID, ok = selector.Select(cachedRoute)
			if ok && triedEndpoints[selectedID] {
				selectedID, ok = 0, false
				for i, id := range cachedRoute.DstEndPointIDs {
					if triedEndpoints[id] {
						continue
					}
					status := 1
					if i < len(cachedRoute.DstEndPointIDStatuses) {
						status = cachedRoute.DstEndPointIDStatuses[i]
					}
					if status == 1 || i >= len(cachedRoute.DstEndPointIDStatuses) {
						selectedID, ok = id, true
						break
					}
				}
			}
		}
		if !ok {
			return nil, fmt.Errorf("failed to select endpoint")
		}
		triedEndpoints[selectedID] = true

		// 查询目标源站：代理热路径只允许读取内存缓存，禁止回退 database.DB。
		dstEndpoint, ok := modelsdb.GetCachedDstEndPointByID(selectedID)
		if !ok {
			err := fmt.Errorf("dst endpoint (id=%d) not found in cache", selectedID)
			logger.Printf("[PROXY] Dst endpoint not found in cache: id=%d", selectedID)
			lastErr = err
			noteFailure(selectedID)
			continue
		}

		// 检查源站是否被禁用（用户启停 + 工作时间状态）
		// Status=0 → 用户手动禁用；WorkStatus=0 → 当前非工作时间（自动禁用）
		if dstEndpoint.Status == 0 || dstEndpoint.WorkStatus == 0 {
			reason := "disabled by user"
			if dstEndpoint.Status != 0 && dstEndpoint.WorkStatus == 0 {
				reason = "outside working hours"
			}
			logger.Printf("[PROXY] Dst endpoint is unavailable (%s): id=%d", reason, selectedID)
			lastErr = fmt.Errorf("endpoint %d is %s", selectedID, reason)
			noteFailure(selectedID)
			continue
		}

		endpointAlgorithmType := cachedRoute.AlgorithmTypeForEndPointID(selectedID)

		// 替换模型名称
		newBodyBytes := replaceModelInBody(bodyBytes, reqModelName, dstEndpoint.ModelName)

		// 20261207 阶段DJ：源站内容块兼容（仅 Anthropic 协议直连）。
		// 对话历史可能带有别的源站写入的专属内容块（如智谱的 mcp_tool_use / mcp_tool_result），
		// 会话故障转移到不认识它的源站（如 MiniMax）时会稳定拿到 400 且不触发故障转移。
		//   - 主动式：该源站已「记住」拒绝 MCP 块 → 首次发送前就降级为 text，不再先吃一次 4xx；
		//   - 反应式：见下方内层循环（源站 4xx 点名 MCP 块类型 → 原站降级重试一次）。
		mcpDowngradeApplicable := mcpBlockDowngradeApplicable(protocolType, endpointAlgorithmType) &&
			protocol.AnthropicRequestHasMCPContentBlocks(newBodyBytes)
		downgradedProactively := false
		if mcpDowngradeApplicable && endpointRejectsMCPContentBlocks(selectedID) {
			downgraded, count, err := protocol.DowngradeAnthropicMCPContentBlocks(newBodyBytes)
			switch {
			case err != nil:
				logger.Printf("[PROXY] MCP content block downgrade failed for endpointID=%d: %v (forward as-is)", selectedID, err)
			case count > 0:
				newBodyBytes = downgraded
				downgradedProactively = true
				logger.Printf("[PROXY] endpointID=%d is known to reject MCP content blocks, downgraded %d block(s) to text before forwarding", selectedID, count)
			}
		}
		// 尚未降级且请求里带 MCP 块字样时，才允许根据源站响应做一次原站降级重试
		retryWithMCPDowngrade := mcpDowngradeApplicable && !downgradedProactively

		// 拼接目标 URL；协议转换器需要同步改写 API 路径，避免只转换 Body/Header 但仍转发到源协议路径。
		targetURL, err := buildProtocolAwareTargetURL(dstEndpoint.URLAddress, relativePath, r.URL.RawQuery, protocolType, dstEndpoint.ProtocolType, endpointAlgorithmType)
		if err != nil {
			logger.Printf("[PROXY] Invalid dst URL: %s, err=%v", dstEndpoint.URLAddress, err)
			lastErr = err
			noteFailure(selectedID)
			continue
		}

		srcReqHeadersText := formatRawHeaders(r.Header)
		attemptLabel := fmt.Sprintf("Attempt %d/%d", attempt+1, maxRetries)

		// 同一源站最多发送两次：原始请求体 →（源站拒绝 MCP 内容块时）降级后的请求体
		var resp *http.Response
		var proxyReqHeadersText string
		for {
			// 创建转发请求
			proxyReq, err := http.NewRequest(r.Method, targetURL, bytes.NewReader(newBodyBytes))
			if err != nil {
				logger.Printf("[PROXY] Failed to create proxy request: %v", err)
				lastErr = err
				noteFailure(selectedID)
				continue attemptLoop
			}

			// 复制安全请求头，丢弃 hop-by-hop、伪造转发链、Cookie 和客户端密钥头。
			copySafeProxyRequestHeaders(proxyReq.Header, r.Header, getProxyClientIP(r), protocolType)
			proxyReq.Header.Set("Authorization", "Bearer "+dstEndpoint.APIKey)
			if endpointAlgorithmType == modelsdb.DstEndPointAlgorithmType_ProtocolConverter {
				convertedBody, convertedHeaders, err := convertProxyRequest(newBodyBytes, proxyReq.Header, protocolType, dstEndpoint.ProtocolType)
				if err != nil {
					logger.Printf("[PROXY] Request protocol conversion failed for endpointID=%d: %v", selectedID, err)
					lastErr = err
					noteFailure(selectedID)
					continue attemptLoop
				}
				newBodyBytes = convertedBody
				proxyReq.Body = io.NopCloser(bytes.NewReader(newBodyBytes))
				proxyReq.Header = convertedHeaders
				proxyReq.Header.Set("Authorization", "Bearer "+dstEndpoint.APIKey)
			}
			proxyReq.ContentLength = int64(len(newBodyBytes))
			proxyReq.Header.Set("Content-Length", strconv.Itoa(len(newBodyBytes)))
			proxyReqHeadersText = formatRawHeaders(proxyReq.Header)

			logger.Printf("[PROXY] %s: forwarding to endpointID=%d (%s), endpointAlgorithm=%d", attemptLabel, selectedID, dstEndpoint.URLAddress, endpointAlgorithmType)

			// 转发请求
			resp, err = sharedHTTPClient.Do(proxyReq)
			if err != nil {
				logger.Printf("[PROXY] Forward failed for endpointID=%d: %v", selectedID, err)
				lastErr = err
				noteFailure(selectedID)
				continue attemptLoop
			}

			// 检查是否需要故障转移（仅在收到响应头后、开始透传数据前）
			if modelsdb.IsFailoverError(resp.StatusCode, nil) {
				logger.Printf("[PROXY] Failover error %d from endpointID=%d, will retry next", resp.StatusCode, selectedID)
				resp.Body.Close()
				lastErr = fmt.Errorf("endpoint %d returned status %d", selectedID, resp.StatusCode)
				noteFailure(selectedID)
				continue attemptLoop
			}

			// 20261207 阶段DJ：源站 4xx 点名拒绝 MCP 内容块 → 记住该能力，降级后在同一源站重试一次。
			// 不换源、不计源站失败（源站本身是健康的，只是不认识别的源站写入的块类型）。
			if retryWithMCPDowngrade {
				retryWithMCPDowngrade = false
				if retryBody, count := downgradeBodyForRejectedMCPBlocks(resp, newBodyBytes, selectedID); count > 0 {
					newBodyBytes = retryBody
					attemptLabel = fmt.Sprintf("Attempt %d/%d (retry, %d MCP content block(s) downgraded)", attempt+1, maxRetries, count)
					continue
				}
			}
			break
		}

		// 请求成功
		if isStable {
			stableSelector.OnRequestSuccess(cachedRoute.ID)
		} else if isEconomic {
			// v2.0.78：只复位「成功源站自身」的失败计数（对齐稳定型语义），
			// 其它源站的计数不受影响，故障源站可独立累计到阈值触发冷却切换
			economicSelector.OnEndpointSuccess(cachedRoute.ID, selectedID)
		}
		return &proxyForwardResult{
			Response:                 resp,
			DstEndpoint:              dstEndpoint,
			TargetURL:                targetURL,
			ProxyRequestBody:         newBodyBytes,
			SrcRequestBody:           bodyBytes,
			DstEndPointAlgorithmType: endpointAlgorithmType,
			ProxyRequestHeadersText:  proxyReqHeadersText,
			SrcRequestHeadersText:    srcReqHeadersText,
		}, nil
	}

	return nil, fmt.Errorf("all %d endpoints failed: %w", maxRetries, lastErr)
}

func protocolConvertDirection(srcProtocolType, dstProtocolType int) (string, error) {
	if srcProtocolType == protocol.AgentProtocolType_OpenAI && dstProtocolType == protocol.AgentProtocolType_Anthropic {
		return "o2a", nil
	}
	if srcProtocolType == protocol.AgentProtocolType_Anthropic && dstProtocolType == protocol.AgentProtocolType_OpenAI {
		return "a2o", nil
	}
	return "", fmt.Errorf("unsupported protocol conversion: %d -> %d", srcProtocolType, dstProtocolType)
}

// MarshalConvertedProtocolBody 已迁至 protocol/marshal.go

func convertProxyRequest(body []byte, headers http.Header, srcProtocolType, dstProtocolType int) ([]byte, http.Header, error) {
	direction, err := protocolConvertDirection(srcProtocolType, dstProtocolType)
	if err != nil {
		return nil, nil, err
	}
	converted, _, warnings, err := protocol.ConvertProtocolRequestBody(body, direction)
	if len(warnings) > 0 {
		logger.Printf("[PROXY] Request protocol conversion warnings: %s", strings.Join(warnings, "; "))
	}
	if err != nil {
		return nil, nil, err
	}
	convertedBody, err := protocol.MarshalConvertedProtocolBody(converted)
	if err != nil {
		return nil, nil, err
	}
	var convertedHeaders http.Header
	switch direction {
	case "o2a":
		convertedHeaders, warnings = protocol.ConvertOpenAIToAnthropicRequestHeaders(headers)
	case "a2o":
		convertedHeaders, warnings = protocol.ConvertAnthropicToOpenAIRequestHeaders(headers)
	}
	if len(warnings) > 0 {
		logger.Printf("[PROXY] Request header conversion warnings: %s", strings.Join(warnings, "; "))
	}
	return convertedBody, convertedHeaders, nil
}

func convertProxyResponse(resp *http.Response, clientProtocolType, dstProtocolType int, clientWantsStream bool) ([]byte, http.Header, []byte, error) {
	direction, err := protocolConvertDirection(dstProtocolType, clientProtocolType)
	if err != nil {
		return nil, nil, nil, err
	}
	srcBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, nil, err
	}
	isStream := strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream")
	var converted interface{}
	var warnings []string
	wrapAsSSE := false
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		converted, warnings, err = protocol.ConvertProtocolErrorResponseBody(srcBody, direction)
		isStream = false
	} else if isStream {
		converted, warnings, err = protocol.ConvertProtocolResponseSSE(string(srcBody), direction)
		// v2.0.72: 上游 SSE 聚合转换后是单个完整响应对象，必须重新包装成客户端协议的
		// 合法 SSE 事件流再写出（此前直接把 JSON blob 配上 text/event-stream 发给客户端，协议自相矛盾）
		wrapAsSSE = true
	} else {
		converted, _, warnings, err = protocol.ConvertProtocolResponseBody(srcBody, direction)
		wrapAsSSE = clientWantsStream
	}
	if len(warnings) > 0 {
		logger.Printf("[PROXY] Response protocol conversion warnings: %s", strings.Join(warnings, "; "))
	}
	if err != nil {
		return nil, nil, nil, err
	}
	convertedBody, err := marshalConvertedProtocolBody(converted)
	if err != nil {
		return nil, nil, nil, err
	}
	if wrapAsSSE {
		convertedBody, err = wrapConvertedResponseAsSSE(convertedBody, clientProtocolType)
		if err != nil {
			return nil, nil, nil, err
		}
		isStream = true
	}
	var convertedHeaders http.Header
	switch direction {
	case "o2a":
		convertedHeaders, warnings = protocol.ConvertOpenAIToAnthropicResponseHeaders(resp.Header, isStream)
	case "a2o":
		convertedHeaders, warnings = protocol.ConvertAnthropicToOpenAIResponseHeaders(resp.Header, isStream)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		convertedHeaders.Set("Content-Type", "application/json")
	}
	if len(warnings) > 0 {
		logger.Printf("[PROXY] Response header conversion warnings: %s", strings.Join(warnings, "; "))
	}
	return convertedBody, convertedHeaders, srcBody, nil
}

func requestBodyWantsStream(body []byte) bool {
	var payload map[string]interface{}
	if err := json.Unmarshal(body, &payload); err != nil {
		return false
	}
	stream, _ := payload["stream"].(bool)
	return stream
}

func wrapConvertedResponseAsSSE(body []byte, clientProtocolType int) ([]byte, error) {
	switch clientProtocolType {
	case protocol.AgentProtocolType_OpenAI:
		return wrapOpenAIResponseAsSSE(body)
	case protocol.AgentProtocolType_Anthropic:
		return wrapAnthropicResponseAsSSE(body)
	default:
		return body, nil
	}
}

func wrapOpenAIResponseAsSSE(body []byte) ([]byte, error) {
	var resp protocol.OpenAIChatCompletionResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, err
	}
	var b strings.Builder
	if len(resp.Choices) == 0 {
		b.WriteString("data: ")
		b.Write(body)
		b.WriteString("\n\n")
	} else {
		for _, choice := range resp.Choices {
			chunk := protocol.OpenAIStreamResponse{ID: resp.ID, Object: "chat.completion.chunk", Created: resp.Created, Model: resp.Model}
			delta := protocol.OpenAIMessage{Role: "assistant"}
			if choice.Message != nil {
				delta.Content = choice.Message.Content
				delta.ToolCalls = choice.Message.ToolCalls
			}
			chunk.Choices = []protocol.OpenAIChoice{{Index: choice.Index, Delta: &delta, FinishReason: choice.FinishReason}}
			chunkBody, err := json.Marshal(chunk)
			if err != nil {
				return nil, err
			}
			b.WriteString("data: ")
			b.Write(chunkBody)
			b.WriteString("\n\n")
		}
		if resp.Usage != nil {
			usageChunk := protocol.OpenAIStreamResponse{ID: resp.ID, Object: "chat.completion.chunk", Created: resp.Created, Model: resp.Model, Choices: []protocol.OpenAIChoice{}, Usage: resp.Usage}
			usageBody, err := json.Marshal(usageChunk)
			if err != nil {
				return nil, err
			}
			b.WriteString("data: ")
			b.Write(usageBody)
			b.WriteString("\n\n")
		}
	}
	b.WriteString("data: [DONE]\n\n")
	return []byte(b.String()), nil
}

func wrapAnthropicResponseAsSSE(body []byte) ([]byte, error) {
	var resp protocol.AnthropicMessagesResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, err
	}
	var b strings.Builder
	start := map[string]interface{}{"type": "message_start", "message": resp}
	startBody, err := json.Marshal(start)
	if err != nil {
		return nil, err
	}
	b.WriteString("event: message_start\n")
	b.WriteString("data: ")
	b.Write(startBody)
	b.WriteString("\n\n")

	// v2.0.72: 空 content 响应补一对空 text 块（否则不是合法 Anthropic 流——借鉴 Switchyard finish_anthropic_stream）
	content := resp.Content
	if len(content) == 0 {
		content = []protocol.AnthropicContentBlock{{Type: "text", Text: ""}}
	}

	writeEvent := func(eventType string, payload map[string]interface{}) error {
		payloadBody, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		b.WriteString("event: " + eventType + "\n")
		b.WriteString("data: ")
		b.Write(payloadBody)
		b.WriteString("\n\n")
		return nil
	}

	for i, block := range content {
		// content_block_start 必须携带块的关键字段（v2.0.72: 此前 tool_use 只发 {"type":"tool_use"}，id/name/input 全丢）
		var startContentBlock map[string]interface{}
		switch block.Type {
		case "tool_use":
			startContentBlock = map[string]interface{}{
				"type":  "tool_use",
				"id":    block.ID,
				"name":  block.Name,
				"input": map[string]interface{}{},
			}
		case "thinking":
			startContentBlock = map[string]interface{}{"type": "thinking", "thinking": ""}
		default:
			startContentBlock = map[string]interface{}{"type": block.Type, "text": ""}
		}
		if err := writeEvent("content_block_start", map[string]interface{}{"type": "content_block_start", "index": i, "content_block": startContentBlock}); err != nil {
			return nil, err
		}
		switch block.Type {
		case "text":
			if block.Text != "" {
				if err := writeEvent("content_block_delta", map[string]interface{}{"type": "content_block_delta", "index": i, "delta": map[string]interface{}{"type": "text_delta", "text": block.Text}}); err != nil {
					return nil, err
				}
			}
		case "tool_use":
			// input 经 input_json_delta 发出（Anthropic 流式契约）
			inputJSON, err := json.Marshal(block.Input)
			if err != nil {
				return nil, err
			}
			if len(inputJSON) > 0 && string(inputJSON) != "null" {
				if err := writeEvent("content_block_delta", map[string]interface{}{"type": "content_block_delta", "index": i, "delta": map[string]interface{}{"type": "input_json_delta", "partial_json": string(inputJSON)}}); err != nil {
					return nil, err
				}
			}
		case "thinking":
			if block.Thinking != "" {
				if err := writeEvent("content_block_delta", map[string]interface{}{"type": "content_block_delta", "index": i, "delta": map[string]interface{}{"type": "thinking_delta", "thinking": block.Thinking}}); err != nil {
					return nil, err
				}
			}
		}
		if err := writeEvent("content_block_stop", map[string]interface{}{"type": "content_block_stop", "index": i}); err != nil {
			return nil, err
		}
	}
	usagePayload := interface{}(resp.Usage)
	if usagePayload == nil {
		usagePayload = map[string]interface{}{"output_tokens": 0}
	}
	if err := writeEvent("message_delta", map[string]interface{}{"type": "message_delta", "delta": map[string]interface{}{"stop_reason": resp.StopReason, "stop_sequence": resp.StopSequence}, "usage": usagePayload}); err != nil {
		return nil, err
	}
	b.WriteString("event: message_stop\n")
	b.WriteString("data: {\"type\":\"message_stop\"}\n\n")
	return []byte(b.String()), nil
}

func writeProxyResponseHeaders(w http.ResponseWriter, headers http.Header, protocolType int, contentLength int64) {
	for key, values := range headers {
		if !protocol.ShouldForwardProxyHeader(key, protocolType) {
			continue
		}
		for _, v := range values {
			w.Header().Add(key, v)
		}
	}
	if contentLength >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(contentLength, 10))
	} else {
		w.Header().Del("Content-Length")
	}
}

func rewriteProtocolConvertedRelativePath(relativePath string, srcProtocolType, dstProtocolType int) string {
	cleanPath := "/" + strings.TrimPrefix(relativePath, "/")
	switch {
	case srcProtocolType == protocol.AgentProtocolType_OpenAI && dstProtocolType == protocol.AgentProtocolType_Anthropic:
		if cleanPath == "/chat/completions" || cleanPath == "/v1/chat/completions" {
			return "/v1/messages"
		}
	case srcProtocolType == protocol.AgentProtocolType_Anthropic && dstProtocolType == protocol.AgentProtocolType_OpenAI:
		if cleanPath == "/messages" || cleanPath == "/v1/messages" {
			return "/v1/chat/completions"
		}
	}
	return relativePath
}

func buildProtocolAwareTargetURL(dstURLStr, relativePath, rawQuery string, srcProtocolType, dstProtocolType, endpointAlgorithmType int) (string, error) {
	if endpointAlgorithmType == modelsdb.DstEndPointAlgorithmType_ProtocolConverter {
		relativePath = rewriteProtocolConvertedRelativePath(relativePath, srcProtocolType, dstProtocolType)
	}
	return buildTargetURL(dstURLStr, relativePath, rawQuery)
}

// buildTargetURL 拼接目标 URL
func buildTargetURL(dstURLStr, relativePath, rawQuery string) (string, error) {
	dstURL, err := url.Parse(dstURLStr)
	if err != nil {
		return "", err
	}
	if dstURL.Scheme != "https" && dstURL.Scheme != "http" {
		return "", fmt.Errorf("unsupported dst URL scheme %q", dstURL.Scheme)
	}
	if dstURL.Host == "" {
		return "", fmt.Errorf("missing dst URL host")
	}
	basePath := dstURL.Path
	if basePath == "" {
		basePath = "/"
	}
	if relativePath == "" {
		relativePath = "/"
	}
	canonicalRelativePath := "/" + strings.TrimPrefix(relativePath, "/")
	if strings.HasSuffix(strings.TrimRight(basePath, "/"), canonicalRelativePath) {
		// 源站 basePath 已包含客户端请求的整段路径（如 basePath=/coding/v1/messages + /chat/completions），
		// 直接采用 basePath，避免重复拼接。
		dstURL.Path = strings.TrimRight(basePath, "/")
	} else {
		// 去重 basePath 末段的版本前缀：当 basePath 以 /v1 结尾（如 /openai/v1、/v1），
		// 且 relativePath 也以 /v1/ 开头（如 /v1/responses、/v1/chat/completions、/v1/messages），
		// 剥掉 relativePath 的 /v1 前缀，避免产生 /openai/v1/v1/responses 这种重复 /v1 的 404 路径。
		// 兼容 /v1（不含尾斜杠，恰好等于 basePath 末段）的等价情形；
		// 但 basePath 是其他版本（/v2、/v3beta）时不剥，避免误伤。
		trimmedBase := strings.TrimRight(basePath, "/")
		if (strings.HasSuffix(trimmedBase, "/v1") || trimmedBase == "/v1") &&
			(strings.HasPrefix(canonicalRelativePath, "/v1/") || canonicalRelativePath == "/v1") {
			// 从 canonicalRelativePath（首部必带 /）剥掉 /v1 前缀：
			//   /v1/responses -> /responses
			//   /v1           -> ""        → 整体置为 /（覆盖 basePath 自身已含 /v1 的整段去重场景）
			relativePath = canonicalRelativePath[len("/v1"):]
			if relativePath == "" {
				relativePath = "/"
			}
		}
		if strings.HasSuffix(basePath, "/") && strings.HasPrefix(relativePath, "/") {
			relativePath = strings.TrimPrefix(relativePath, "/")
		}
		dstURL.Path = basePath + relativePath
	}
	if rawQuery != "" {
		if dstURL.RawQuery != "" {
			dstURL.RawQuery += "&" + rawQuery
		} else {
			dstURL.RawQuery = rawQuery
		}
	}
	return dstURL.String(), nil
}

// validateRequestModelName 校验请求中的 model 名称是否与 API Key 对应的模型名称匹配
func validateRequestModelName(reqModelName, expectedModelName string) error {
	if reqModelName != expectedModelName {
		return fmt.Errorf("model mismatch: request model=%q, expected model=%q", reqModelName, expectedModelName)
	}
	return nil
}

// setCORSHeaders 设置跨域访问响应头，允许 Web 管理页面的 JavaScript 请求。
// Allow-Headers 与 protocol.ShouldForwardProxyHeader 放行集合对齐：
// anthropic-beta / openai-beta / x-request-id / x-stainless-* 缺失会导致浏览器
// 类客户端在预检阶段被拦截，转发白名单形同虚设（阶段CW 修复）。
func setCORSHeaders(w http.ResponseWriter) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, x-api-key, api-key, anthropic-version, anthropic-beta, openai-beta, x-request-id, x-stainless-*")
	w.Header().Set("Access-Control-Max-Age", "86400")
}

// logAIProxyTransaction 异步记录代理请求日志到分表
func logAIProxyTransaction(
	user *modelsdb.TAgentHttpUserInfo,
	userModel *modelsdb.TAgentHttpUserModelInfo,
	route *modelsdb.TAgentHttpAIRoute,
	dstEndPointID uint64,
	dstEndPointAlgorithmType int,
	dstModelName string,
	r *http.Request,
	targetURL string,
	proxyReqBody []byte,
	srcReqBody []byte,
	proxyReqContentLength int64,
	proxyReqHeaders string,
	srcReqHeaders string,
	respStatus string,
	respHeaders string,
	srcRespHeaders string,
	respBody string,
	srcRespBody string,
	respContentLength int64,
	requestStartAt, requestEndAt, responseStartAt, responseEndAt time.Time,
	elapsedMs int64,
	protocolType int,
	sessionID string,
	agentToolSessionID string,
	tokensInputSize, tokensOutputSize, tokensAllSize uint64,
) {
	if database.DB == nil || config.G == nil {
		return
	}

	// base64 编码实际转发请求的 body（协议转换后的目标请求体），落库前脱敏 JSON 中的密钥字段。
	redactedProxyReqBody := redactSensitiveJSONBody(string(proxyReqBody))
	reqBodyEncoded := base64.StdEncoding.EncodeToString([]byte(redactedProxyReqBody))

	// base64 编码原始请求体（未经协议转换的客户端原始请求体），与源协议字段一起用于解析 stream 等客户端原始特征。
	var srcBodyEncoded string
	var redactedSrcReqBody string
	if len(srcReqBody) > 0 {
		redactedSrcReqBody = redactSensitiveJSONBody(string(srcReqBody))
		srcBodyEncoded = base64.StdEncoding.EncodeToString([]byte(redactedSrcReqBody))
	}
	if redactedSrcReqBody != "" && requestBodyWantsStream([]byte(redactedSrcReqBody)) && !requestBodyWantsStream([]byte(redactedProxyReqBody)) {
		redactedProxyReqBody = redactedSrcReqBody
		reqBodyEncoded = srcBodyEncoded
	}
	respBody = redactSensitiveJSONBody(respBody)
	srcRespBody = redactSensitiveJSONBody(srcRespBody)

	// 提取 User-Agent 作为工具标识
	toolIdentifier := r.Header.Get("User-Agent")
	if toolIdentifier == "" {
		toolIdentifier = r.Header.Get("X-Client-Name")
	}

	// 识别 Agent 工具
	agentResult := recognizer.RecognizeAgentTool(toolIdentifier)

	if srcReqHeaders == "" {
		srcReqHeaders = formatRawHeaders(r.Header)
	}
	if proxyReqHeaders == "" {
		proxyReqHeaders = srcReqHeaders
	}
	if srcRespHeaders == "" {
		srcRespHeaders = respHeaders
	}
	if dstEndPointAlgorithmType == 0 {
		dstEndPointAlgorithmType = modelsdb.DstEndPointAlgorithmType_Direct
	}

	err := modelsdb.SaveAgentHttpTransaction(
		user.UserName,
		userModel.ModelName,
		int64(user.ID),
		redactAPIKey(userModel.APIKey),
		dstEndPointID,
		dstEndPointAlgorithmType,
		dstModelName,
		protocolType,
		r.Method,
		targetURL,
		r.RemoteAddr,
		proxyReqContentLength,
		proxyReqHeaders,
		srcReqHeaders,
		reqBodyEncoded,
		srcBodyEncoded,
		respStatus,
		respContentLength,
		respHeaders,
		srcRespHeaders,
		respBody,
		srcRespBody,
		requestStartAt, requestEndAt, responseStartAt, responseEndAt,
		elapsedMs,
		toolIdentifier,
		agentResult.AgentToolName,
		agentResult.AgentToolInfo,
		sessionID,
		agentToolSessionID,
		config.G.DBMysqlSubTableNumber,
		tokensInputSize, tokensOutputSize, tokensAllSize,
	)

	// 更新 Agent 工具使用统计（异步不阻塞）
	modelsdb.UpdateAgentInfoUsage(agentResult.AgentToolName, requestStartAt)
	if err != nil {
		logger.Printf("[PROXY] Failed to save transaction log: %v", err)
	}
}

// marshalConvertedProtocolBody 转换后 body 的 marshal（委托 protocol 包实现）
func marshalConvertedProtocolBody(v interface{}) ([]byte, error) {
	return protocol.MarshalConvertedProtocolBody(v)
}

// ConvertProxyResponseForTest 导出 convertProxyResponse 供跨包测试使用
// （protocol 包的转换错误路径测试需要；生产代码请直接使用 convertProxyResponse）
func ConvertProxyResponseForTest(resp *http.Response, clientProtocolType, dstProtocolType int, clientWantsStream bool) ([]byte, http.Header, []byte, error) {
	return convertProxyResponse(resp, clientProtocolType, dstProtocolType, clientWantsStream)
}
