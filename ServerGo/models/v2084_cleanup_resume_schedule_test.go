// 20261126 阶段DI: 清理服务「partial 续跑调度 + 同日报告累加」回归测试
//
// 背景（生产实证 2026-11-25/26）：保留期收紧到 8 天后，大分表单轮 10 分钟只能删
// 3500~7000 行，而日写入 578~38376 行。旧调度只对 failed 补偿重跑、对 partial 等次日，
// 清理吞吐长期低于写入量 —— 配置 8 天、库里实际存了 14 天（25455 行过期未删）。
//
// 守护：
//  1. cleanupSchedule.plan 决策表（failed 重跑 > partial 续跑 > 每日日程）
//  2. 续跑的两个熔断：连续零进展 / 续跑轮数上限
//  3. runCleanupOnce 返回完整结果并写入调度状态（catching_up / last_run_deleted_rows）
//  4. saveCleanupReport 同一天多次运行删除量累加、状态取最后一次
//  5. 端到端：一轮 partial → 续跑 → 收敛 success，报告累计等于真实删除量
package models

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/lishimeng/LsmTokensServer/config"
	"github.com/lishimeng/LsmTokensServer/database"
)

// newRun 构造运行结果
func newRun(failed, partial int, deleted int64) cleanupRunResult {
	return cleanupRunResult{failedTables: failed, partialTables: partial, deletedRows: deleted}
}

// ============================================================================
// 1. 决策表
// ============================================================================

// TestCleanupSchedule_AllSuccess_ReturnsToDailySchedule 全部分表 success → 不再补跑
func TestCleanupSchedule_AllSuccess_ReturnsToDailySchedule(t *testing.T) {
	var s cleanupSchedule
	delay, reason, cont := s.plan(newRun(0, 0, 100))
	if cont || delay != 0 || reason != "" {
		t.Errorf("全 success 应回到每日日程, got delay=%v reason=%q cont=%v", delay, reason, cont)
	}
}

// TestCleanupSchedule_FailedRerunsUpToBudget failed 分表：60s 补偿重跑，预算 cleanupAutoRerunMaxAttempts 次
func TestCleanupSchedule_FailedRerunsUpToBudget(t *testing.T) {
	var s cleanupSchedule
	for i := 1; i <= cleanupAutoRerunMaxAttempts; i++ {
		delay, reason, cont := s.plan(newRun(1, 0, 0))
		if !cont {
			t.Fatalf("第 %d 次失败仍应补偿重跑（预算 %d 次）", i, cleanupAutoRerunMaxAttempts)
		}
		if delay != cleanupAutoRerunDelay || reason != cleanupNextReasonFailedRerun {
			t.Fatalf("第 %d 次: delay=%v reason=%q, want %v/%q", i, delay, reason, cleanupAutoRerunDelay, cleanupNextReasonFailedRerun)
		}
	}
	// 预算耗尽且无 partial：等每日日程
	if _, _, cont := s.plan(newRun(1, 0, 0)); cont {
		t.Errorf("失败重跑预算耗尽后不应继续重跑（确定性故障应交给每日日程）")
	}
}

// TestCleanupSchedule_FailedBudgetResetsAfterCleanRun 中间出现一次全 success → 失败预算重新计数
func TestCleanupSchedule_FailedBudgetResetsAfterCleanRun(t *testing.T) {
	var s cleanupSchedule
	for i := 0; i < cleanupAutoRerunMaxAttempts; i++ {
		s.plan(newRun(1, 0, 0))
	}
	if _, _, cont := s.plan(newRun(0, 0, 0)); cont {
		t.Fatalf("全 success 不应再跑")
	}
	if _, _, cont := s.plan(newRun(1, 0, 0)); !cont {
		t.Errorf("全 success 之后再次失败应重新获得重跑预算")
	}
}

