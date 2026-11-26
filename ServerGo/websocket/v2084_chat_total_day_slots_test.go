// 20261126 阶段DI: /ChatAnalysisTotalWS 聚合器「时间分布小时桶键」与「按天序列补槽起点」回归测试
//
// 背景（生产实测 2026-11-26，管理端「近 5 天」）：KPI 59800 次调用，而
//   - 时间分布各桶之和只有 1011：行的小时桶键用 CreatedAt.Format("2006-01-02 15:04") 直接格式化，
//     带真实分钟（"11-25 10:13"），与补槽的整点键对不上，只有恰好落在整分的记录被统计
//   - 趋势 / Token 表各行之和只有 59625：按天序列固定「今天向前 N 天」补槽，窗口起点所在日
//     （部分日）的数据计入总数却不进序列；「近 1 天」更严重（14017 vs 4597）
//
// 保留期收紧到 8 天后 10 个档位里 8 个是小时粒度，两处缺陷暴露面骤增。
package websocket

import (
	"testing"
	"time"

	modelsdb "github.com/lishimeng/LsmTokensServer/models"
)

func sumTimeStats(rows []modelsdb.TimeRangeStat) int64 {
	var s int64
	for _, r := range rows {
		s += r.Count
	}
	return s
}

func sumTrend(rows []modelsdb.DailyStat) int64 {
	var s int64
	for _, r := range rows {
		s += r.Count
	}
	return s
}

// TestChatStatsAggregator_TimeStatsHourBucketTruncatesMinutes 带分钟/秒的记录必须落进所在整点桶
func TestChatStatsAggregator_TimeStatsHourBucketTruncatesMinutes(t *testing.T) {
	agg := newChatStatsAggregator(-3) // 最近 3 小时 → 小时桶
	now := time.Now()
	base := now.Add(-2 * time.Hour).Truncate(time.Hour)
	rows := []streamScanRow{
		{ID: 1, CreatedAt: base.Add(13*time.Minute + 7*time.Second), DstModelName: "m"},
		{ID: 2, CreatedAt: base.Add(47 * time.Minute), DstModelName: "m"},
		{ID: 3, CreatedAt: now.Add(-1 * time.Hour).Truncate(time.Hour).Add(29*time.Minute + 59*time.Second), DstModelName: "m"},
		{ID: 4, CreatedAt: now.Truncate(time.Hour), DstModelName: "m"}, // 恰好整分（旧实现下唯一能被统计的形态）
	}
	for i := range rows {
		agg.addRow(&rows[i])
	}

	ts := agg.snapshotTimeStats()
	if got := sumTimeStats(ts); got != int64(len(rows)) {
		t.Errorf("时间分布各桶之和=%d, want %d（带分钟的记录必须落进所在整点桶；旧实现只有整分记录被统计）", got, len(rows))
	}
	// 落位检查：13 分与 47 分的两条都在同一个整点桶
	key := base.Format("2006-01-02 15:04")
	var inBucket int64
	for _, r := range ts {
		if r.Date == key {
			inBucket = r.Count
		}
	}
	if inBucket != 2 {
		t.Errorf("桶 %s count=%d, want 2（10:13 与 10:47 同属一个整点桶）", key, inBucket)
	}
	// 键必须是整点（分钟位为 00）
	for _, r := range ts {
		if len(r.Date) == 16 && r.Date[14:] != "00" {
			t.Errorf("小时桶键 %q 不是整点", r.Date)
		}
	}
}

