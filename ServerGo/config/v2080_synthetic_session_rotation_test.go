package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// ============================================================================
// v2.0.80 阶段DE：合成 Session 轮换参数配置测试
//
//   - agentSyntheticSessionMaxMinutes  默认 20（1~1440 合法）
//   - agentSyntheticSessionMaxRequests 默认 120（1~100000 合法）
// ============================================================================

// TestDefaultSyntheticSessionRotationConfig 默认值符合需求（20 分钟 / 120 次）
func TestDefaultSyntheticSessionRotationConfig(t *testing.T) {
	cfg := GetDefaultConfig()
	if cfg.AgentSyntheticSessionMaxMinutes != DEFAULT_AGENT_SYNTHETIC_SESSION_MAX_MINUTES {
		t.Errorf("default AgentSyntheticSessionMaxMinutes = %d, want %d",
			cfg.AgentSyntheticSessionMaxMinutes, DEFAULT_AGENT_SYNTHETIC_SESSION_MAX_MINUTES)
	}
	if cfg.AgentSyntheticSessionMaxRequests != DEFAULT_AGENT_SYNTHETIC_SESSION_MAX_REQUESTS {
		t.Errorf("default AgentSyntheticSessionMaxRequests = %d, want %d",
			cfg.AgentSyntheticSessionMaxRequests, DEFAULT_AGENT_SYNTHETIC_SESSION_MAX_REQUESTS)
	}
	// 需求明确的默认值
	if DEFAULT_AGENT_SYNTHETIC_SESSION_MAX_MINUTES != 20 {
		t.Errorf("DEFAULT_AGENT_SYNTHETIC_SESSION_MAX_MINUTES = %d, want 20", DEFAULT_AGENT_SYNTHETIC_SESSION_MAX_MINUTES)
	}
	if DEFAULT_AGENT_SYNTHETIC_SESSION_MAX_REQUESTS != 120 {
		t.Errorf("DEFAULT_AGENT_SYNTHETIC_SESSION_MAX_REQUESTS = %d, want 120", DEFAULT_AGENT_SYNTHETIC_SESSION_MAX_REQUESTS)
	}
}

// TestValidateAndFixConfig_SyntheticSessionRotation 非法值回退默认、合法值保留
func TestValidateAndFixConfig_SyntheticSessionRotation(t *testing.T) {
	cases := []struct {
		name         string
		minutes      int
		requests     int
		wantMinutes  int
		wantRequests int
	}{
		{"valid 20/120", 20, 120, 20, 120},
		{"valid custom 5/7", 5, 7, 5, 7},
		{"min boundary 1/1", 1, 1, 1, 1},
		{"max boundary 1440/100000", 1440, 100000, 1440, 100000},
		{"zero minutes → default", 0, 120, 20, 120},
		{"negative minutes → default", -1, 120, 20, 120},
		{"too large minutes → default", 1441, 120, 20, 120},
		{"zero requests → default", 20, 0, 20, 120},
		{"negative requests → default", 20, -5, 20, 120},
		{"too large requests → default", 20, 100001, 20, 120},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := GetDefaultConfig()
			cfg.AgentSyntheticSessionMaxMinutes = tc.minutes
			cfg.AgentSyntheticSessionMaxRequests = tc.requests
			validateAndFixConfig(cfg)
			if cfg.AgentSyntheticSessionMaxMinutes != tc.wantMinutes {
				t.Errorf("AgentSyntheticSessionMaxMinutes = %d, want %d", cfg.AgentSyntheticSessionMaxMinutes, tc.wantMinutes)
			}
			if cfg.AgentSyntheticSessionMaxRequests != tc.wantRequests {
				t.Errorf("AgentSyntheticSessionMaxRequests = %d, want %d", cfg.AgentSyntheticSessionMaxRequests, tc.wantRequests)
			}
		})
	}
}

// TestLoadConfig_SyntheticSessionRotation 旧配置缺失字段 → 默认值；显式值 → 保留
func TestLoadConfig_SyntheticSessionRotation(t *testing.T) {
	dir := t.TempDir()

	// 1. 旧配置（无新字段）→ 回退默认 20 / 120
	oldPath := filepath.Join(dir, "old.conf")
	oldCfg := map[string]interface{}{"managerWebListenPort": 9101}
	data, _ := json.Marshal(oldCfg)
	if err := os.WriteFile(oldPath, data, 0644); err != nil {
		t.Fatalf("write old conf: %v", err)
	}
	loaded, err := LoadConfig(oldPath)
	if err != nil {
		t.Fatalf("LoadConfig(old) error: %v", err)
	}
	if loaded.AgentSyntheticSessionMaxMinutes != DEFAULT_AGENT_SYNTHETIC_SESSION_MAX_MINUTES {
		t.Errorf("old conf minutes = %d, want default %d", loaded.AgentSyntheticSessionMaxMinutes, DEFAULT_AGENT_SYNTHETIC_SESSION_MAX_MINUTES)
	}
	if loaded.AgentSyntheticSessionMaxRequests != DEFAULT_AGENT_SYNTHETIC_SESSION_MAX_REQUESTS {
		t.Errorf("old conf requests = %d, want default %d", loaded.AgentSyntheticSessionMaxRequests, DEFAULT_AGENT_SYNTHETIC_SESSION_MAX_REQUESTS)
	}

	// 2. 显式配置 → 保留用户值
	newPath := filepath.Join(dir, "new.conf")
	newCfg := map[string]interface{}{
		"managerWebListenPort":             9101,
		"agentSyntheticSessionMaxMinutes":  45,
		"agentSyntheticSessionMaxRequests": 300,
	}
	data, _ = json.Marshal(newCfg)
	if err := os.WriteFile(newPath, data, 0644); err != nil {
		t.Fatalf("write new conf: %v", err)
	}
	loaded, err = LoadConfig(newPath)
	if err != nil {
		t.Fatalf("LoadConfig(new) error: %v", err)
	}
	if loaded.AgentSyntheticSessionMaxMinutes != 45 {
		t.Errorf("explicit minutes = %d, want 45", loaded.AgentSyntheticSessionMaxMinutes)
	}
	if loaded.AgentSyntheticSessionMaxRequests != 300 {
		t.Errorf("explicit requests = %d, want 300", loaded.AgentSyntheticSessionMaxRequests)
	}
}

// TestLoadConfig_SyntheticSessionRotationInvalid 非法显式值 → 回退默认
func TestLoadConfig_SyntheticSessionRotationInvalid(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "invalid.conf")
	cfg := map[string]interface{}{
		"managerWebListenPort":             9101,
		"agentSyntheticSessionMaxMinutes":  9999,
		"agentSyntheticSessionMaxRequests": 0,
	}
	data, _ := json.Marshal(cfg)
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatalf("write conf: %v", err)
	}
	loaded, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig error: %v", err)
	}
	if loaded.AgentSyntheticSessionMaxMinutes != DEFAULT_AGENT_SYNTHETIC_SESSION_MAX_MINUTES {
		t.Errorf("invalid minutes = %d, want default %d", loaded.AgentSyntheticSessionMaxMinutes, DEFAULT_AGENT_SYNTHETIC_SESSION_MAX_MINUTES)
	}
	if loaded.AgentSyntheticSessionMaxRequests != DEFAULT_AGENT_SYNTHETIC_SESSION_MAX_REQUESTS {
		t.Errorf("invalid requests = %d, want default %d", loaded.AgentSyntheticSessionMaxRequests, DEFAULT_AGENT_SYNTHETIC_SESSION_MAX_REQUESTS)
	}
}
