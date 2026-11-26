package api

// ============================================================================
// 汇总统计 HTTP 路径统一 span 编码修正契约测试
//
// 背景：transactionRetentionDays 由 15 调整为 8 后，前端动态档位上限收缩到 9 天，
// 10 档中有 5 档是小时档（1h/3h/4h/8h/12h）。HTTP 路径（full_http 与 stage 4
// 「加载全部」model_distribution_full）遗留的 `if days <= 0 { days = 7 }` 会把小时档
// （负值 span）整体误判成 7 天，与 WebSocket 主路径口径不一致。
//
// 守护：
//   1. normalizeChatStatsSpan：0 回落 7；正/负 span 原样保留；越界裁剪到 365 天 / 720 小时
//   2. chatStatsDisplayDays：与 WS 聚合器 displayDays 同规则（小时窗口向上取整，至少 1）
//   3. full_http / model_distribution_full handler：小时档位透传且返回小时桶（13 个）
//      而非 7 天桶（169 个）
// ============================================================================

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestNormalizeChatStatsSpan 统一 span 编码归一化边界
func TestNormalizeChatStatsSpan(t *testing.T) {
	cases := []struct {
		in, want int
		desc     string
	}{
		{0, 7, "0（无限制/缺省）回落 7 天（保持历史缺省行为）"},
		{7, 7, "7 天原样"},
		{9, 9, "保留期 8 天的上限档 9 天原样"},
		{-1, -1, "1 小时档原样（旧实现误判为 7）"},
		{-12, -12, "12 小时档原样（旧实现误判为 7）"},
		{-720, -720, "小时下限 -720 原样"},
		{-1000, -720, "越界小时裁剪到 -720"},
		{400, 365, "越界天数裁剪到 365"},
	}
	for _, c := range cases {
		if got := normalizeChatStatsSpan(c.in); got != c.want {
			t.Errorf("%s: normalizeChatStatsSpan(%d)=%d, want %d", c.desc, c.in, got, c.want)
		}
	}
}

// TestChatStatsDisplayDays 展示用天数换算（与 WS 聚合器 displayDays 同规则）
func TestChatStatsDisplayDays(t *testing.T) {
	cases := []struct {
		in, want int
		desc     string
	}{
		{9, 9, "9 天 → 9"},
		{365, 365, "365 天 → 365"},
		{-1, 1, "1 小时 → 向上取整 1 天"},
		{-12, 1, "12 小时 → 向上取整 1 天"},
		{-24, 1, "24 小时 → 1 天"},
		{-25, 2, "25 小时 → 2 天"},
		{-48, 2, "48 小时 → 2 天"},
		{0, 0, "0 → 0（无限制）"},
	}
	for _, c := range cases {
		if got := chatStatsDisplayDays(c.in); got != c.want {
			t.Errorf("%s: chatStatsDisplayDays(%d)=%d, want %d", c.desc, c.in, got, c.want)
		}
	}
}

// TestChatAnalysisTotalFullHTTP_HourSpanNotCoerced 小时档位不得被强制成 7 天
func TestChatAnalysisTotalFullHTTP_HourSpanNotCoerced(t *testing.T) {
	restore := setupCleanupSQLite_local(t)
	defer restore()

	call := func(days int) ChatAnalysisTotalFullHTTPResponse {
		body := fmt.Sprintf(`{"user_name":"u","model_name":"m","days":%d,"action":"full_http"}`, days)
		req := httptest.NewRequest(http.MethodPost, "/ChatAnalysisTotalInterface", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		chatAnalysisTotalInterfaceHandle(rec, req)
		var resp ChatAnalysisTotalFullHTTPResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("days=%d: decode failed: %v (body=%s)", days, err, rec.Body.String())
		}
		return resp
	}

	windowDays := func(m map[string]interface{}) int {
		if v, ok := m["window_days"].(float64); ok {
			return int(v)
		}
		return -1
	}

	// 小时档位：12 小时 → 响应 days 透传 -12，时间桶为小时桶（12 整点 + 当前小时 = 13 个），
	// window_days 向上取整为 1。旧实现会返回 days=7 且 169 个小时桶（7×24+1）。
	hour := call(-12)
	if !hour.Success {
		t.Fatalf("12 小时档位 success=false, message=%q", hour.Message)
	}
	if hour.Days != -12 {
		t.Errorf("12 小时档位 days=%d, want -12（不得被强制成 7 天）", hour.Days)
	}
	if n := len(hour.TimeStats); n < 12 || n > 13 {
		t.Errorf("12 小时档位 time_stats 桶数=%d, want 12~13 个小时桶（旧实现为 169）", n)
	}
	if wd := windowDays(hour.KPI); wd != 1 {
		t.Errorf("12 小时档位 kpi.window_days=%d, want 1", wd)
	}
	if wd := windowDays(hour.TokensSummary); wd != 1 {
		t.Errorf("12 小时档位 tokens_summary.window_days=%d, want 1", wd)
	}

	// 天档位：9 天（保留期 8 天的上限档）→ days=9，天桶 10 个（窗口起点所在日 + 9 天，
	// 20261126 起从窗口起点所在日补槽），window_days=9
	day := call(9)
	if !day.Success {
		t.Fatalf("9 天档位 success=false, message=%q", day.Message)
	}
	if day.Days != 9 {
		t.Errorf("9 天档位 days=%d, want 9", day.Days)
	}
	if n := len(day.TimeStats); n != 10 {
		t.Errorf("9 天档位 time_stats 桶数=%d, want 10 个天桶（窗口起点所在日 + 9 天）", n)
	}
	if wd := windowDays(day.KPI); wd != 9 {
		t.Errorf("9 天档位 kpi.window_days=%d, want 9", wd)
	}
}

// TestChatAnalysisTotalModelDistFull_HourSpanNotCoerced stage 4「加载全部」小时档位透传
func TestChatAnalysisTotalModelDistFull_HourSpanNotCoerced(t *testing.T) {
	restore := setupCleanupSQLite_local(t)
	defer restore()

	call := func(days int) ChatAnalysisTotalModelDistFullResponse {
		body := fmt.Sprintf(`{"user_name":"u","model_name":"m","days":%d,"action":"model_distribution_full"}`, days)
		req := httptest.NewRequest(http.MethodPost, "/ChatAnalysisTotalInterface", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		chatAnalysisTotalInterfaceHandle(rec, req)
		var resp ChatAnalysisTotalModelDistFullResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("days=%d: decode failed: %v (body=%s)", days, err, rec.Body.String())
		}
		return resp
	}

	hour := call(-12)
	if !hour.Success {
		t.Fatalf("12 小时档位 success=false, message=%q", hour.Message)
	}
	if hour.Days != -12 {
		t.Errorf("12 小时档位 days=%d, want -12（不得被强制成 7 天）", hour.Days)
	}
	day := call(9)
	if !day.Success {
		t.Fatalf("9 天档位 success=false, message=%q", day.Message)
	}
	if day.Days != 9 {
		t.Errorf("9 天档位 days=%d, want 9", day.Days)
	}
}
