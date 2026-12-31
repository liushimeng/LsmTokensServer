package config

// 阶段DL: 交易分表自动碎片回收配置加载 / 默认值 / 归一化 / 回写稳定性测试
//
// 契约：
//   1. 旧配置缺失字段 → 默认启用（Enabled=true）并补齐各默认阈值
//   2. 显式 transactionOptimizeEnabled=false → 保留 false（不得被默认 true 覆盖）
//   3. 窗口小时允许显式 0（午夜 0 点）→ 必须保留为 0
//   4. 非法越界值 → 回落默认并回写，二次加载稳定且包含新字段

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadConfig_TransactionOptimizeDefaultsAndOverrides(t *testing.T) {
	dir := t.TempDir()
	load := func(name, body string) (*LsmTokensServerConfig, string) {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		cfg, err := LoadConfig(path)
		if err != nil {
			t.Fatalf("LoadConfig(%s): %v", name, err)
		}
		return cfg, path
	}

	// 1. 旧配置缺失字段
	legacy, _ := load("legacy_opt.conf", `{"transactionRetentionDays": 8}`)
	def := GetDefaultConfig()
	if !legacy.TransactionOptimizeEnabled {
		t.Fatalf("旧配置缺失 transactionOptimizeEnabled 应默认启用")
	}
	if legacy.TransactionOptimizeMinFreeGB != DEFAULT_TRANSACTION_OPTIMIZE_MIN_FREE_GB ||
		legacy.TransactionOptimizeMinFreeRatioPct != DEFAULT_TRANSACTION_OPTIMIZE_MIN_FREE_RATIO_PCT ||
		legacy.TransactionOptimizeCooldownHours != DEFAULT_TRANSACTION_OPTIMIZE_COOLDOWN_HOURS ||
		legacy.TransactionOptimizeMaxPerRun != DEFAULT_TRANSACTION_OPTIMIZE_MAX_PER_RUN ||
		legacy.TransactionOptimizeMinDiskFreeGB != DEFAULT_TRANSACTION_OPTIMIZE_MIN_DISK_FREE_GB ||
		legacy.TransactionOptimizeWindowStartHour != DEFAULT_TRANSACTION_OPTIMIZE_WINDOW_START_HOUR ||
		legacy.TransactionOptimizeWindowEndHour != DEFAULT_TRANSACTION_OPTIMIZE_WINDOW_END_HOUR ||
		legacy.TransactionOptimizeTimeoutMinutes != DEFAULT_TRANSACTION_OPTIMIZE_TIMEOUT_MINUTES {
		t.Errorf("默认值不匹配: %+v", legacy)
	}
	if def.TransactionOptimizeWindowStartHour != 2 || def.TransactionOptimizeWindowEndHour != 7 {
		t.Errorf("默认窗口应为 2-7，got %d-%d", def.TransactionOptimizeWindowStartHour, def.TransactionOptimizeWindowEndHour)
	}

	// 2. 显式关闭 + 窗口 0 点
	explicit, _ := load("explicit_opt.conf", `{"transactionOptimizeEnabled":false,"transactionOptimizeWindowStartHour":0,"transactionOptimizeWindowEndHour":23,"transactionOptimizeMinFreeGB":10}`)
	if explicit.TransactionOptimizeEnabled {
		t.Errorf("显式 transactionOptimizeEnabled=false 被覆盖为 true")
	}
	if explicit.TransactionOptimizeWindowStartHour != 0 || explicit.TransactionOptimizeWindowEndHour != 23 {
		t.Errorf("显式窗口 0-23 未保留: %d-%d", explicit.TransactionOptimizeWindowStartHour, explicit.TransactionOptimizeWindowEndHour)
	}
	if explicit.TransactionOptimizeMinFreeGB != 10 {
		t.Errorf("自定义 minFreeGB=10 未保留: %d", explicit.TransactionOptimizeMinFreeGB)
	}

	// 3. 非法值归一化 + 回写稳定
	bad, badPath := load("bad_opt.conf", `{"transactionOptimizeMinFreeGB":-5,"transactionOptimizeMinFreeRatioPct":200,"transactionOptimizeCooldownHours":0,"transactionOptimizeMaxPerRun":99,"transactionOptimizeWindowStartHour":-3,"transactionOptimizeWindowEndHour":99,"transactionOptimizeTimeoutMinutes":1}`)
	if bad.TransactionOptimizeMinFreeGB != DEFAULT_TRANSACTION_OPTIMIZE_MIN_FREE_GB ||
		bad.TransactionOptimizeMinFreeRatioPct != DEFAULT_TRANSACTION_OPTIMIZE_MIN_FREE_RATIO_PCT ||
		bad.TransactionOptimizeCooldownHours != DEFAULT_TRANSACTION_OPTIMIZE_COOLDOWN_HOURS ||
		bad.TransactionOptimizeMaxPerRun != DEFAULT_TRANSACTION_OPTIMIZE_MAX_PER_RUN ||
		bad.TransactionOptimizeWindowStartHour != DEFAULT_TRANSACTION_OPTIMIZE_WINDOW_START_HOUR ||
		bad.TransactionOptimizeWindowEndHour != DEFAULT_TRANSACTION_OPTIMIZE_WINDOW_END_HOUR ||
		bad.TransactionOptimizeTimeoutMinutes != DEFAULT_TRANSACTION_OPTIMIZE_TIMEOUT_MINUTES {
		t.Errorf("非法值未归一化回默认: %+v", bad)
	}
	again, err := LoadConfig(badPath)
	if err != nil {
		t.Fatalf("二次加载失败: %v", err)
	}
	if again.TransactionOptimizeWindowStartHour != DEFAULT_TRANSACTION_OPTIMIZE_WINDOW_START_HOUR {
		t.Errorf("回写后二次加载不稳定")
	}
	raw, _ := os.ReadFile(badPath)
	if !rawBytesContainsField(raw, "transactionOptimizeEnabled") || !rawBytesContainsField(raw, "transactionOptimizeWindowStartHour") {
		t.Errorf("回写文件缺少 transactionOptimize* 字段: %s", string(raw))
	}
}
