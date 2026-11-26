// 20261126 阶段DI: 统计序列「按天补槽起点」回归测试
//
// 背景：滚动窗口 span 的数据过滤起点 cutoff = now − N×24h（或 N 小时）通常落在自然日中间，
// 该日只有部分数据在窗口内。旧实现按天补槽固定「今天向前 ceil(N) 天」，起点所在日的数据
// 计入总数却不进任何序列（生产实测「近 1 天」KPI 14017、趋势表只有 4597）。
//
// 守护：
//  1. SpanDayKeys / DayKeysFrom 纯函数（天档 / 小时档跨零点 / 无限制 / 上限裁剪 / 边界）
//  2. 各统计序列从窗口起点所在日补槽，且各行之和 = 窗口内行数
package models

import (
	"fmt"
	"testing"
	"time"

	"github.com/lishimeng/LsmTokensServer/database"
)

func dateKeysOf(keys []string) string {
	return fmt.Sprint(keys)
}

// TestSpanDayKeys_DaySpanCoversPartialStartDay 天档：窗口跨 N+1 个自然日，首键 = 起点所在日
func TestSpanDayKeys_DaySpanCoversPartialStartDay(t *testing.T) {
	now := time.Date(2026, 11, 26, 15, 40, 0, 0, time.Local)
	keys, ok := SpanDayKeys(now, 9)
	if !ok {
		t.Fatalf("SpanDayKeys(9) 应返回槽位")
	}
	if len(keys) != 10 {
		t.Fatalf("近 9 天覆盖 10 个自然日, got %d: %s", len(keys), dateKeysOf(keys))
	}
	if keys[0] != "2026-11-17" || keys[len(keys)-1] != "2026-11-26" {
		t.Fatalf("首末键=%s…%s, want 2026-11-17…2026-11-26", keys[0], keys[len(keys)-1])
	}
	for i := 1; i < len(keys); i++ {
		if keys[i] <= keys[i-1] {
			t.Fatalf("键必须严格递增: %s", dateKeysOf(keys))
		}
	}
	// 「近 1 天」同样跨 2 个自然日
	if k, _ := SpanDayKeys(now, 1); len(k) != 2 || k[0] != "2026-11-25" {
		t.Fatalf("近 1 天=%s, want [2026-11-25 2026-11-26]", dateKeysOf(k))
	}
}

// TestSpanDayKeys_HourSpanCrossingMidnight 小时档：跨零点 2 槽，不跨零点 1 槽
func TestSpanDayKeys_HourSpanCrossingMidnight(t *testing.T) {
	at9 := time.Date(2026, 11, 26, 9, 0, 0, 0, time.Local)
	if k, _ := SpanDayKeys(at9, -12); len(k) != 2 || k[0] != "2026-11-25" || k[1] != "2026-11-26" {
		t.Fatalf("09:00 近 12 小时=%s, want [2026-11-25 2026-11-26]", dateKeysOf(k))
	}
	at15 := time.Date(2026, 11, 26, 15, 0, 0, 0, time.Local)
	if k, _ := SpanDayKeys(at15, -12); len(k) != 1 || k[0] != "2026-11-26" {
		t.Fatalf("15:00 近 12 小时=%s, want [2026-11-26]", dateKeysOf(k))
	}
	// 跨月：11-01 03:00 查「近 4 小时」→ 起点 10-31 23:00
	atMonthEdge := time.Date(2026, 11, 1, 3, 0, 0, 0, time.Local)
	if k, _ := SpanDayKeys(atMonthEdge, -4); len(k) != 2 || k[0] != "2026-10-31" || k[1] != "2026-11-01" {
		t.Fatalf("跨月近 4 小时=%s, want [2026-10-31 2026-11-01]", dateKeysOf(k))
	}
	// 小时档上限 720h（30 天）→ 31 个自然日；下限 1 小时 → 1 槽
	if k, _ := SpanDayKeys(at9, -720); len(k) != 31 {
		t.Fatalf("近 720 小时覆盖 %d 天, want 31", len(k))
	}
	if k, _ := SpanDayKeys(at9, -1); len(k) != 1 {
		t.Fatalf("近 1 小时覆盖 %d 天, want 1", len(k))
	}
}

// TestSpanDayKeys_UnlimitedAndClamp 无限制不补槽；超出上限按 ClampStatsSpan 裁剪
func TestSpanDayKeys_UnlimitedAndClamp(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.Local)
	if k, ok := SpanDayKeys(now, 0); ok || k != nil {
		t.Fatalf("span=0 应回传 (nil,false) 交由调用方沿用历史窗口, got %v/%v", k, ok)
	}
	// 天档上限 365 → 366 个自然日
	if k, _ := SpanDayKeys(now, 1000); len(k) != 366 {
		t.Fatalf("span=1000 应裁剪到 365 天（366 槽）, got %d", len(k))
	}
	// 小时档下限 -720
	if k, _ := SpanDayKeys(now, -5000); len(k) != 31 {
		t.Fatalf("span=-5000 应裁剪到 720 小时（31 槽）, got %d", len(k))
	}
}

