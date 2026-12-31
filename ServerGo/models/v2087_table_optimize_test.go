package models

// 阶段DL: 交易分表碎片回收（自动表重建）策略与执行器单元测试
//
// 守护：
//  1. 表名严格白名单与在线重建 SQL 生成（防 SQL 注入 / 误重建非分表）
//  2. 专用 DSN 绝不包含 readTimeout/writeTimeout（否则 30s 必断长 DDL）
//  3. 时间窗（普通 / 跨零点 / 全天）与双阈值 / 冷却 / 磁盘预算决策纯函数
//  4. 候选排序与每轮预算
//  5. 报告表 SQLite 落盘与冷却时间查询
//  6. 执行器带 fake runner 的成功 / 失败 / 磁盘预检拦截路径与全局单并发闸

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lishimeng/LsmTokensServer/config"
	"github.com/lishimeng/LsmTokensServer/database"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormLogger "gorm.io/gorm/logger"
)

func setupOptimizeSQLite(t *testing.T) func() {
	t.Helper()
	origDB := database.DB
	origProvider := optimizeDiskFreeProvider

	dbName := "v2087_opt_" + strings.NewReplacer("/", "_", " ", "_").Replace(t.Name())
	sdb, err := gorm.Open(sqlite.Open("file:"+dbName+"?mode=memory&cache=shared"), &gorm.Config{
		Logger: gormLogger.Default.LogMode(gormLogger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if raw, e := sdb.DB(); e == nil && raw != nil {
		raw.SetMaxOpenConns(1)
	}
	database.DB = sdb
	if err := InitTransactionOptimizeReportTable(); err != nil {
		t.Fatalf("init optimize report table: %v", err)
	}
	optimizeDiskFreeProvider = func() int64 { return 500 << 30 } // 默认 500GB 充足磁盘

	return func() {
		optimizeDiskFreeProvider = origProvider
		if raw, e := sdb.DB(); e == nil && raw != nil {
			raw.Close()
		}
		database.DB = origDB
	}
}

func TestShardTableNameWhitelistAndSQL(t *testing.T) {
	valid := []string{
		"TAgentHttpTransactionDataItem_00",
		"TAgentHttpTransactionDataItem_07",
	}
	for _, n := range valid {
		if !isValidShardTableName(n, 8) {
			t.Errorf("合法分表名被拒绝: %s", n)
		}
		sqlStr, err := buildTableRebuildSQL(n, 8)
		if err != nil {
			t.Fatalf("buildTableRebuildSQL(%s): %v", n, err)
		}
		want := fmt.Sprintf("ALTER TABLE `%s` ENGINE=InnoDB, ALGORITHM=INPLACE, LOCK=NONE", n)
		if sqlStr != want {
			t.Errorf("SQL=%q, want %q", sqlStr, want)
		}
	}
	invalid := []string{
		"",
		"TAgentHttpTransactionDataItem_08",
		"TAgentHttpTransactionDataItem_99",
		"TAgentHttpTransactionDataItem_0",
		"TAgentHttpTransactionDataItem_00_backup",
		"TAgentHttpTransactionDataItem_0`",
		"TAgentHttpTransactionDataItem_00; DROP TABLE TUserInfo--",
		"TUserInfo",
		"`TAgentHttpTransactionDataItem_00`",
		"TAgentHttpTransactionDataItem_+1",
	}
	for _, n := range invalid {
		if isValidShardTableName(n, 8) {
			t.Errorf("非法表名被白名单放行: %q", n)
		}
		if _, err := buildTableRebuildSQL(n, 8); err == nil {
			t.Errorf("buildTableRebuildSQL 应拒绝: %q", n)
		}
	}
}

func TestBuildOptimizeDSN_NoReadTimeout(t *testing.T) {
	dsn := buildOptimizeDSN(config.DBMysqlConfig{
		User: "u", Pwd: "p@ss+word=1", Url: "127.0.0.1:3306", DataBase: "lsmDB",
	})
	if strings.Contains(dsn, "readTimeout") || strings.Contains(dsn, "writeTimeout") {
		t.Errorf("重建 DSN 不能包含 readTimeout/writeTimeout: %s", dsn)
	}
	if !strings.Contains(dsn, "timeout=10s") || !strings.Contains(dsn, "parseTime=True") {
		t.Errorf("DSN 缺少必要参数: %s", dsn)
	}
	// sql.Open 在 go-sql-driver 中会执行 DSN 解析（不建立网络连接），可验证特殊字符密码不破坏 DSN 格式
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatalf("专用 DSN 无法被 mysql 驱动解析: %v", err)
	}
	_ = db.Close()
}

func TestOptimizeWindowContains(t *testing.T) {
	cases := []struct {
		h, s, e int
		want    bool
	}{
		{2, 2, 7, true}, {6, 2, 7, true}, {7, 2, 7, false}, {1, 2, 7, false}, {12, 2, 7, false},
		{23, 22, 5, true}, {0, 22, 5, true}, {4, 22, 5, true}, {5, 22, 5, false}, {21, 22, 5, false},
		{15, 0, 0, true}, {0, 0, 0, true},
		{0, 0, 7, true}, {6, 0, 7, true}, {7, 0, 7, false},
	}
	for _, c := range cases {
		if got := optimizeWindowContains(c.h, c.s, c.e); got != c.want {
			t.Errorf("optimizeWindowContains(%d,%d,%d)=%v, want %v", c.h, c.s, c.e, got, c.want)
		}
	}
}

func defaultOptimizeTestPolicy() tableOptimizePolicy {
	cfg := config.DefaultConfig()
	cfg.TransactionOptimizeEnabled = true
	return buildTableOptimizePolicy(cfg)
}

func TestEvaluateTableRebuildThresholdsCooldownAndDisk(t *testing.T) {
	pol := defaultOptimizeTestPolicy() // minFree=4GB, ratio=30%, cooldown=72h
	now := time.Date(2026, 12, 31, 3, 30, 0, 0, time.Local)
	metric := shardStorageMetric{TableName: "TAgentHttpTransactionDataItem_00", Index: 0, Exists: true,
		LiveBytes: 4 << 30, FreeBytes: 20 << 30} // 20/(24)=83% 空洞
	diskOK := int64(500) << 30

	if ok, why := evaluateTableRebuild(metric, pol, now, time.Time{}, time.Time{}, diskOK, false); !ok {
		t.Fatalf("标准达标表被拒绝: %s", why)
	}

	// 空洞绝对值不足（但占比很高）
	small := metric
	small.FreeBytes = 2 << 30 // < 4GB
	if ok, _ := evaluateTableRebuild(small, pol, now, time.Time{}, time.Time{}, diskOK, false); ok {
		t.Errorf("空洞 2GB 低于 4GB 阈值不应通过")
	}

	// 占比不足（空洞大但有效数据也大）
	lowRatio := metric
	lowRatio.LiveBytes = 100 << 30
	lowRatio.FreeBytes = 10 << 30 // 10/110 ≈ 9% < 30%
	if ok, _ := evaluateTableRebuild(lowRatio, pol, now, time.Time{}, time.Time{}, diskOK, false); ok {
		t.Errorf("空洞占比不足不应通过")
	}

	// 成功冷却期（72h 内）
	if ok, why := evaluateTableRebuild(metric, pol, now, now.Add(-24*time.Hour), time.Time{}, diskOK, false); ok {
		t.Errorf("成功冷却期内不应自动重建: %s", why)
	}
	// 冷却期过后
	if ok, _ := evaluateTableRebuild(metric, pol, now, now.Add(-80*time.Hour), now.Add(-80*time.Hour), diskOK, false); !ok {
		t.Errorf("冷却期外应可重建")
	}
	// bypassCooldown=true 忽略冷却
	if ok, _ := evaluateTableRebuild(metric, pol, now, now.Add(-1*time.Hour), now.Add(-1*time.Hour), diskOK, true); !ok {
		t.Errorf("bypassCooldown=true 应忽略冷却")
	}

	// 失败冷却（6h 内重试拒绝，7h 后允许）
	failedAt := now.Add(-2 * time.Hour)
	if ok, _ := evaluateTableRebuild(metric, pol, now, time.Time{}, failedAt, diskOK, false); ok {
		t.Errorf("失败冷却 6h 内不应重试")
	}
	if ok, _ := evaluateTableRebuild(metric, pol, now, time.Time{}, now.Add(-7*time.Hour), diskOK, false); !ok {
		t.Errorf("失败 7h 后应允许重试")
	}

	// 磁盘未知 / 不足 → fail-closed 拒绝
	if ok, _ := evaluateTableRebuild(metric, pol, now, time.Time{}, time.Time{}, -1, false); ok {
		t.Errorf("磁盘剩余未知时必须 fail-closed 拒绝")
	}
	if ok, _ := evaluateTableRebuild(metric, pol, now, time.Time{}, time.Time{}, 10<<30, false); ok {
		t.Errorf("磁盘剩余 10GB 不足时应拒绝")
	}

	// 表不存在 / 开关关闭
	nonExist := metric
	nonExist.Exists = false
	if ok, _ := evaluateTableRebuild(nonExist, pol, now, time.Time{}, time.Time{}, diskOK, false); ok {
		t.Errorf("不存在的表不应重建")
	}
	polOff := pol
	polOff.enabled = false
	if ok, _ := evaluateTableRebuild(metric, polOff, now, time.Time{}, time.Time{}, diskOK, false); ok {
		t.Errorf("enabled=false 时不得自动重建")
	}
}

func TestEstimateAndReclaimMath(t *testing.T) {
	// 1GB 有效 → max(1.2G, 1G+64M) = 1.2G
	if got := estimateRebuildTempBytes(1 << 30); got != (int64(1)<<30)*12/10 {
		t.Errorf("estimateRebuildTempBytes(1GB)=%d", got)
	}
	// 0 有效 → 64MB
	if got := estimateRebuildTempBytes(0); got != optimizeMinFreeReserveMargin {
		t.Errorf("estimateRebuildTempBytes(0)=%d, want %d", got, optimizeMinFreeReserveMargin)
	}
	// 回收计算：20GB 文件（4GB 有效 + 16GB 空洞）→ 5GB（4.5GB 有效 + 0.5GB 空洞）= 回收 15GB
	if got := computeReclaimedBytes(4<<30, 16<<30, 9<<29, 1<<29); got != 15<<30 {
		t.Errorf("computeReclaimedBytes=%d, want %d", got, int64(15)<<30)
	}
	// 重建后变大（并发写入）→ 不允许负回收
	if got := computeReclaimedBytes(10<<30, 5<<30, 20<<30, 1<<30); got != 0 {
		t.Errorf("并发增长时回收量应钳制为 0，got %d", got)
	}
}

func TestPlanAutoTableRebuildsOrderingAndBudget(t *testing.T) {
	pol := defaultOptimizeTestPolicy()
	pol.maxPerRun = 2
	now := time.Now()
	metrics := []shardStorageMetric{
		{TableName: "TAgentHttpTransactionDataItem_00", Index: 0, Exists: true, LiveBytes: 4 << 30, FreeBytes: 10 << 30},
		{TableName: "TAgentHttpTransactionDataItem_01", Index: 1, Exists: true, LiveBytes: 4 << 30, FreeBytes: 40 << 30},
		{TableName: "TAgentHttpTransactionDataItem_02", Index: 2, Exists: true, LiveBytes: 4 << 30, FreeBytes: 20 << 30},
		{TableName: "TAgentHttpTransactionDataItem_03", Index: 3, Exists: false}, // 不存在
	}
	diskOK := int64(500) << 30
	sel, reasons := planAutoTableRebuilds(metrics, pol, now, nil, nil, diskOK, false)
	if len(sel) != 2 || sel[0].TableName != "TAgentHttpTransactionDataItem_01" || sel[1].TableName != "TAgentHttpTransactionDataItem_02" {
		t.Fatalf("应选空洞最大的 _01 和 _02，got %+v", sel)
	}
	if reasons["TAgentHttpTransactionDataItem_00"] == "" || reasons["TAgentHttpTransactionDataItem_03"] == "" {
		t.Errorf("未选中的分表应给出原因: %+v", reasons)
	}
}

func TestExecuteOneTableOptimizeWithFakeRunner(t *testing.T) {
	defer setupOptimizeSQLite(t)()

	cfg := config.DefaultConfig()
	cfg.TransactionOptimizeEnabled = true
	cfg.DBMysqlSubTableNumber = 8

	// 1. 成功路径：fake runner 被调用 1 次，报告 status=success 落库
	var called int32
	var gotSQL string
	runnerOK := func(ctx context.Context, dbCfg *config.DBMysqlConfig, s string) error {
		atomic.AddInt32(&called, 1)
		gotSQL = s
		return nil
	}
	m := shardStorageMetric{TableName: "TAgentHttpTransactionDataItem_00", Index: 0, Exists: true,
		LiveBytes: 10 << 30, FreeBytes: 30 << 30}
	rep := executeOneTableOptimize(context.Background(), cfg, m, "manual", runnerOK)
	saveOptimizeReport(&rep)
	if rep.Status != "success" || atomic.LoadInt32(&called) != 1 {
		t.Fatalf("成功路径异常: status=%s called=%d err=%s", rep.Status, called, rep.ErrorMsg)
	}
	if gotSQL != "ALTER TABLE `TAgentHttpTransactionDataItem_00` ENGINE=InnoDB, ALGORITHM=INPLACE, LOCK=NONE" {
		t.Errorf("runner 收到 SQL 不符预期: %s", gotSQL)
	}

	// 2. runner 失败 → status=failed 且写错误信息
	atomic.StoreInt32(&called, 0)
	runnerFail := func(ctx context.Context, dbCfg *config.DBMysqlConfig, s string) error {
		atomic.AddInt32(&called, 1)
		return errors.New("mock metadata lock timeout")
	}
	m.TableName = "TAgentHttpTransactionDataItem_01"
	m.Index = 1
	repFail := executeOneTableOptimize(context.Background(), cfg, m, "auto", runnerFail)
	saveOptimizeReport(&repFail)
	if repFail.Status != "failed" || !strings.Contains(repFail.ErrorMsg, "mock metadata lock timeout") || atomic.LoadInt32(&called) != 1 {
		t.Fatalf("失败路径异常: %+v", repFail)
	}

	// 3. 磁盘不足 → 绝不调用 runner
	atomic.StoreInt32(&called, 0)
	optimizeDiskFreeProvider = func() int64 { return 5 << 30 } // 仅 5GB 可用
	m.TableName = "TAgentHttpTransactionDataItem_02"
	m.Index = 2
	repDisk := executeOneTableOptimize(context.Background(), cfg, m, "manual", runnerOK)
	saveOptimizeReport(&repDisk)
	if repDisk.Status != "failed" || atomic.LoadInt32(&called) != 0 || !strings.Contains(repDisk.ErrorMsg, "磁盘预检未通过") {
		t.Fatalf("磁盘预检应拦截执行: %+v called=%d", repDisk, atomic.LoadInt32(&called))
	}
	optimizeDiskFreeProvider = func() int64 { return 500 << 30 }

	// 4. 非法表名 → 绝不调用 runner
	atomic.StoreInt32(&called, 0)
	m.TableName = "TUserInfo"
	repBad := executeOneTableOptimize(context.Background(), cfg, m, "manual", runnerOK)
	if repBad.Status != "failed" || atomic.LoadInt32(&called) != 0 {
		t.Errorf("非法表名不应进入 runner")
	}

	// 校验数据库已落盘 3 条报告（成功 1 + 失败 2）
	reports, total, err := QueryOptimizeReports(1, 10)
	if err != nil || total != 3 || len(reports) != 3 {
		t.Fatalf("QueryOptimizeReports total=%d len=%d err=%v", total, len(reports), err)
	}
	// 最新一条应是最后写入的失败记录（id 倒序）
	if reports[0].TableName != "TAgentHttpTransactionDataItem_02" {
		t.Errorf("分页应按 id 倒序，got %s", reports[0].TableName)
	}

	// 5. 冷却时间查询
	lastSuccess, lastAttempt := loadOptimizeCooldownTimes()
	if lastAttempt["TAgentHttpTransactionDataItem_00"].IsZero() || lastSuccess["TAgentHttpTransactionDataItem_00"].IsZero() {
		t.Errorf("成功记录应进入 lastSuccess / lastAttempt: %+v", lastSuccess)
	}
	if _, ok := lastSuccess["TAgentHttpTransactionDataItem_01"]; ok {
		t.Errorf("失败记录不应进入 lastSuccess")
	}
	if lastAttempt["TAgentHttpTransactionDataItem_01"].IsZero() {
		t.Errorf("失败记录应进入 lastAttempt")
	}
}

func TestExecuteOneTableOptimizeTimeoutCancelsRunner(t *testing.T) {
	defer setupOptimizeSQLite(t)()
	cfg := config.DefaultConfig()
	cfg.TransactionOptimizeEnabled = true
	cfg.TransactionOptimizeTimeoutMinutes = 5 // 超时上限 5 分钟（用 ctx 主动取消模拟快速超时）

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // 已取消 ctx

	called := false
	runner := func(ctx context.Context, dbCfg *config.DBMysqlConfig, s string) error {
		called = true
		return ctx.Err()
	}
	m := shardStorageMetric{TableName: "TAgentHttpTransactionDataItem_03", Index: 3, Exists: true, LiveBytes: 1 << 30}
	rep := executeOneTableOptimize(ctx, cfg, m, "auto", runner)
	if !called || rep.Status != "failed" || !strings.Contains(rep.ErrorMsg, "中止") {
		t.Errorf("ctx 取消应导致中止失败报告: called=%v rep=%+v", called, rep)
	}
}

func TestOptimizeSingleFlightAndPanicRecovery(t *testing.T) {
	// 清理测试前状态
	endOptimizeRun("", "", nil)

	if !tryBeginOptimizeRun("manual") {
		t.Fatalf("首次获取全局重建锁应成功")
	}
	if tryBeginOptimizeRun("auto") {
		t.Fatalf("已有任务运行时第二次获取必须失败")
	}
	endOptimizeRun("done", "", nil)
	if !tryBeginOptimizeRun("auto") {
		t.Fatalf("释放后应可再次获取")
	}
	endOptimizeRun("done", "", nil)

	// 并发竞争：100 个 goroutine 同时尝试获取，只有一个成功
	var successCount int32
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if tryBeginOptimizeRun("auto") {
				atomic.AddInt32(&successCount, 1)
			}
		}()
	}
	wg.Wait()
	if atomic.LoadInt32(&successCount) != 1 {
		t.Errorf("并发下成功获取锁的数量应为 1，got %d", successCount)
	}
	endOptimizeRun("", "", nil)

	// panic 兜底复位：runOptimizeJob 内 panic 后 running 必须为 false
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		if !tryBeginOptimizeRun("manual") {
			return
		}
		runOptimizeJob(context.Background(), "manual", func(ctx context.Context) (string, string, map[string]string) {
			panic("simulated panic in rebuild")
		})
	}()
	<-doneCh
	if optimizeState.running {
		t.Errorf("panic 恢复后 optimizeState.running 必须为 false")
	}
}