// TestCleanupSchedule_PartialResumesWhileProgressing 有进展的 partial 必须一直续跑（核心修复）
func TestCleanupSchedule_PartialResumesWhileProgressing(t *testing.T) {
	var s cleanupSchedule
	// 模拟积压收敛：每轮删 5000 行，连续多轮都应续跑，直到某轮全部 success
	for i := 1; i <= 10; i++ {
		delay, reason, cont := s.plan(newRun(0, 1, 5000))
		if !cont {
			t.Fatalf("第 %d 轮 partial 且有进展（删 5000 行），必须续跑", i)
		}
		if delay != cleanupResumeDelay || reason != cleanupNextReasonPartialResume {
			t.Fatalf("第 %d 轮: delay=%v reason=%q, want %v/%q", i, delay, reason, cleanupResumeDelay, cleanupNextReasonPartialResume)
		}
	}
	if s.resumeRuns != 10 {
		t.Errorf("resumeRuns=%d, want 10", s.resumeRuns)
	}
	// 收敛后回到每日日程，且续跑计数清零
	if _, _, cont := s.plan(newRun(0, 0, 1200)); cont {
		t.Errorf("已无 partial 分表，应回到每日日程")
	}
	if s.resumeRuns != 0 || s.stalledRuns != 0 {
		t.Errorf("收敛后计数应清零, got resumeRuns=%d stalledRuns=%d", s.resumeRuns, s.stalledRuns)
	}
}

// TestCleanupSchedule_PartialStopsWhenStalled 连续零进展的 partial 必须熔断
func TestCleanupSchedule_PartialStopsWhenStalled(t *testing.T) {
	var s cleanupSchedule
	// 第 1 轮零进展：仍给一次机会
	if _, _, cont := s.plan(newRun(0, 1, 0)); !cont {
		t.Fatalf("首次零进展应仍续跑一次（%d 轮才熔断）", cleanupResumeMaxStalled)
	}
	if _, _, cont := s.plan(newRun(0, 1, 0)); cont {
		t.Errorf("连续 %d 轮零进展应停止续跑（确定性故障，交给每日日程）", cleanupResumeMaxStalled)
	}
}

// TestCleanupSchedule_StallCounterResetsOnProgress 中途有进展 → 零进展计数清零
func TestCleanupSchedule_StallCounterResetsOnProgress(t *testing.T) {
	var s cleanupSchedule
	s.plan(newRun(0, 1, 0)) // 零进展 1
	s.plan(newRun(0, 1, 30))
	if s.stalledRuns != 0 {
		t.Fatalf("有进展后 stalledRuns 应清零, got %d", s.stalledRuns)
	}
	// 清零后需重新累计 cleanupResumeMaxStalled 轮零进展才熔断
	for i := 1; i < cleanupResumeMaxStalled; i++ {
		if _, _, cont := s.plan(newRun(0, 1, 0)); !cont {
			t.Fatalf("清零后第 %d 轮零进展不应提前熔断", i)
		}
	}
	if _, _, cont := s.plan(newRun(0, 1, 0)); cont {
		t.Errorf("重新累计 %d 轮零进展后应熔断", cleanupResumeMaxStalled)
	}
}

// TestCleanupSchedule_PartialStopsAtResumeBudget 续跑轮数上限（防呆）
func TestCleanupSchedule_PartialStopsAtResumeBudget(t *testing.T) {
	var s cleanupSchedule
	for i := 0; i < cleanupResumeMaxRuns; i++ {
		if _, _, cont := s.plan(newRun(0, 1, 1)); !cont {
			t.Fatalf("第 %d 轮（上限 %d）不应提前停止", i+1, cleanupResumeMaxRuns)
		}
	}
	if _, _, cont := s.plan(newRun(0, 1, 1)); cont {
		t.Errorf("超过续跑上限 %d 轮后应回到每日日程", cleanupResumeMaxRuns)
	}
}

// TestCleanupSchedule_FailedBudgetExhaustedFallsBackToPartialResume 失败重跑耗尽 + 仍有 partial：
// 退化为按 partial 续跑（不让 failed 分表阻塞其它分表收敛）
func TestCleanupSchedule_FailedBudgetExhaustedFallsBackToPartialResume(t *testing.T) {
	var s cleanupSchedule
	for i := 0; i < cleanupAutoRerunMaxAttempts; i++ {
		s.plan(newRun(1, 1, 100))
	}
	delay, reason, cont := s.plan(newRun(1, 1, 100))
	if !cont || reason != cleanupNextReasonPartialResume || delay != cleanupResumeDelay {
		t.Errorf("失败预算耗尽且仍有 partial: delay=%v reason=%q cont=%v, want %v/%q/true",
			delay, reason, cont, cleanupResumeDelay, cleanupNextReasonPartialResume)
	}
}

