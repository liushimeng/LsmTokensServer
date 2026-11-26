package models

import (
	"strings"
	"testing"
	"time"

	"github.com/lishimeng/LsmTokensServer/database"
)

// 静态守护：normalizeHourlyTrendHours 的归一化语义（<=0 → 24；>720 → 720）。
func TestNormalizeHourlyTrendHours(t *testing.T) {
	cases := []struct {
		in   int
		want int
	}{
		{0, 24},
		{-1, 24},
		{1, 1},
		{24, 24},
		{168, 168},
		{169, 169},
		{720, 720},
		{721, 720},
		{99999, 720},
	}
	for _, c := range cases {
		got := normalizeHourlyTrendHours(c.in)
		if got != c.want {
			t.Errorf("normalizeHourlyTrendHours(%d) = %d, want %d", c.in, got, c.want)
		}
	}
}

// buildHourlyTrendPoints 应当产生连续零值桶序列。
//
// 20261126 阶段DI：小时桶数 = hours + 1（含窗口起点所在的部分小时），
// 保证「各桶之和 = 窗口内总数」；旧实现恰好 hours 个桶，起点小时片段丢失。
func TestBuildHourlyTrendPoints_Hour(t *testing.T) {
	now := time.Now()
	buckets := map[string]*hourlyTrendBucket{
		now.Truncate(time.Hour).Format("2006-01-02 15:04"): {count: 5, inTokens: 100, outTokens: 50, allTokens: 150},
	}
	points := buildHourlyTrendPoints(buckets, 3, "hour")
	if len(points) != 4 {
		t.Fatalf("len(points) = %d, want 4（hours+1，含窗口起点部分小时）", len(points))
	}
	// 首桶应为窗口起点所在小时（旧实现缺失该桶），此处数据落在当前小时 → 首桶为零值
	if points[0].Date != now.Add(-3*time.Hour).Truncate(time.Hour).Format("2006-01-02 15:04") {
		t.Errorf("points[0].Date = %s, want 窗口起点所在小时", points[0].Date)
	}
	// 末桶应为真实数据
	last := points[len(points)-1]
	if last.Count != 5 || last.TokensTotal != 150 {
		t.Errorf("last point should carry real values: %+v", last)
	}
	// 前桶应为零值
	for i := 0; i < len(points)-1; i++ {
		if points[i].Count != 0 || points[i].TokensTotal != 0 {
			t.Errorf("point[%d] should be zero: %+v", i, points[i])
		}
	}
}

// 跨度 >168h 时按天桶：24h 的数据落在「今天」桶里，其它天为零。
func TestBuildHourlyTrendPoints_Day(t *testing.T) {
	now := time.Now()
	today := now.Format("2006-01-02")
	yesterday := now.AddDate(0, 0, -1).Format("2006-01-02")
	buckets := map[string]*hourlyTrendBucket{
		today: {count: 7, allTokens: 999},
	}
	points := buildHourlyTrendPoints(buckets, 48, "day") // 2 天跨度
	if len(points) != 2 {
		t.Fatalf("len(points) = %d, want 2", len(points))
	}
	if points[0].Date != yesterday {
		t.Errorf("points[0].Date = %s, want %s", points[0].Date, yesterday)
	}
	if points[0].Count != 0 {
		t.Errorf("points[0] should be zero")
	}
	if points[1].Date != today || points[1].Count != 7 {
		t.Errorf("points[1] = %+v", points[1])
	}
}

// 30 天天桶：显式指定 "day" 粒度时 720h 应产生 30 个天桶。
// 注意：v2.0.70 起默认粒度阈值提到 720h，GetHourlyTrendAll(720) 返回小时桶；
// 本测试仅验证 buildHourlyTrendPoints 的 day 路径本身仍然正确。
func TestBuildHourlyTrendPoints_30Days(t *testing.T) {
	points := buildHourlyTrendPoints(map[string]*hourlyTrendBucket{}, 720, "day")
	if len(points) != 30 {
		t.Errorf("len(points) = %d, want 30", len(points))
	}
	for _, p := range points {
		if !strings.Contains(p.Date, "-") || strings.Contains(p.Date, " ") {
			t.Errorf("day bucket should not contain time: %s", p.Date)
		}
	}
}