func TestAutoOptimizeEvaluationSkipsOutsideWindowAndReleasesLock(t *testing.T) {
	// 构造一个必然不包含当前小时的单小时窗口（含跨零点情形同样成立）
	h := time.Now().Hour()
	cfg := config.DefaultConfig()
	cfg.TransactionOptimizeEnabled = true
	cfg.TransactionOptimizeWindowStartHour = (h + 1) % 24
	cfg.TransactionOptimizeWindowEndHour = (h + 2) % 24

	res := runAutoOptimizeEvaluationWithParent(context.Background(), cfg, nil)
	if res.ran {
		t.Fatalf("当前小时 %d 不在窗口 [%d,%d) 内，不应进入重建", h, cfg.TransactionOptimizeWindowStartHour, cfg.TransactionOptimizeWindowEndHour)
	}
	if !strings.Contains(res.summary, "不在低峰窗口") {
		t.Errorf("跳过原因应说明不在低峰窗口，got %q", res.summary)
	}

	// 关闭开关时同样跳过
	offCfg := config.DefaultConfig()
	offCfg.TransactionOptimizeEnabled = false
	if r2 := runAutoOptimizeEvaluationWithParent(context.Background(), offCfg, nil); r2.ran || !strings.Contains(r2.summary, "已关闭") {
		t.Errorf("关闭开关应跳过，got %+v", r2)
	}

	// 跳过评估后必须释放全局运行锁，且保留上一次真实执行摘要
	endOptimizeRun("", "", nil)
	if !tryBeginOptimizeRun("auto") {
		t.Fatalf("获取锁失败")
	}
	optimizeState.mu.Lock()
	optimizeState.lastSummary = "上次真实执行摘要"
	optimizeState.mu.Unlock()
	releaseOptimizeRun(map[string]string{"TAgentHttpTransactionDataItem_00": "未达标"})

	optimizeState.mu.Lock()
	running := optimizeState.running
	summary := optimizeState.lastSummary
	skipped := optimizeState.lastSkipped
	optimizeState.mu.Unlock()
	if running {
		t.Errorf("releaseOptimizeRun 后 running 必须为 false（否则永久阻塞后续重建）")
	}
	if summary != "上次真实执行摘要" {
		t.Errorf("跳过评估不应覆盖上次执行摘要，got %q", summary)
	}
	if skipped["TAgentHttpTransactionDataItem_00"] != "未达标" {
		t.Errorf("跳过原因未写入 lastSkipped: %+v", skipped)
	}
	if !tryBeginOptimizeRun("manual") {
		t.Errorf("释放后应可再次获取重建锁")
	}
	endOptimizeRun("done", "", nil)
}
