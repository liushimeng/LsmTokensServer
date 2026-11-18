package proxy

import (
	"net/http"
	"testing"

	"github.com/lishimeng/LsmTokensServer/config"
	modelsdb "github.com/lishimeng/LsmTokensServer/models"
	"github.com/lishimeng/LsmTokensServer/protocol"
)

// ============================================================================
// v2.0.80 阶段DE：请求会话统一解析测试
//
//   1. 原生识别命中 → 不合成
//   2. OpenAI 协议未识别 → 服务端合成（self_generate_*）
//   3. Anthropic 协议未识别且非白名单 → 占位 unknown_session_id
//   4. 同一 (user, model, agent) 复用同一合成 Session
// ============================================================================

// withProxyTestConfig 设置全局配置（测试用），返回还原函数。
func withProxyTestConfig(t *testing.T) func() {
	t.Helper()
	old := config.G
	cfg := config.GetDefaultConfig()
	cfg.AgentSyntheticSessionMaxMinutes = 20
	cfg.AgentSyntheticSessionMaxRequests = 120
	config.G = cfg
	return func() { config.G = old }
}

// ---- 1. 原生识别命中 → 直接使用，不合成 ----

func TestResolveRequestSession_NativeHit(t *testing.T) {
	defer withProxyTestConfig(t)()
	modelsdb.ResetSyntheticSessionCache()
	defer modelsdb.ResetSyntheticSessionCache()

	h := http.Header{}
	h.Set("User-Agent", "opencode/latest/2.3.0/cli")
	h.Set("X-OpenCode-Session-Id", "ses_native_session_id_0001")

	body := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	res := resolveRequestSession(body, protocol.AgentProtocolType_OpenAI, h, "alice", "gpt-4")

	if res.EffectiveSessionID != "ses_native_session_id_0001" {
		t.Errorf("EffectiveSessionID = %q, want native session", res.EffectiveSessionID)
	}
	if res.AgentToolSessionID != "ses_native_session_id_0001" {
		t.Errorf("AgentToolSessionID = %q, want native session", res.AgentToolSessionID)
	}
	if res.Synthetic {
		t.Error("native hit must not be marked synthetic")
	}
}

// ---- 2. OpenAI 协议未识别 → 合成 ----

func TestResolveRequestSession_OpenAIUnrecognized_Synthesized(t *testing.T) {
	defer withProxyTestConfig(t)()
	modelsdb.ResetSyntheticSessionCache()
	defer modelsdb.ResetSyntheticSessionCache()

	h := http.Header{}
	h.Set("User-Agent", "some-unknown-sdk/1.2.3")

	body := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	res := resolveRequestSession(body, protocol.AgentProtocolType_OpenAI, h, "alice", "gpt-4")

	if !res.Synthetic {
		t.Error("OpenAI unrecognized request must be synthesized")
	}
	if !modelsdb.IsSyntheticSessionID(res.EffectiveSessionID) {
		t.Errorf("EffectiveSessionID = %q, want synthetic prefix", res.EffectiveSessionID)
	}
	if res.AgentToolSessionID != "" {
		t.Errorf("AgentToolSessionID = %q, want empty (未原生识别)", res.AgentToolSessionID)
	}
}

// ---- 3. Anthropic 协议未识别且非白名单 → 占位 ----

func TestResolveRequestSession_AnthropicUnrecognized_Placeholder(t *testing.T) {
	defer withProxyTestConfig(t)()
	modelsdb.ResetSyntheticSessionCache()
	defer modelsdb.ResetSyntheticSessionCache()

	h := http.Header{}
	h.Set("User-Agent", "some-unknown-sdk/1.2.3")

	body := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	res := resolveRequestSession(body, protocol.AgentProtocolType_Anthropic, h, "alice", "gpt-4")

	if res.EffectiveSessionID != UnknownSessionID {
		t.Errorf("EffectiveSessionID = %q, want %q", res.EffectiveSessionID, UnknownSessionID)
	}
	if res.Synthetic {
		t.Error("non-whitelisted Anthropic agent must not be synthesized")
	}
}

// ---- 4. Anthropic 协议白名单 Agent → 合成（保持既有行为） ----

func TestResolveRequestSession_AnthropicWhitelist_Synthesized(t *testing.T) {
	defer withProxyTestConfig(t)()
	modelsdb.ResetSyntheticSessionCache()
	defer modelsdb.ResetSyntheticSessionCache()

	h := http.Header{}
	h.Set("User-Agent", "claude-cli/1.0.18")

	body := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	res := resolveRequestSession(body, protocol.AgentProtocolType_Anthropic, h, "alice", "gpt-4")

	if !res.Synthetic {
		t.Error("whitelisted Anthropic agent must be synthesized")
	}
	if !modelsdb.IsSyntheticSessionID(res.EffectiveSessionID) {
		t.Errorf("EffectiveSessionID = %q, want synthetic prefix", res.EffectiveSessionID)
	}
}