// TestCleanupResumeConstants 守护续跑参数合理：
//   - 冷却 [10s, 10min]：太短磁盘没有喘息，太长积压收敛慢
//   - 续跑上限 ≥ 24（至少覆盖 4 小时删除时长），≤ 288（不超过 48 小时）
//   - 零进展熔断 [1, 5]
func TestCleanupResumeConstants(t *testing.T) {
	if cleanupResumeDelay < 10*time.Second || cleanupResumeDelay > 10*time.Minute {
		t.Errorf("cleanupResumeDelay=%v 超出 [10s,10min] 合理区间", cleanupResumeDelay)
	}
	if cleanupResumeMaxRuns < 24 || cleanupResumeMaxRuns > 288 {
		t.Errorf("cleanupResumeMaxRuns=%d 超出 [24,288] 合理区间", cleanupResumeMaxRuns)
	}
	if cleanupResumeMaxStalled < 1 || cleanupResumeMaxStalled > 5 {
		t.Errorf("cleanupResumeMaxStalled=%d 超出 [1,5] 合理区间", cleanupResumeMaxStalled)
	}
	// 续跑上限对应的每日删除时长必须远大于单轮：否则上限形同虚设
	if time.Duration(cleanupResumeMaxRuns)*cleanupScanCtxTimeout < 4*time.Hour {
		t.Errorf("续跑上限 %d × 单表时限 %v 不足 4 小时", cleanupResumeMaxRuns, cleanupScanCtxTimeout)
	}
	// 与失败重跑共用 60s 量级的间隔，保持运维心智一致
	if cleanupResumeDelay != cleanupAutoRerunDelay {
		t.Errorf("cleanupResumeDelay=%v 应与 cleanupAutoRerunDelay=%v 一致", cleanupResumeDelay, cleanupAutoRerunDelay)
	}
}

// ============================================================================
// 2. runCleanupOnce 结果 + 调度状态
// ============================================================================

// insertExpiredRows 往分表塞 n 行过期数据 + 1 行未过期数据
func insertExpiredRows(t *testing.T, tableIndex, n int) {
	t.Helper()
	rows := make([]*TAgentHttpTransactionDataItem, 0, n+1)
	for i := 0; i < n; i++ {
		rows = append(rows, makeCleanupTxn(70, 2, 3))
	}
	rows = append(rows, makeCleanupTxn(1, 2, 3))
	tableName := fmt.Sprintf("TAgentHttpTransactionDataItem_%02d", tableIndex)
	if err := database.DB.Table(tableName).Create(rows).Error; err != nil {
		t.Fatalf("insert %s: %v", tableName, err)
	}
}

// cleanupTestConfig 8 分表 / 保留 8 天的测试配置
func cleanupTestConfig() *config.LsmTokensServerConfig {
	c := config.DefaultConfig()
	c.DBMysqlSubTableNumber = 8
	c.TransactionRetentionDays = 8
	return c
}

// TestRunCleanupOnce_ResultAndState 守护返回值与调度状态：
// 返回删除行数合计，且 catching_up=false、last_run_deleted_rows 等于真实删除量。
func TestRunCleanupOnce_ResultAndState(t *testing.T) {
	restore := setupCleanupSQLite(t)
	defer restore()
	if err := InitCleanupReportTable(); err != nil {
		t.Fatalf("init report table: %v", err)
	}
	SetAppContext(context.Background())

	// 两张表各 25 行过期 + 1 行未过期，其余表为空
	const perTable = 25
	insertExpiredRows(t, 0, perTable)
	insertExpiredRows(t, 3, perTable)

	c := cleanupTestConfig()
	res := runCleanupOnce(c)
	if res.failedTables != 0 || res.partialTables != 0 {
		t.Errorf("res=%+v, want failed=0 partial=0", res)
	}
	if res.deletedRows != 2*perTable {
		t.Errorf("deletedRows=%d, want %d", res.deletedRows, 2*perTable)
	}

	snap := GetCleanupStateSnapshot()
	if snap["catching_up"] != false {
		t.Errorf("全部 success 后 catching_up 应为 false, got %v", snap["catching_up"])
	}
	if got, ok := snap["last_run_deleted_rows"].(int64); !ok || got != 2*perTable {
		t.Errorf("last_run_deleted_rows=%v(%T), want %d(int64)", snap["last_run_deleted_rows"], snap["last_run_deleted_rows"], 2*perTable)
	}

	// 同一天再跑一轮：已无过期行，删除 0，仍全 success（runDailyCleanup 兼容包装只返回 failed 数）
	if failed := runDailyCleanup(c); failed != 0 {
		t.Errorf("runDailyCleanup=%d, want 0", failed)
	}
}

