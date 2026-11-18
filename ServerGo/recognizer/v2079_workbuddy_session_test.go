package recognizer

import (
	"net/http"
	"testing"

	"github.com/lishimeng/LsmTokensServer/protocol"
)

// ============================================================================
// v2.0.79 阶段DD：WorkBuddy 会话（Session）识别测试
//
// 背景：WorkBuddy（腾讯 CodeBuddy 系 AI IDE 客户端）走 OpenAI 协议，
// 线上 UA 形如 "WorkBuddy/5.9.3 WorkBuddy/5.9.3 CLI/2.165.0"，
// 每个对话携带稳定的 X-Conversation-Id（UUID），逐请求/逐消息维度的
// X-Conversation-Request-Id / X-Conversation-Message-Id / X-Request-Id
// 不能用于会话聚合。
// ============================================================================

// workBuddyUA 线上真实 UA（取自生产库 41k+ 条 WorkBuddy 事务记录）。
const workBuddyUA = "WorkBuddy/5.9.3 WorkBuddy/5.9.3 CLI/2.165.0"

// workBuddyConversationID 线上真实对话级 UUID。
const workBuddyConversationID = "c160f666-6411-4ef7-89c9-24b491b2fe1f"

// newWorkBuddyHeaders 构造一份 WorkBuddy 真实请求头（含逐请求维度的干扰头）。
func newWorkBuddyHeaders() http.Header {
	h := http.Header{}
	h.Set("User-Agent", workBuddyUA)
	h.Set("X-Conversation-Id", workBuddyConversationID)
	// 以下均为逐请求/逐消息维度，识别器不得命中它们
	h.Set("X-Conversation-Request-Id", "01a1ec0bc0e276e4990f5fa32e2f7f20")
	h.Set("X-Conversation-Message-Id", "01a1ec760fef731d8217643561fad6aa")
	h.Set("X-Request-Id", "01a1ec760fef731d8217643561fad6aa")
	h.Set("X-User-Id", "713801db-4f60-46fd-9fe6-1f33b35d6333")
	h.Set("X-Agent-Type", "main")
	h.Set("Content-Type", "application/json")
	return h
}

// ---- 1. OpenAI 协议：正常识别 ----

func TestRecognizeSessionID_WorkBuddy_OpenAI(t *testing.T) {
	body := []byte(`{"model":"liusm191-ai-model","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	sid := RecognizeSessionID(body, protocol.AgentProtocolType_OpenAI, newWorkBuddyHeaders())
	if sid != workBuddyConversationID {
		t.Errorf("expected WorkBuddy session_id %q, got %q", workBuddyConversationID, sid)
	}
}

// ---- 2. Anthropic 协议：同样识别（WorkBuddy 亦有走 Anthropic 端点的形态） ----

func TestRecognizeSessionID_WorkBuddy_Anthropic(t *testing.T) {
	body := []byte(`{"model":"claude-sonnet-4","max_tokens":1024,"messages":[{"role":"user","content":"hi"}]}`)
	sid := RecognizeSessionID(body, protocol.AgentProtocolType_Anthropic, newWorkBuddyHeaders())
	if sid != workBuddyConversationID {
		t.Errorf("expected WorkBuddy session_id %q, got %q", workBuddyConversationID, sid)
	}
}

// ---- 3. 缺少 X-Conversation-Id → 不识别（交由合成 session 兜底） ----

func TestRecognizeSessionID_WorkBuddy_MissingConversationID(t *testing.T) {
	h := http.Header{}
	h.Set("User-Agent", workBuddyUA)
	h.Set("X-Conversation-Message-Id", "01a1ec760fef731d8217643561fad6aa")
	body := []byte(`{"model":"liusm191-ai-model","messages":[{"role":"user","content":"hi"}]}`)
	if sid := RecognizeSessionID(body, protocol.AgentProtocolType_OpenAI, h); sid != "" {
		t.Errorf("expected empty session_id, got %q", sid)
	}
}

// ---- 4. 非 WorkBuddy UA 携带同名头 → 不得误识别 ----

func TestRecognizeSessionID_WorkBuddy_OtherAgentNotStolen(t *testing.T) {
	h := http.Header{}
	h.Set("User-Agent", "opencode/latest/2.3.0/cli")
	h.Set("X-Conversation-Id", workBuddyConversationID)
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	if sid := RecognizeSessionID(body, protocol.AgentProtocolType_OpenAI, h); sid != "" {
		t.Errorf("expected empty session_id for non-WorkBuddy UA, got %q", sid)
	}
}

// ---- 5. 过短的 X-Conversation-Id → 长度校验拦截 ----

func TestRecognizeSessionID_WorkBuddy_TooShort(t *testing.T) {
	h := http.Header{}
	h.Set("User-Agent", workBuddyUA)
	h.Set("X-Conversation-Id", "short")
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	if sid := RecognizeSessionID(body, protocol.AgentProtocolType_OpenAI, h); sid != "" {
		t.Errorf("expected empty session_id for short id, got %q", sid)
	}
}

// ---- 6. headers 为 nil → 不 panic、不识别 ----

func TestRecognizeSessionID_WorkBuddy_NilHeaders(t *testing.T) {
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	if sid := RecognizeSessionID(body, protocol.AgentProtocolType_OpenAI, nil); sid != "" {
		t.Errorf("expected empty session_id, got %q", sid)
	}
}

// ---- 7. RecognizeSessionIDWithSource：原生识别 = 生效值 ----

func TestRecognizeSessionIDWithSource_WorkBuddy(t *testing.T) {
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	res := RecognizeSessionIDWithSource(body, protocol.AgentProtocolType_OpenAI, newWorkBuddyHeaders())
	if res.AgentToolSessionID != workBuddyConversationID {
		t.Errorf("AgentToolSessionID = %q, want %q", res.AgentToolSessionID, workBuddyConversationID)
	}
	if res.EffectiveSessionID != workBuddyConversationID {
		t.Errorf("EffectiveSessionID = %q, want %q", res.EffectiveSessionID, workBuddyConversationID)
	}
}

// ---- 8. UA 大小写不敏感 ----

func TestIsWorkBuddyUserAgent_CaseInsensitive(t *testing.T) {
	tests := []struct {
		ua   string
		want bool
	}{
		{workBuddyUA, true},
		{"workbuddy/5.9.3", true},
		{"WORKBUDDY/5.11.3 WORKBUDDY/5.11.3 CLI/2.176.0", true},
		{"opencode/latest/2.3.0/cli", false},
		{"claude-cli/1.0.18", false},
		{"", false},
	}
	for _, tt := range tests {
		if got := isWorkBuddyUserAgent(tt.ua); got != tt.want {
			t.Errorf("isWorkBuddyUserAgent(%q) = %v, want %v", tt.ua, got, tt.want)
		}
	}
}

// ---- 9. Agent 名称规范化：WorkBuddy 统一为规范名 ----

func TestRecognizeAgentTool_WorkBuddy(t *testing.T) {
	tests := []struct {
		ua       string
		wantName string
	}{
		{workBuddyUA, "WorkBuddy"},
		{"WorkBuddy/5.11.3 WorkBuddy/5.11.3 CLI/2.176.0", "WorkBuddy"},
		{"workbuddy/1.0.0", "WorkBuddy"},
		{"WorkBuddy", "WorkBuddy"},
	}
	for _, tt := range tests {
		got := RecognizeAgentTool(tt.ua)
		if got.AgentToolName != tt.wantName {
			t.Errorf("RecognizeAgentTool(%q).AgentToolName = %q, want %q", tt.ua, got.AgentToolName, tt.wantName)
		}
	}
}