// TestDayKeysFrom_Edges 起点晚于 now → 只有今天；起点只取日期部分
func TestDayKeysFrom_Edges(t *testing.T) {
	now := time.Date(2026, 11, 26, 8, 30, 0, 0, time.Local)
	if k := DayKeysFrom(now, now.Add(48*time.Hour)); len(k) != 1 || k[0] != "2026-11-26" {
		t.Fatalf("起点晚于 now=%s, want [2026-11-26]", dateKeysOf(k))
	}
	// 同一天内的任意时刻 → 1 槽
	if k := DayKeysFrom(now, time.Date(2026, 11, 26, 0, 0, 1, 0, time.Local)); len(k) != 1 {
		t.Fatalf("同日起点=%s, want 1 槽", dateKeysOf(k))
	}
	// 23:59:59 的起点与次日 00:00:00 的 now → 2 槽
	k := DayKeysFrom(time.Date(2026, 11, 27, 0, 0, 0, 0, time.Local), time.Date(2026, 11, 26, 23, 59, 59, 0, time.Local))
	if len(k) != 2 || k[0] != "2026-11-26" || k[1] != "2026-11-27" {
		t.Fatalf("跨零点=%s, want [2026-11-26 2026-11-27]", dateKeysOf(k))
	}
	// UTC 起点（与 now 不同时区）按 now 的时区取日期
	k = DayKeysFrom(now, time.Date(2026, 11, 25, 20, 0, 0, 0, time.UTC)) // = 11-26 04:00 本地
	if len(k) != 1 || k[0] != "2026-11-26" {
		t.Fatalf("UTC 起点按本地日期=%s, want [2026-11-26]", dateKeysOf(k))
	}
}

// TestStatsSeries_IncludeWindowStartDay 端到端（SQLite）：各统计序列包含窗口起点所在日，
// 各行之和 = 窗口内行数；窗口外的行不出现
func TestStatsSeries_IncludeWindowStartDay(t *testing.T) {
	cleanup := initTestEnv(t)
	defer cleanup()

	const table = "TAgentHttpTransactionDataItem_00"
	now := time.Now()
	// 窗口起点（近 5 天）之后 1 秒的记录：落在起点当天（部分日）—— 旧实现会丢
	justInside := now.AddDate(0, 0, -5).Add(time.Second)
	// 窗口外：6 天前
	outside := now.AddDate(0, 0, -6)
	rows := []*TAgentHttpTransactionDataItem{
		{UserName: "s", ModelName: "m", CreatedAt: justInside, TokensInputSize: 1, TokensOutputSize: 2, TokensAllSize: 3},
		{UserName: "s", ModelName: "m", CreatedAt: now, TokensInputSize: 1, TokensOutputSize: 2, TokensAllSize: 3},
		{UserName: "s", ModelName: "m", CreatedAt: outside, TokensInputSize: 100, TokensOutputSize: 100, TokensAllSize: 200},
	}
	if err := database.DB.Table(table).Create(rows).Error; err != nil {
		t.Fatalf("insert: %v", err)
	}

	const span = 5
	sub := testCfg.DBMysqlSubTableNumber
	startKey := now.AddDate(0, 0, -span).Format("2006-01-02")
	insideKey := justInside.Format("2006-01-02") // 恒等于 startKey（仅当天最后 1 秒内运行时例外）

	// GetDailyStatsAll / GetTokensRangeStatsAll：天桶 6 个，首键 = 起点所在日
	daily, err := GetDailyStatsAll(sub, span)
	if err != nil {
		t.Fatalf("GetDailyStatsAll: %v", err)
	}
	if len(daily) != span+1 {
		t.Fatalf("GetDailyStatsAll(近 %d 天) 行数=%d, want %d", span, len(daily), span+1)
	}
	if daily[0].Date != startKey {
		t.Fatalf("首行日期=%s, want 起点所在日 %s", daily[0].Date, startKey)
	}
	var dailySum int64
	for _, d := range daily {
		dailySum += d.Count
		if d.Date == outside.Format("2006-01-02") && d.Count != 0 {
			t.Fatalf("窗口外的行出现在序列中: %+v", d)
		}
	}
	if dailySum != 2 {
		t.Fatalf("趋势各行之和=%d, want 2（窗口内 2 行）", dailySum)
	}
	if insideKey == startKey && daily[0].Count != 1 {
		t.Fatalf("起点所在日 count=%d, want 1（旧实现整日丢失）", daily[0].Count)
	}

	tokens, err := GetTokensRangeStatsAll(sub, span)
	if err != nil {
		t.Fatalf("GetTokensRangeStatsAll: %v", err)
	}
	if len(tokens) != span+1 || tokens[0].Date != startKey {
		t.Fatalf("GetTokensRangeStatsAll 行数=%d 首行=%s, want %d 行 / %s", len(tokens), tokens[0].Date, span+1, startKey)
	}
	var tokCount int64
	var tokSum uint64
	for _, x := range tokens {
		tokCount += x.Count
		tokSum += x.TokensTotal
	}
	if tokCount != 2 || tokSum != 6 {
		t.Fatalf("Tokens 概览 count=%d tokens=%d, want 2/6", tokCount, tokSum)
	}

	// GetTimeRangeStatsAll：9 天 → 天桶 10 个，各行之和 = 窗口内行数
	daySeries, err := GetTimeRangeStatsAll(sub, 9)
	if err != nil {
		t.Fatalf("GetTimeRangeStatsAll(9): %v", err)
	}
	if len(daySeries) != 10 {
		t.Fatalf("近 9 天时间分布行数=%d, want 10", len(daySeries))
	}
	if s := sumCounts(daySeries); s != 3 {
		t.Fatalf("近 9 天时间分布之和=%d, want 3（6 天前那行也在 9 天窗口内）", s)
	}
	// 5 天 → 小时桶：起点当天的小时记录必须被统计
	hourSeries, err := GetTimeRangeStatsAll(sub, span)
	if err != nil {
		t.Fatalf("GetTimeRangeStatsAll(5): %v", err)
	}
	if s := sumCounts(hourSeries); s != 2 {
		t.Fatalf("近 5 天小时分布之和=%d, want 2", s)
	}
}