// TestRunCleanupOnce_PartialSetsCatchingUp ctx 取消导致 partial → catching_up=true、零删除、不误删
func TestRunCleanupOnce_PartialSetsCatchingUp(t *testing.T) {
	restore := setupCleanupSQLite(t)
	defer restore()
	if err := InitCleanupReportTable(); err != nil {
		t.Fatalf("init report table: %v", err)
	}

	const tableIndex = 1
	insertExpiredRows(t, tableIndex, 5)
	c := cleanupTestConfig()

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	SetAppContext(canceled)
	res := runCleanupOnce(c)
	SetAppContext(context.Background())

	if res.partialTables <= 0 {
		t.Errorf("ctx 取消时应至少有分表 partial, got %+v", res)
	}
	if res.deletedRows != 0 || res.failedTables != 0 {
		t.Errorf("ctx 取消的首轮不应有删除/失败: %+v", res)
	}
	snap := GetCleanupStateSnapshot()
	if snap["catching_up"] != true {
		t.Errorf("存在 partial 分表时 catching_up 应为 true, got %v", snap["catching_up"])
	}
	// 过期行必须原样保留（等下一轮续跑），未过期行更不能动
	if got := countRowsIn(t, fmt.Sprintf("TAgentHttpTransactionDataItem_%02d", tableIndex)); got != 6 {
		t.Errorf("ctx 取消的轮次不得删除任何行: 应仍有 6 行, got %d", got)
	}
}

// TestGetCleanupStateSnapshot_SchedulerFields 快照的 next_run_* 必须反映调度器真实计划
func TestGetCleanupStateSnapshot_SchedulerFields(t *testing.T) {
	cleanupState.mu.Lock()
	origAt, origReason, origRuns := cleanupState.nextRunAt, cleanupState.nextRunReason, cleanupState.resumeRuns
	cleanupState.mu.Unlock()
	defer func() {
		cleanupState.mu.Lock()
		cleanupState.nextRunAt, cleanupState.nextRunReason, cleanupState.resumeRuns = origAt, origReason, origRuns
		cleanupState.mu.Unlock()
	}()

	at := time.Now().Add(90 * time.Second).Truncate(time.Second)
	setCleanupNextRun(at, cleanupNextReasonPartialResume, 3)

	snap := GetCleanupStateSnapshot()
	gotAt, ok := snap["next_run_at"].(time.Time)
	if !ok || !gotAt.Equal(at) {
		t.Errorf("next_run_at=%v(%T), want %v", snap["next_run_at"], snap["next_run_at"], at)
	}
	if snap["next_run_reason"] != cleanupNextReasonPartialResume {
		t.Errorf("next_run_reason=%v, want %q", snap["next_run_reason"], cleanupNextReasonPartialResume)
	}
	if snap["resume_runs"] != 3 {
		t.Errorf("resume_runs=%v, want 3", snap["resume_runs"])
	}
}

// TestGetCleanupStateSnapshot_NextRunFallback 调度器尚未排程（服务启用）时沿用每日日程（历史行为）
func TestGetCleanupStateSnapshot_NextRunFallback(t *testing.T) {
	cleanupState.mu.Lock()
	origAt, origReason, origEnabled := cleanupState.nextRunAt, cleanupState.nextRunReason, cleanupState.isEnabled
	cleanupState.nextRunAt = time.Time{}
	cleanupState.nextRunReason = ""
	cleanupState.isEnabled = true
	cleanupState.mu.Unlock()
	defer func() {
		cleanupState.mu.Lock()
		cleanupState.nextRunAt, cleanupState.nextRunReason, cleanupState.isEnabled = origAt, origReason, origEnabled
		cleanupState.mu.Unlock()
	}()

	snap := GetCleanupStateSnapshot()
	gotAt, ok := snap["next_run_at"].(time.Time)
	if !ok || gotAt.IsZero() {
		t.Fatalf("未排程时 next_run_at 应回落每日日程, got %v", snap["next_run_at"])
	}
	if snap["next_run_reason"] != cleanupNextReasonSchedule {
		t.Errorf("未排程时 next_run_reason=%v, want %q", snap["next_run_reason"], cleanupNextReasonSchedule)
	}
}

