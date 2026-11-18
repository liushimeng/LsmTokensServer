package models

import (
	"testing"
	"time"

	"github.com/lishimeng/LsmTokensServer/config"
	"github.com/lishimeng/LsmTokensServer/protocol"
)

// ============================================================================
// v2.0.80 阶段DE：合成 Session 轮换策略测试
//
// 轮换条件（任一命中即重新生成新的 self_generate_* Session）：
//   1. 绝对存活超时：默认 20 分钟（agentSyntheticSessionMaxMinutes）
//   2. 连续请求数超限：默认 120 次（agentSyntheticSessionMaxRequests）
//   3. 空闲超时：默认 15 分钟（agentSessionIdleTimeoutMinutes，v2.0.76 阶段BD）
// ============================================================================

// withSyntheticRotationConfig 临时替换全局配置（轮换阈值），返回还原函数。
func withSyntheticRotationConfig(t *testing.T, minutes, requests int) func() {
	t.Helper()
	old := config.G
	cfg := config.GetDefaultConfig()
	cfg.AgentSyntheticSessionMaxMinutes = minutes
	cfg.AgentSyntheticSessionMaxRequests = requests
	cfg.AgentSessionIdleTimeoutMinutes = 15
	config.G = cfg
	return func() { config.G = old }
}

// ---- 1. 连续请求数轮换（默认语义：最多服务 N 个请求） ----

func TestGetOrSynthesizeSessionID_MaxRequestsRotation(t *testing.T) {
	defer withSyntheticRotationConfig(t, 20, 3)()
	ResetSyntheticSessionCache()
	defer ResetSyntheticSessionCache()

	const maxReq = 3
	first, ok := GetOrSynthesizeSessionID("u1", "m1", "agent-a")
	if !ok {
		t.Fatal("first call should succeed")
	}
	// 第 2、3 次仍复用同一 Session（未达上限）
	for i := 2; i <= maxReq; i++ {
		got, ok := GetOrSynthesizeSessionID("u1", "m1", "agent-a")
		if !ok {
			t.Fatalf("call %d should succeed", i)
		}
		if got != first {
			t.Fatalf("call %d: expected reuse %q, got %q", i, first, got)
		}
	}
	// 第 4 次：已达上限 → 轮换出新 Session
	rotated, ok := GetOrSynthesizeSessionID("u1", "m1", "agent-a")
	if !ok {
		t.Fatal("rotation call should succeed")
	}
	if rotated == first {
		t.Errorf("expected new session_id after %d requests, got same %q", maxReq, rotated)
	}
	if !IsSyntheticSessionID(rotated) {
		t.Errorf("rotated session_id %q should keep synthetic prefix", rotated)
	}
	// 轮换后计数重置：新 Session 再服务 3 次
	for i := 2; i <= maxReq; i++ {
		got, _ := GetOrSynthesizeSessionID("u1", "m1", "agent-a")
		if got != rotated {
			t.Fatalf("post-rotation call %d: expected reuse %q, got %q", i, rotated, got)
		}
	}
}

// ---- 2. 绝对存活时长轮换（默认 20 分钟） ----

func TestGetOrSynthesizeSessionID_MaxLifetimeRotation(t *testing.T) {
	defer withSyntheticRotationConfig(t, 20, 120)()
	ResetSyntheticSessionCache()
	defer ResetSyntheticSessionCache()

	// 注入一个「已存活 21 分钟」的条目（超过默认 20 分钟上限）
	syntheticSessionCacheMu.Lock()
	syntheticSessionCache["u2|m2|agent-a"] = &syntheticSessionEntry{
		SessionID:    "self_generate_stale0000000000000000000",
		CreatedAt:    time.Now().Add(-21 * time.Minute),
		LastUsed:     time.Now(),
		RequestCount: 5,
	}
	syntheticSessionCacheMu.Unlock()

	got, ok := GetOrSynthesizeSessionID("u2", "m2", "agent-a")
	if !ok {
		t.Fatal("call should succeed")
	}
	if got == "self_generate_stale0000000000000000000" {
		t.Error("stale session (age > 20min) must be rotated")
	}
	if !IsSyntheticSessionID(got) {
		t.Errorf("rotated id %q should keep synthetic prefix", got)
	}
}

// ---- 3. 存活未超限但请求数超限 → 也轮换 ----

func TestGetOrSynthesizeSessionID_RequestCountOverridesLifetime(t *testing.T) {
	defer withSyntheticRotationConfig(t, 20, 5)()
	ResetSyntheticSessionCache()
	defer ResetSyntheticSessionCache()

	syntheticSessionCacheMu.Lock()
	syntheticSessionCache["u3|m3|agent-a"] = &syntheticSessionEntry{
		SessionID:    "self_generate_busy00000000000000000000",
		CreatedAt:    time.Now().Add(-1 * time.Minute),
		LastUsed:     time.Now(),
		RequestCount: 5, // 已达上限
	}
	syntheticSessionCacheMu.Unlock()

	got, ok := GetOrSynthesizeSessionID("u3", "m3", "agent-a")
	if !ok {
		t.Fatal("call should succeed")
	}
	if got == "self_generate_busy00000000000000000000" {
		t.Error("session at request-count limit must be rotated")
	}
}

// ---- 4. 空闲超时轮换（v2.0.76 阶段BD 语义保持） ----