func sumCounts(rows []TimeRangeStat) int64 {
	var s int64
	for _, r := range rows {
		s += r.Count
	}
	return s
}

// TestStatsSeries_ScopedVariantsStartAtCutoffDate 单用户单模型口径（缓存路径）同样从起点所在日补槽
func TestStatsSeries_ScopedVariantsStartAtCutoffDate(t *testing.T) {
	cleanup := initTestEnv(t)
	defer cleanup()
	// 统计缓存按 (函数, user, model, 分表数, span) 建 key，换一组专属名字避免与其它用例串味
	const user, model = "span_start_user", "span_start_model"
	table := GetAgentHttpTableName(user, model, testCfg.DBMysqlSubTableNumber)
	now := time.Now()
	justInside := now.AddDate(0, 0, -9).Add(time.Second) // 近 9 天窗口起点当天
	rows := []*TAgentHttpTransactionDataItem{
		{UserName: user, ModelName: model, CreatedAt: justInside, TokensInputSize: 1, TokensOutputSize: 1, TokensAllSize: 2, ElapsedMs: 10},
		{UserName: user, ModelName: model, CreatedAt: now, TokensInputSize: 1, TokensOutputSize: 1, TokensAllSize: 2, ElapsedMs: 20},
	}
	if err := database.DB.Table(table).Create(rows).Error; err != nil {
		t.Fatalf("insert: %v", err)
	}

	// 近 9 天（>7 天 → 天粒度）：10 槽，起点当天有 1 条
	tr, err := GetTimeRangeStats(user, model, testCfg.DBMysqlSubTableNumber, 9)
	if err != nil {
		t.Fatalf("GetTimeRangeStats: %v", err)
	}
	if len(tr) != 10 {
		t.Fatalf("GetTimeRangeStats(9) 行数=%d, want 10", len(tr))
	}
	if s := sumCounts(tr); s != 2 {
		t.Fatalf("GetTimeRangeStats 各行之和=%d, want 2", s)
	}

	tk, err := GetTokensRangeStats(user, model, testCfg.DBMysqlSubTableNumber, 9)
	if err != nil {
		t.Fatalf("GetTokensRangeStats: %v", err)
	}
	if len(tk) != 10 || tk[0].Date != justInside.Format("2006-01-02") {
		t.Fatalf("GetTokensRangeStats 行数=%d 首行=%s, want 10 行 / %s", len(tk), tk[0].Date, justInside.Format("2006-01-02"))
	}
	var n int64
	for _, x := range tk {
		n += x.Count
	}
	if n != 2 {
		t.Fatalf("GetTokensRangeStats 各行之和=%d, want 2", n)
	}
}
