package config

import (
	"os"
	"path/filepath"
	"testing"
)

// ============================================================================
// v2.0.81 阶段DF：Chrome 空闲回收阈值配置测试（懒启动）
//
//   spiderIdleShutdownSec
//     缺省 / 0        → 默认 600（与爬虫 session TTL 10 分钟对齐）
//     0 < N < 600     → 提到 600
//     N > 86400       → 封顶 86400
//     负值（如 -1）   → 归一化为 -1，表示禁用空闲回收
// ============================================================================

// TestDefaultSpiderIdleShutdownConfig 默认值 600 秒
func TestDefaultSpiderIdleShutdownConfig(t *testing.T) {
	cfg := GetDefaultConfig()
	if cfg.SpiderIdleShutdownSec != DEFAULT_SPIDER_IDLE_SHUTDOWN_SEC {
		t.Errorf("default SpiderIdleShutdownSec = %d, want %d", cfg.SpiderIdleShutdownSec, DEFAULT_SPIDER_IDLE_SHUTDOWN_SEC)
	}
	if DEFAULT_SPIDER_IDLE_SHUTDOWN_SEC != 600 {
		t.Errorf("DEFAULT_SPIDER_IDLE_SHUTDOWN_SEC = %d, want 600", DEFAULT_SPIDER_IDLE_SHUTDOWN_SEC)
	}
}

// TestValidateAndFixConfig_SpiderIdleShutdown 边界归一化
func TestValidateAndFixConfig_SpiderIdleShutdown(t *testing.T) {
	cases := []struct {
		name string
		in   int
		want int
	}{
		{"default 600", 600, 600},
		{"valid custom 1800", 1800, 1800},
		{"lower boundary 600", 600, 600},
		{"upper boundary 86400", 86400, 86400},
		{"zero → default 600", 0, 600},
		{"too small 1 → clamp 600 (session TTL)", 1, 600},
		{"too small 599 → clamp 600 (session TTL)", 599, 600},
		{"too large 86401 → cap 86400", 86401, 86400},
		{"-1 → disabled", -1, -1},
		{"other negative -100 → normalized -1", -100, -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := GetDefaultConfig()
			cfg.SpiderIdleShutdownSec = tc.in
			validateAndFixConfig(cfg)
			if cfg.SpiderIdleShutdownSec != tc.want {
				t.Errorf("SpiderIdleShutdownSec: in=%d, got %d, want %d", tc.in, cfg.SpiderIdleShutdownSec, tc.want)
			}
		})
	}
}

// TestLoadConfig_SpiderIdleShutdown 配置文件读取 → 归一化 → 回写全链路
func TestLoadConfig_SpiderIdleShutdown(t *testing.T) {
	dir := t.TempDir()
	load := func(name, body string) (*LsmTokensServerConfig, string) {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		cfg, err := LoadConfig(path)
		if err != nil {
			t.Fatalf("LoadConfig(%s) error: %v", name, err)
		}
		return cfg, path
	}

	// 1) 显式合法值：保留
	cfg, _ := load("custom.conf", `{"spiderIdleShutdownSec": 900}`)
	if cfg.SpiderIdleShutdownSec != 900 {
		t.Errorf("explicit 900: got %d", cfg.SpiderIdleShutdownSec)
	}

	// 2) -1：禁用空闲回收，原样保留
	cfg, _ = load("disabled.conf", `{"spiderIdleShutdownSec": -1}`)
	if cfg.SpiderIdleShutdownSec != -1 {
		t.Errorf("explicit -1 (disabled): got %d", cfg.SpiderIdleShutdownSec)
	}

	// 3) 旧配置缺失该键：默认 600
	cfg, _ = load("legacy.conf", `{"spiderCDPPort": 9222}`)
	if cfg.SpiderIdleShutdownSec != 600 {
		t.Errorf("missing key: got %d, want default 600", cfg.SpiderIdleShutdownSec)
	}

	// 4) 过小值：回写文件应已被归一化为 600，再次加载结果稳定
	cfg, path := load("toosmall.conf", `{"spiderIdleShutdownSec": 30}`)
	if cfg.SpiderIdleShutdownSec != 600 {
		t.Errorf("too small 30: got %d, want 600", cfg.SpiderIdleShutdownSec)
	}
	again, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig(rewrite) error: %v", err)
	}
	if again.SpiderIdleShutdownSec != 600 {
		t.Errorf("after rewrite: got %d, want 600 (rewritten value should be stable)", again.SpiderIdleShutdownSec)
	}
}