// TestGetCleanupStateSnapshot_DisabledReturnsZeroNextRun 清理已禁用（transactionRetentionDays=0）时
// next_run_at 必须是零值 —— 否则 /CleanupReport 页面会显示一个永远不会发生的「下次执行」时间
func TestGetCleanupStateSnapshot_DisabledReturnsZeroNextRun(t *testing.T) {
	cleanupState.mu.Lock()
	origAt, origReason, origEnabled, origRetention := cleanupState.nextRunAt, cleanupState.nextRunReason, cleanupState.isEnabled, cleanupState.retentionDays
	cleanupState.nextRunAt = time.Time{}
	cleanupState.nextRunReason = ""
	cleanupState.isEnabled = false
	cleanupState.retentionDays = 0
	cleanupState.mu.Unlock()
	defer func() {
		cleanupState.mu.Lock()
		cleanupState.nextRunAt, cleanupState.nextRunReason = origAt, origReason
		cleanupState.isEnabled, cleanupState.retentionDays = origEnabled, origRetention
		cleanupState.mu.Unlock()
	}()

	snap := GetCleanupStateSnapshot()
	gotAt, ok := snap["next_run_at"].(time.Time)
	if !ok || !gotAt.IsZero() {
		t.Errorf("禁用清理时 next_run_at=%v(%T), want 零值", snap["next_run_at"], snap["next_run_at"])
	}
	if snap["next_run_reason"] != "" {
		t.Errorf("禁用清理时 next_run_reason=%v, want 空串", snap["next_run_reason"])
	}
}

// ============================================================================
// 3. 同日报告累加
// ============================================================================

// mkReport 构造一行清理报告
func mkReport(day string, idx int, deleted int64, tokens uint64, dur int64, status, msg string) *TAgentHttpTransactionCleanupReport {
	return &TAgentHttpTransactionCleanupReport{
		CleanupDate: day, SubTableIndex: idx, SubTableName: fmt.Sprintf("TAgentHttpTransactionDataItem_%02d", idx),
		DeletedRows: deleted, DeletedTokensIn: tokens, DeletedTokensOut: tokens * 2, DeletedTokensAll: tokens * 3,
		DurationMs: dur, CutoffTime: time.Now(), RetentionDays: 8, Status: status, ErrorMsg: msg, CreatedAt: time.Now(),
	}
}

// TestSaveCleanupReport_AccumulatesSameDay 同一分表同一天多次运行：删除量/耗时累加，状态取最后一次
func TestSaveCleanupReport_AccumulatesSameDay(t *testing.T) {
	restore := setupCleanupSQLite(t)
	defer restore()
	if err := InitCleanupReportTable(); err != nil {
		t.Fatalf("init report table: %v", err)
	}

	const day = "2026-11-26"
	// 第 1 轮 partial → 第 2 轮 partial → 第 3 轮 success（收敛）
	for i, r := range []*TAgentHttpTransactionCleanupReport{
		mkReport(day, 1, 6000, 100, 600000, "partial", "timeout"),
		mkReport(day, 1, 6000, 100, 600000, "success", ""),
		mkReport(day, 1, 1455, 100, 120000, "success", ""),
	} {
		if err := saveCleanupReport(r); err != nil {
			t.Fatalf("save #%d: %v", i+1, err)
		}
	}

	var reports []TAgentHttpTransactionCleanupReport
	if err := database.DB.Table(CleanupReportTableName).Find(&reports).Error; err != nil {
		t.Fatalf("find: %v", err)
	}
	if len(reports) != 1 {
		t.Fatalf("同一分表同一天应只有 1 行报告, got %d", len(reports))
	}
	r := reports[0]
	// 旧实现整体覆盖时这里只会是最后一轮的 1455
	if r.DeletedRows != 13455 {
		t.Errorf("deleted_rows=%d, want 13455（6000+6000+1455）", r.DeletedRows)
	}
	if r.DurationMs != 1320000 || r.DeletedTokensAll != 900 {
		t.Errorf("duration_ms=%d tokens_all=%d, want 1320000/900", r.DurationMs, r.DeletedTokensAll)
	}
	if r.Status != "success" || r.ErrorMsg != "" {
		t.Errorf("终态应为最后一次 success, got status=%q msg=%q", r.Status, r.ErrorMsg)
	}
}

