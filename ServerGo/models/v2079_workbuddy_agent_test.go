package models

import (
	"testing"
)

// ============================================================================
// v2.0.79 阶段DD：WorkBuddy 接入经济型算法的 Agent 白名单 / 合成 session 兜底
// ============================================================================

// ---- 1. WorkBuddy 属于「高阶 Agent」，不再落入知识问答（KB）分支 ----

func TestIsAdvancedAgentToolName_WorkBuddy_v2079(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		{"WorkBuddy", true},
		{"workbuddy", true},
		{"WorkBuddy/5.9.3 WorkBuddy/5.9.3 CLI/2.165.0", true},
		{"unknown", false},
		{"", false},
	}
	for _, tt := range tests {
		if got := IsAdvancedAgentToolName(tt.name); got != tt.want {
			t.Errorf("IsAdvancedAgentToolName(%q) = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// ---- 2. WorkBuddy 命中合成 session 兜底名单（请求头缺失时不退化成固定源站） ----

func TestIsSyntheticSessionEligibleAgent_WorkBuddy_v2079(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		{"WorkBuddy", true},
		{"workbuddy", true},
		{"WorkBuddy/5.9.3 WorkBuddy/5.9.3 CLI/2.165.0", true},
		{"unknown-agent", false},
		{"", false},
	}
	for _, tt := range tests {
		if got := IsSyntheticSessionEligibleAgent(tt.name); got != tt.want {
			t.Errorf("IsSyntheticSessionEligibleAgent(%q) = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// ---- 3. 知识问答分支判定：WorkBuddy 请求（有 tools）不再被判为 KB ----

func TestIsKnowledgeBaseRequest_WorkBuddy_v2079(t *testing.T) {
	// 有 session → 非 KB
	if IsKnowledgeBaseRequest("c160f666-6411-4ef7-89c9-24b491b2fe1f", "", "WorkBuddy") {
		t.Error("WorkBuddy with session_id must not be treated as KB request")
	}
	// 无 session 但属于高阶 Agent → 非 KB
	if IsKnowledgeBaseRequest("", "", "WorkBuddy") {
		t.Error("WorkBuddy must not be treated as KB request even without session_id")
	}
	// 无 session + 有 tools → 非 KB
	if IsKnowledgeBaseRequest("", "bash,read", "unknown-agent") {
		t.Error("request with tools must not be treated as KB request")
	}
	// 无 session + 无 tools + 普通 Agent → 仍是 KB（回归保护）
	if !IsKnowledgeBaseRequest("", "", "unknown-agent") {
		t.Error("plain agent without session/tools must still be treated as KB request")
	}
}