// TestChatStatsAggregator_DaySeriesStartsAtCutoffDate 天粒度序列从窗口起点所在日开始，
// 各行之和 = 总数（起点所在日的数据不再丢失）
func TestChatStatsAggregator_DaySeriesStartsAtCutoffDate(t *testing.T) {
	agg := newChatStatsAggregator(9) // 近 9 天 → 天桶
	cutoff, ok := modelsdb.SpanCutoffTime(9)
	if !ok {
		t.Fatalf("SpanCutoffTime(9) 应需要时间过滤")
	}
	agg.cutoff = cutoff

	// 窗口起点当天（部分日）的 3 条：紧贴 cutoff 之后 1 秒，必然落在窗口内
	const partialDayRows = 3
	firstKey := cutoff.Format("2006-01-02")
	for i := 0; i < partialDayRows; i++ {
		r := streamScanRow{ID: uint64(i + 1), CreatedAt: cutoff.Add(time.Second), DstModelName: "m"}
		agg.addRow(&r)
	}
	// 今天的 2 条
	const todayRows = 2
	for i := 0; i < todayRows; i++ {
		r := streamScanRow{ID: uint64(100 + i), CreatedAt: time.Now(), DstModelName: "m"}
		agg.addRow(&r)
	}

	trend := agg.snapshotTrend()
	// 起点 1 秒后仍在起点当天（仅当天最后 1 秒内运行时例外）
	if cutoff.Add(time.Second).Format("2006-01-02") == firstKey {
		if len(trend) == 0 || trend[0].Date != firstKey {
			t.Fatalf("趋势首行应为窗口起点所在日 %s, got %+v", firstKey, trend)
		}
		if trend[0].Count != partialDayRows {
			t.Errorf("起点所在日 count=%d, want %d（旧实现整日丢失）", trend[0].Count, partialDayRows)
		}
		if len(trend) != 10 {
			t.Errorf("趋势行数=%d, want 10（窗口起点所在日 + 9 天）", len(trend))
		}
	}
	if got := sumTrend(trend); got != partialDayRows+todayRows {
		t.Errorf("趋势各行之和=%d, want %d（= 窗口内总数）", got, partialDayRows+todayRows)
	}
	// 与 KPI 一致
	if calls := agg.snapshotKPI("")["total_calls"].(int64); calls != partialDayRows+todayRows {
		t.Errorf("total_calls=%d, want %d", calls, partialDayRows+todayRows)
	}
	// tokens_summary 与 trend 同槽位、同计数
	tok := agg.snapshotTokensSummary()
	buckets, _ := tok["buckets"].([]modelsdb.TokensRangeStat)
	if len(buckets) != len(trend) {
		t.Fatalf("tokens_summary 桶数=%d 与 trend=%d 不一致", len(buckets), len(trend))
	}
	if tok["total_count"].(int64) != sumTimeStats2(buckets) {
		t.Errorf("tokens_summary total_count=%v != 各桶之和 %d", tok["total_count"], sumTimeStats2(buckets))
	}
}

func sumTimeStats2(rows []modelsdb.TokensRangeStat) int64 {
	var s int64
	for _, r := range rows {
		s += r.Count
	}
	return s
}

// TestChatStatsAggregator_HourWindowCrossingMidnight 小时窗口跨零点：序列 2 槽，昨天部分不丢
func TestChatStatsAggregator_HourWindowCrossingMidnight(t *testing.T) {
	// 纯函数：09:00 查「近 12 小时」→ 窗口从昨天 21:00 起 → 覆盖 2 个自然日
	at9 := time.Date(2026, 11, 26, 9, 0, 0, 0, time.Local)
	keys, ok := modelsdb.SpanDayKeys(at9, -12)
	if !ok || len(keys) != 2 || keys[0] != "2026-11-25" || keys[1] != "2026-11-26" {
		t.Fatalf("SpanDayKeys(09:00, -12)=%v ok=%v, want [2026-11-25 2026-11-26]", keys, ok)
	}
	// 15:00 查「近 12 小时」→ 窗口从今天 03:00 起 → 只有今天
	at15 := time.Date(2026, 11, 26, 15, 0, 0, 0, time.Local)
	if keys, _ := modelsdb.SpanDayKeys(at15, -12); len(keys) != 1 || keys[0] != "2026-11-26" {
		t.Fatalf("SpanDayKeys(15:00, -12)=%v, want [2026-11-26]", keys)
	}

	// 聚合器：扫描起点在昨天 21:00（模拟跨零点的 12 小时窗口），昨天的 2 条必须出现在趋势里
	yesterday21 := time.Now().AddDate(0, 0, -1)
	yesterday21 = time.Date(yesterday21.Year(), yesterday21.Month(), yesterday21.Day(), 21, 0, 0, 0, time.Local)
	agg := newChatStatsAggregator(-12)
	agg.cutoff = yesterday21
	for i := 0; i < 2; i++ {
		r := streamScanRow{ID: uint64(i + 1), CreatedAt: yesterday21.Add(30 * time.Minute), DstModelName: "m"}
		agg.addRow(&r)
	}
	trend := agg.snapshotTrend()
	if len(trend) < 2 {
		t.Fatalf("跨零点窗口趋势行数=%d, want >= 2（昨天 + 今天）", len(trend))
	}
	if trend[0].Date != yesterday21.Format("2006-01-02") || trend[0].Count != 2 {
		t.Errorf("趋势首行=%+v, want 昨天 %s count=2（旧实现只有今天 1 行，昨天数据丢失）", trend[0], yesterday21.Format("2006-01-02"))
	}
}

// TestChatStatsAggregator_UnlimitedSpanKeepsLegacyWindow span=0（无限制）沿用最近 30 天的历史窗口
func TestChatStatsAggregator_UnlimitedSpanKeepsLegacyWindow(t *testing.T) {
	agg := newChatStatsAggregator(0)
	trend := agg.snapshotTrend()
	if len(trend) != 30 {
		t.Errorf("span=0 趋势行数=%d, want 30（历史缺省窗口不变）", len(trend))
	}
	if last := trend[len(trend)-1].Date; last != time.Now().Format("2006-01-02") {
		t.Errorf("span=0 末行=%s, want 今天", last)
	}
}
