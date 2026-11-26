package config

// 20261126 阶段DI: transactionRetentionDays 配置文件读取 → 归一化 → 回写全链路
//
// 「把 transactionRetentionDays 改成任意值后功能是否正常」的第一环：配置加载语义必须稳定。
//   - 显式合法值（1~3650）原样生效
//   - 显式 0 = 禁用自动清理（数据永久保留），不得被默认值覆盖
//   - 负值非法 → 回落默认 8 天
//   - > 3650 → 截断到 3650
//   - 旧配置缺失该字段 → 启用默认 8 天
//   - 被归一化的值回写文件后再次加载结果稳定

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadConfig_TransactionRetentionDays(t *testing.T) {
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

	cases := []struct {
		name  string
		raw   string
		want  int
		fixed bool // 归一化后应回写文件
	}{
		{"eight.conf", `{"transactionRetentionDays": 8}`, 8, false},
		{"one.conf", `{"transactionRetentionDays": 1}`, 1, false},
		{"three.conf", `{"transactionRetentionDays": 3}`, 3, false},
		{"fifteen.conf", `{"transactionRetentionDays": 15}`, 15, false},
		{"zero.conf", `{"transactionRetentionDays": 0}`, 0, false}, // 显式禁用：必须保留 0
		{"negative.conf", `{"transactionRetentionDays": -5}`, DEFAULT_TRANSACTION_RETENTION_DAYS, true},
		{"toobig.conf", `{"transactionRetentionDays": 5000}`, 3650, true},
		{"legacy.conf", `{"spiderCDPPort": 9222}`, DEFAULT_TRANSACTION_RETENTION_DAYS, true},
	}
	for _, c := range cases {
		cfg, path := load(c.name, c.raw)
		if cfg.TransactionRetentionDays != c.want {
			t.Errorf("%s: TransactionRetentionDays=%d, want %d", c.name, cfg.TransactionRetentionDays, c.want)
			continue
		}
		// 回写后的文件再次加载必须稳定（不得每次启动都反复改写）
		if c.fixed {
			again, err := LoadConfig(path)
			if err != nil {
				t.Fatalf("%s: reload after rewrite: %v", c.name, err)
			}
			if again.TransactionRetentionDays != c.want {
				t.Errorf("%s: after rewrite got %d, want %d", c.name, again.TransactionRetentionDays, c.want)
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("%s: read rewritten file: %v", c.name, err)
			}
			if !rawBytesContainsField(raw, "transactionRetentionDays") {
				t.Errorf("%s: 回写后的配置文件应包含 transactionRetentionDays 字段", c.name)
			}
		}
	}

	// 显式 0 不得被改写：再次加载仍是 0（禁用清理是运维的明确选择）
	_, zeroPath := load("zero.conf", `{"transactionRetentionDays": 0}`)
	zero2, err := LoadConfig(zeroPath)
	if err != nil {
		t.Fatalf("reload zero.conf: %v", err)
	}
	if zero2.TransactionRetentionDays != 0 {
		t.Errorf("显式 0（禁用清理）再次加载变成 %d，必须保持 0", zero2.TransactionRetentionDays)
	}
}

// TestDefaultConfig_TransactionRetentionDaysIs8 默认配置与示例模板同值（部署模板不得与代码默认值脱节）
func TestDefaultConfig_TransactionRetentionDaysIs8(t *testing.T) {
	if DEFAULT_TRANSACTION_RETENTION_DAYS != 8 {
		t.Errorf("DEFAULT_TRANSACTION_RETENTION_DAYS=%d, want 8", DEFAULT_TRANSACTION_RETENTION_DAYS)
	}
	if got := DefaultConfig().TransactionRetentionDays; got != 8 {
		t.Errorf("DefaultConfig().TransactionRetentionDays=%d, want 8", got)
	}
	if got := getDefaultConfig().TransactionRetentionDays; got != 8 {
		t.Errorf("getDefaultConfig().TransactionRetentionDays=%d, want 8", got)
	}
}