// ---- 5. 同一 (user, model, agent) 连续请求复用同一合成 Session ----

func TestResolveRequestSession_SyntheticReuse(t *testing.T) {
	defer withProxyTestConfig(t)()
	modelsdb.ResetSyntheticSessionCache()
	defer modelsdb.ResetSyntheticSessionCache()

	h := http.Header{}
	h.Set("User-Agent", "some-unknown-sdk/1.2.3")
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)

	first := resolveRequestSession(body, protocol.AgentProtocolType_OpenAI, h, "alice", "gpt-4")
	second := resolveRequestSession(body, protocol.AgentProtocolType_OpenAI, h, "alice", "gpt-4")
	if first.EffectiveSessionID != second.EffectiveSessionID {
		t.Errorf("same key should reuse synthetic session: %q vs %q",
			first.EffectiveSessionID, second.EffectiveSessionID)
	}

	// 不同 Agent → 不同合成 Session
	h2 := http.Header{}
	h2.Set("User-Agent", "other-unknown-sdk/9.9.9")
	third := resolveRequestSession(body, protocol.AgentProtocolType_OpenAI, h2, "alice", "gpt-4")
	if third.EffectiveSessionID == first.EffectiveSessionID {
		t.Error("different agent must get a different synthetic session")
	}
}

// ---- 6. 请求数超限 → 合成 Session 轮换 ----

func TestResolveRequestSession_SyntheticRotation(t *testing.T) {
	old := config.G
	cfg := config.GetDefaultConfig()
	cfg.AgentSyntheticSessionMaxMinutes = 20
	cfg.AgentSyntheticSessionMaxRequests = 2
	config.G = cfg
	defer func() { config.G = old }()

	modelsdb.ResetSyntheticSessionCache()
	defer modelsdb.ResetSyntheticSessionCache()

	h := http.Header{}
	h.Set("User-Agent", "some-unknown-sdk/1.2.3")
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)

	s1 := resolveRequestSession(body, protocol.AgentProtocolType_OpenAI, h, "alice", "gpt-4")
	s2 := resolveRequestSession(body, protocol.AgentProtocolType_OpenAI, h, "alice", "gpt-4")
	if s1.EffectiveSessionID != s2.EffectiveSessionID {
		t.Errorf("session should be reused within limit: %q vs %q", s1.EffectiveSessionID, s2.EffectiveSessionID)
	}
	s3 := resolveRequestSession(body, protocol.AgentProtocolType_OpenAI, h, "alice", "gpt-4")
	if s3.EffectiveSessionID == s1.EffectiveSessionID {
		t.Error("session must rotate after reaching request limit")
	}
}

// ---- 7. headers 为 nil 不 panic ----

func TestResolveRequestSession_NilHeaders(t *testing.T) {
	defer withProxyTestConfig(t)()
	modelsdb.ResetSyntheticSessionCache()
	defer modelsdb.ResetSyntheticSessionCache()

	body := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	res := resolveRequestSession(body, protocol.AgentProtocolType_OpenAI, nil, "alice", "gpt-4")
	if !res.Synthetic {
		t.Error("OpenAI request with nil headers should still be synthesized")
	}
}

// ---- 8. 用户名/模型名为空 → 无法合成 → 占位 ----

func TestResolveRequestSession_EmptyUserOrModel(t *testing.T) {
	defer withProxyTestConfig(t)()
	modelsdb.ResetSyntheticSessionCache()
	defer modelsdb.ResetSyntheticSessionCache()

	h := http.Header{}
	h.Set("User-Agent", "some-unknown-sdk/1.2.3")
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)

	res := resolveRequestSession(body, protocol.AgentProtocolType_OpenAI, h, "", "gpt-4")
	if res.EffectiveSessionID != UnknownSessionID {
		t.Errorf("EffectiveSessionID = %q, want %q (空用户名无法合成)", res.EffectiveSessionID, UnknownSessionID)
	}
	res = resolveRequestSession(body, protocol.AgentProtocolType_OpenAI, h, "alice", "")
	if res.EffectiveSessionID != UnknownSessionID {
		t.Errorf("EffectiveSessionID = %q, want %q (空模型名无法合成)", res.EffectiveSessionID, UnknownSessionID)
	}
}