// TestSaveCleanupReport_AccumulateDoesNotTouchOtherDays 同日累加不得串到别的分表 / 别的日期
func TestSaveCleanupReport_AccumulateDoesNotTouchOtherDays(t *testing.T) {
	restore := setupCleanupSQLite(t)
	defer restore()
	if err := InitCleanupReportTable(); err != nil {
		t.Fatalf("init report table: %v", err)
	}
	for i, r := range []*TAgentHttpTransactionCleanupReport{
		mkReport("2026-11-26", 1, 10, 0, 0, "success", ""),
		mkReport("2026-11-25", 1, 100, 0, 0, "success", ""),
		mkReport("2026-11-26", 2, 1000, 0, 0, "success", ""),
		mkReport("2026-11-26", 1, 5, 0, 0, "success", ""),
	} {
		if err := saveCleanupReport(r); err != nil {
			t.Fatalf("save #%d: %v", i+1, err)
		}
	}

	var reports []TAgentHttpTransactionCleanupReport
	if err := database.DB.Table(CleanupReportTableName).Order("cleanup_date DESC, sub_table_index ASC").Find(&reports).Error; err != nil {
		t.Fatalf("find: %v", err)
	}
	if len(reports) != 3 {
		t.Fatalf("应有 3 行报告, got %d", len(reports))
	}
	want := []int64{15, 1000, 100} // 11-26 #1 累加；11-26 #2；11-25 #1
	for i, r := range reports {
		if r.DeletedRows != want[i] {
			t.Errorf("reports[%d] (%s #%d) deleted_rows=%d, want %d", i, r.CleanupDate, r.SubTableIndex, r.DeletedRows, want[i])
		}
	}
}

// TestCleanupResume_EndToEndConverges 端到端：一轮 partial（ctx 取消）→ 续跑 → 收敛 success，
// 报告累计删除量等于真实删除量，调度决策由「续跑」回到「每日日程」
func TestCleanupResume_EndToEndConverges(t *testing.T) {
	restore := setupCleanupSQLite(t)
	defer restore()
	if err := InitCleanupReportTable(); err != nil {
		t.Fatalf("init report table: %v", err)
	}

	const tableIndex = 1
	const expiredCount = 60
	insertExpiredRows(t, tableIndex, expiredCount)

	c := cleanupTestConfig()
	var sched cleanupSchedule

	// 第 1 轮：ctx 已取消 → partial、零删除
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	SetAppContext(canceled)
	res1 := runCleanupOnce(c)
	SetAppContext(context.Background())
	if res1.partialTables == 0 {
		t.Fatalf("第 1 轮应 partial, got %+v", res1)
	}
	delay, reason, cont := sched.plan(res1)
	if !cont || reason != cleanupNextReasonPartialResume || delay != cleanupResumeDelay {
		t.Fatalf("第 1 轮决策: delay=%v reason=%q cont=%v, want %v/%q/true", delay, reason, cont, cleanupResumeDelay, cleanupNextReasonPartialResume)
	}

	// 第 2 轮：ctx 正常 → 过期行全部删完
	res2 := runCleanupOnce(c)
	if res2.partialTables != 0 || res2.failedTables != 0 {
		t.Fatalf("第 2 轮应全部 success, got %+v", res2)
	}
	if res2.deletedRows != expiredCount {
		t.Errorf("第 2 轮 deletedRows=%d, want %d", res2.deletedRows, expiredCount)
	}
	if _, _, cont := sched.plan(res2); cont {
		t.Errorf("收敛后应回到每日日程")
	}

	// 报告终态：删除量 = 真实删除量，状态 success
	var r TAgentHttpTransactionCleanupReport
	if err := database.DB.Table(CleanupReportTableName).
		Where("cleanup_date = ? AND sub_table_index = ?", time.Now().Format("2006-01-02"), tableIndex).First(&r).Error; err != nil {
		t.Fatalf("load report: %v", err)
	}
	if r.DeletedRows != expiredCount || r.Status != "success" {
		t.Errorf("报告 deleted_rows=%d status=%q, want %d/success", r.DeletedRows, r.Status, expiredCount)
	}
	// 未过期行不得误删
	tableName := fmt.Sprintf("TAgentHttpTransactionDataItem_%02d", tableIndex)
	if got := countRowsIn(t, tableName); got != 1 {
		t.Errorf("未过期行应保留 1 行, got %d", got)
	}
	if GetCleanupStateSnapshot()["catching_up"] != false {
		t.Errorf("收敛后 catching_up 应为 false")
	}
}