func TestGetOrSynthesizeSessionID_IdleRotation(t *testing.T) {
	defer withSyntheticRotationConfig(t, 20, 120)()
	ResetSyntheticSessionCache()
	defer ResetSyntheticSessionCache()

	syntheticSessionCacheMu.Lock()
	syntheticSessionCache["u4|m4|agent-a"] = &syntheticSessionEntry{
		SessionID:    "self_generate_idle00000000000000000000",
		CreatedAt:    time.Now().Add(-1 * time.Minute),
		LastUsed:     time.Now().Add(-16 * time.Minute), // 空闲超过 15 分钟
		RequestCount: 3,
	}
	syntheticSessionCacheMu.Unlock()

	got, ok := GetOrSynthesizeSessionID("u4", "m4", "agent-a")
	if !ok {
		t.Fatal("call should succeed")
	}
	if got == "self_generate_idle00000000000000000000" {
		t.Error("idle session must be rotated")
	}
}

// ---- 5. 缓存键含 Agent 维度：同用户同模型的不同 Agent 各自独立 ----

func TestGetOrSynthesizeSessionID_AgentIsolation(t *testing.T) {
	defer withSyntheticRotationConfig(t, 20, 120)()
	ResetSyntheticSessionCache()
	defer ResetSyntheticSessionCache()

	idA, _ := GetOrSynthesizeSessionID("u5", "m5", "agent-a")
	idB, _ := GetOrSynthesizeSessionID("u5", "m5", "agent-b")
	if idA == idB {
		t.Errorf("different agents must get different synthetic session (both %q)", idA)
	}
	// 同 Agent 复用
	idA2, _ := GetOrSynthesizeSessionID("u5", "m5", "agent-a")
	if idA2 != idA {
		t.Errorf("same agent should reuse session: %q vs %q", idA, idA2)
	}
}

// ---- 6. 合成范围规则：OpenAI 协议恒合成；Anthropic 协议按白名单 ----

func TestShouldSynthesizeSession_v2080(t *testing.T) {
	tests := []struct {
		name     string
		protocol int
		agent    string
		want     bool
	}{
		{"openai + unknown agent", protocol.AgentProtocolType_OpenAI, "some-random-sdk", true},
		{"openai + empty agent", protocol.AgentProtocolType_OpenAI, "", true},
		{"openai + claude-code", protocol.AgentProtocolType_OpenAI, "claude-code", true},
		{"anthropic + whitelist agent", protocol.AgentProtocolType_Anthropic, "claude-cli", true},
		{"anthropic + opencode", protocol.AgentProtocolType_Anthropic, "opencode", true},
		{"anthropic + unknown agent", protocol.AgentProtocolType_Anthropic, "some-random-sdk", false},
		{"anthropic + empty agent", protocol.AgentProtocolType_Anthropic, "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ShouldSynthesizeSession(tc.protocol, tc.agent); got != tc.want {
				t.Errorf("ShouldSynthesizeSession(%d, %q) = %v, want %v", tc.protocol, tc.agent, got, tc.want)
			}
		})
	}
}

// ---- 7. 轮换阈值读取配置 ----

func TestSyntheticSessionRotationGetters(t *testing.T) {
	defer withSyntheticRotationConfig(t, 33, 77)()
	if got := GetSyntheticSessionMaxLifetime(); got != 33*time.Minute {
		t.Errorf("GetSyntheticSessionMaxLifetime() = %v, want 33m", got)
	}
	if got := GetSyntheticSessionMaxRequests(); got != 77 {
		t.Errorf("GetSyntheticSessionMaxRequests() = %d, want 77", got)
	}
}

// ---- 8. 配置缺失（config.G == nil）时回退默认 20 分钟 / 120 次 ----

func TestSyntheticSessionRotationDefaults_NoConfig(t *testing.T) {
	old := config.G
	config.G = nil
	defer func() { config.G = old }()

	if got := GetSyntheticSessionMaxLifetime(); got != config.DEFAULT_AGENT_SYNTHETIC_SESSION_MAX_MINUTES*time.Minute {
		t.Errorf("default lifetime = %v, want %dm", got, config.DEFAULT_AGENT_SYNTHETIC_SESSION_MAX_MINUTES)
	}
	if got := GetSyntheticSessionMaxRequests(); got != config.DEFAULT_AGENT_SYNTHETIC_SESSION_MAX_REQUESTS {
		t.Errorf("default max requests = %d, want %d", got, config.DEFAULT_AGENT_SYNTHETIC_SESSION_MAX_REQUESTS)
	}
}

// ---- 9. syntheticSessionExpired 三条件判定 ----

func TestSyntheticSessionExpired(t *testing.T) {
	defer withSyntheticRotationConfig(t, 20, 3)()
	now := time.Now()

	fresh := &syntheticSessionEntry{
		SessionID:    "self_generate_x",
		CreatedAt:    now.Add(-1 * time.Minute),
		LastUsed:     now,
		RequestCount: 1,
	}
	if syntheticSessionExpired(fresh, now) {
		t.Error("fresh entry must not be expired")
	}

	old := *fresh
	old.CreatedAt = now.Add(-21 * time.Minute)
	if !syntheticSessionExpired(&old, now) {
		t.Error("entry older than max lifetime must be expired")
	}

	busy := *fresh
	busy.RequestCount = 3
	if !syntheticSessionExpired(&busy, now) {
		t.Error("entry at request limit must be expired")
	}

	idle := *fresh
	idle.LastUsed = now.Add(-16 * time.Minute)
	if !syntheticSessionExpired(&idle, now) {
		t.Error("idle entry must be expired")
	}

	if !syntheticSessionExpired(nil, now) {
		t.Error("nil entry must be treated as expired")
	}
}