// 720h 边界：hours=720 仍按小时桶（threshold=720，与上限对齐），
// hours>720 会被 normalize 截断到 720 后仍按小时桶返回。
// 天桶路径保留为防御性降级（未来上限扩大时仍可用）。
// 这两个断言在 DB == nil 时也成立（粒度判定早于 DB 访问）。
func TestHourlyTrendGranularityThreshold(t *testing.T) {
	res720, _ := GetHourlyTrendAll(8, 720)
	if res720.Granularity != "hour" {
		t.Errorf("hours=720 should be 'hour', got %s", res720.Granularity)
	}
	// 720 小时跨度 → 721 个小时桶（含窗口起点所在的部分小时；20261126 起与总数口径一致）
	if len(res720.Points) != 721 {
		t.Errorf("hours=720 should have 721 hourly points, got %d", len(res720.Points))
	}
	// 验证小时桶格式（含空格分隔的时间部分）
	if len(res720.Points) > 0 {
		first := res720.Points[0].Date
		if !strings.Contains(first, " ") {
			t.Errorf("hourly bucket should contain time: %s", first)
		}
	}
}

// DB 未初始化时 GetHourlyTrendAll 不应崩溃（返回连续零值桶 + 正确粒度）。
func TestGetHourlyTrendAll_NilDBSafe(t *testing.T) {
	if database.DB == nil {
		res, err := GetHourlyTrendAll(8, 24)
		if err != nil {
			t.Fatalf("expected nil error when DB nil, got %v", err)
		}
		if res == nil {
			t.Fatal("expected non-nil result")
		}
		if res.Granularity != "hour" || len(res.Points) != 25 {
			t.Errorf("got hour/%d, want hour/25", len(res.Points))
		}
	}
	// 当 DB 已初始化（连接到测试库）时跳过此 case（无需断言具体数据）。
}

// 用户端空 userName 应当被拒绝。
func TestGetHourlyTrendByUser_RequiresUser(t *testing.T) {
	_, err := GetHourlyTrendByUser("", []string{"m"}, 8, 24)
	if err == nil {
		t.Error("expected error for empty userName")
	}
}

// TestGetHourlyTrendAll_CoversWindowStartHour 趋势序列覆盖窗口起点所在小时（20261126 阶段DI）。
//
// 旧实现从 now−(hours−1) 小时起恰好 hours 个桶，窗口起点所在小时的片段（扫描过滤已计入
// 总数）不进图表 ⇒ 各桶之和 < 总数。现首桶 = 窗口起点所在的整点小时，和等于窗口内行数。
func TestGetHourlyTrendAll_CoversWindowStartHour(t *testing.T) {
	cleanup := initTestEnv(t)
	defer cleanup()

	const hours = 3
	now := time.Now()
	// 窗口内 3 行（含紧贴窗口起点之后的一行）；窗口外 1 行
	insertQoSFixture(t, "ht-u", "ht-m", "ht-dst", "200 OK", now.Add(-time.Duration(hours)*time.Hour).Add(time.Minute), 100, 10)
	insertQoSFixture(t, "ht-u", "ht-m", "ht-dst", "200 OK", now.Add(-time.Duration(hours/2)*time.Hour), 100, 10)
	insertQoSFixture(t, "ht-u", "ht-m", "ht-dst", "200 OK", now.Add(-time.Minute), 100, 10)
	insertQoSFixture(t, "ht-u", "ht-m", "ht-dst", "200 OK", now.Add(-time.Duration(hours)*time.Hour).Add(-time.Minute), 100, 10)

	res, err := GetHourlyTrendAll(testCfg.DBMysqlSubTableNumber, hours)
	if err != nil {
		t.Fatalf("GetHourlyTrendAll: %v", err)
	}
	if res.Granularity != "hour" {
		t.Fatalf("granularity=%s, want hour", res.Granularity)
	}
	if len(res.Points) != hours+1 {
		t.Fatalf("points=%d, want %d（hours+1，含窗口起点部分小时）", len(res.Points), hours+1)
	}
	wantFirst := now.Add(-time.Duration(hours) * time.Hour).Truncate(time.Hour).Format("2006-01-02 15:04")
	if res.Points[0].Date != wantFirst {
		t.Errorf("points[0].Date=%s, want 窗口起点所在小时 %s", res.Points[0].Date, wantFirst)
	}
	var sum int64
	for _, p := range res.Points {
		sum += p.Count
	}
	if sum != 3 {
		t.Errorf("各桶之和=%d, want 3（窗口内 3 行；窗口外 1 行不得计入）", sum)
	}
}