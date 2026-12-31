package models

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/lishimeng/LsmTokensServer/config"
	"github.com/lishimeng/LsmTokensServer/database"
	"github.com/lishimeng/LsmTokensServer/logger"
)

// ============================================================================
// 阶段DL: 交易分表自动碎片回收（表重建优化）—— 数据清理模块的存储回收扩展
//
// 背景（2026-12-31 生产实证）：
//   - lsmDB 有效数据仅 53.95GB（8 张分表合计 25354 行，单行均值 ≈2.1MB，94% 是
//     request_body / request_src_protocol_body 两个 longtext）；
//   - 保留期收紧到 8 天后，历史峰值文件从未缩小：DATA_FREE 空洞累计 321.15GB，
//     .ibd 磁盘文件合计 375GB，导致整盘可用空间只剩 98GB。
//   - 原因：InnoDB 的 .ibd「只增不减」，DELETE 只把页挂回表空间内部空闲链表。
//     稳态下新插入会回填空洞（_04/_06 几乎无空洞），但历史峰值跌落后腾出的空洞
//     永远不会主动归还给 OS，必须靠重建表（换 .ibd 文件）才能释放。
//
// 历史教训与本次护栏（对应 docs/项目迁移解决方案/MySQL交易分表自动碎片回收与表重建优化方案_20261231_164926.md）：
//   早期版本在每次删除后无条件 ALTER TABLE 重建，因「大表锁表、磁盘写满」被移除。
//   本模块改为「阈值触发 + 低峰窗口 + 冷却防抖 + 磁盘预算预检 + LOCK=NONE」：
//     1. 双阈值：DATA_FREE >= 4GB 且占比 >= 30% 才考虑自动重建（避开小表 4MB extent 噪声）；
//     2. 冷却：单表成功后冷却 72h（持久化到报告表，重启不丢）；失败后 6h 内不重试；
//     3. 窗口：自动重建只允许在默认 02:00–07:00 低峰时间窗执行（避免白天重启触发大表重建）；
//     4. 预算：每次调度最多 1 张表，按空洞字节从大到小排序，串行执行；
//     5. 磁盘预检：Statfs(@@datadir) 剩余空间 >= 预估临时表体积 + 20GB 余量才执行（fail-closed）；
//     6. 在线 DDL：ALTER TABLE ... ENGINE=InnoDB, ALGORITHM=INPLACE, LOCK=NONE，
//        不支持在线执行时立即报错，绝不退化为锁表 COPY；会话 lock_wait_timeout=30 防 MDL 排队；
//     7. 专用连接：database 包主池 DSN 带 readTimeout=30s，长 DDL 走主池 30s 必断！
//        这里单独 sql.Open 不带 readTimeout/writeTimeout 的独立连接池执行。
//
// 边界：
//   - 自动调度生命周期依附于 StartTransactionCleanupService（即 TransactionRetentionDays > 0
//     且 SQLite 测试环境不启动真实循环）。管理端手动触发经 /TransactionOptimizeInterface。
//   - 严格表名白名单 TAgentHttpTransactionDataItem_%02d，且序号 < subTableNum，绝不拼任意表名。
// ============================================================================

// OptimizeReportTableName 表重建报告表名
const OptimizeReportTableName = "TAgentHttpTransactionOptimizeReport"

const (
	optimizeInitialDelay           = 3 * time.Minute  // 启动后首次评估延迟（避开启动期回填/建索引）
	optimizeCheckInterval          = 15 * time.Minute // 自动评估间隔（只评估，满足阈值与窗口才真正重建）
	optimizeLockWaitSeconds        = 30               // 会话元数据锁等待上限（秒），拿不到锁快速失败
	optimizeFailureRetryCooldown   = 6 * time.Hour    // 重建失败后最小重试间隔
	optimizeMinFreeReserveMargin   = 64 << 20         // 磁盘预算预估的最低固定余量字节（64MB）
	optimizeReportHistoryLimit     = 2000             // 读取最近报告计算冷却时间的行数上限
)

// TAgentHttpTransactionOptimizeReport 分表碎片重建报告（仅记录真正执行了 DDL 的尝试）
type TAgentHttpTransactionOptimizeReport struct {
	ID        uint64    `json:"id" gorm:"primaryKey;autoIncrement"`
	CreatedAt time.Time `json:"created_at" gorm:"not null;index"`

	SubTableIndex int    `json:"sub_table_index"`
	TableName     string `json:"table_name" gorm:"size:64;index"`
	TriggerType   string `json:"trigger_type" gorm:"size:16;comment:auto/manual"`
	Status        string `json:"status" gorm:"size:16;index;comment:success/failed"`

	BeforeLiveBytes int64 `json:"before_live_bytes"`
	BeforeFreeBytes int64 `json:"before_free_bytes"`
	AfterLiveBytes  int64 `json:"after_live_bytes"`
	AfterFreeBytes  int64 `json:"after_free_bytes"`
	ReclaimedBytes  int64 `json:"reclaimed_bytes" gorm:"comment:文件体积收缩字节数（还给 OS 的量）"`
	DurationMs      int64 `json:"duration_ms"`
	ErrorMsg        string `json:"error_msg" gorm:"size:512"`
}

// InitTransactionOptimizeReportTable 初始化重建报告表（幂等 AutoMigrate）
func InitTransactionOptimizeReportTable() error {
	if database.DB == nil {
		return fmt.Errorf("数据库未初始化")
	}
	if err := database.DB.Table(OptimizeReportTableName).AutoMigrate(&TAgentHttpTransactionOptimizeReport{}); err != nil {
		return fmt.Errorf("failed to migrate %s: %w", OptimizeReportTableName, err)
	}
	logger.Printf("[database.DB] Table %s ready", OptimizeReportTableName)
	return nil
}

// ============================================================================
// 纯函数策略层（不访问 DB / 文件系统，便于单测覆盖全部决策分支）
// ============================================================================

// shardStorageMetric 单张分表物理空间指标
type shardStorageMetric struct {
	TableName string
	Index     int
	Exists    bool
	LiveBytes int64 // DATA_LENGTH + INDEX_LENGTH
	FreeBytes int64 // DATA_FREE
}

func (m shardStorageMetric) fileBytes() int64 {
	s := m.LiveBytes + m.FreeBytes
	if s < 0 {
		return 0
	}
	return s
}

func (m shardStorageMetric) freeRatio() float64 {
	f := m.fileBytes()
	if f <= 0 {
		return 0
	}
	return float64(m.FreeBytes) / float64(f)
}

// tableOptimizePolicy 从配置提取的运行参数（纯值类型，与全局配置解耦便于单测）
type tableOptimizePolicy struct {
	enabled          bool
	minFreeBytes     int64
	minFreeRatioPct  int
	cooldownHours    int
	maxPerRun        int
	minDiskFreeBytes int64
	windowStartHour  int
	windowEndHour    int
	timeoutMinutes   int
	subTableNum      int
}

func buildTableOptimizePolicy(cfg *config.LsmTokensServerConfig) tableOptimizePolicy {
	def := config.DefaultConfig()
	if cfg == nil {
		cfg = def
	}
	// 0/负数落入校验默认值；纯函数内部再兜一层，确保直接构造 policy 的测试安全
	ival := func(v, d int) int {
		if v <= 0 {
			return d
		}
		return v
	}
	subNum := cfg.DBMysqlSubTableNumber
	if subNum <= 0 {
		subNum = config.DEFAULT_SUB_TABLE_NUM
	}
	return tableOptimizePolicy{
		enabled:          cfg.TransactionOptimizeEnabled,
		minFreeBytes:     int64(ival(cfg.TransactionOptimizeMinFreeGB, def.TransactionOptimizeMinFreeGB)) << 30,
		minFreeRatioPct:  ival(cfg.TransactionOptimizeMinFreeRatioPct, def.TransactionOptimizeMinFreeRatioPct),
		cooldownHours:    ival(cfg.TransactionOptimizeCooldownHours, def.TransactionOptimizeCooldownHours),
		maxPerRun:        ival(cfg.TransactionOptimizeMaxPerRun, def.TransactionOptimizeMaxPerRun),
		minDiskFreeBytes: int64(ival(cfg.TransactionOptimizeMinDiskFreeGB, def.TransactionOptimizeMinDiskFreeGB)) << 30,
		windowStartHour:  cfg.TransactionOptimizeWindowStartHour,
		windowEndHour:    cfg.TransactionOptimizeWindowEndHour,
		timeoutMinutes:   ival(cfg.TransactionOptimizeTimeoutMinutes, def.TransactionOptimizeTimeoutMinutes),
		subTableNum:      subNum,
	}
}

// isValidShardTableName 严格校验表名必须是本模块管理的分表 TAgentHttpTransactionDataItem_%02d
// 且序号 < subTableNum（不允许任意表名、通配符、反引号或注入串）
func isValidShardTableName(tableName string, subTableNum int) bool {
	const prefix = "TAgentHttpTransactionDataItem_"
	if subTableNum <= 0 {
		subTableNum = config.DEFAULT_SUB_TABLE_NUM
	}
	if !strings.HasPrefix(tableName, prefix) {
		return false
	}
	suffix := strings.TrimPrefix(tableName, prefix)
	if len(suffix) != 2 {
		return false
	}
	idx, err := strconv.Atoi(suffix)
	if err != nil || idx < 0 || idx >= subTableNum {
		return false
	}
	// 形如 _0a 会被 Atoi 拒绝；再校验一次两位数格式防 "+1" 之类（Atoi("+1") 非两位后缀由长度挡住，稳妥再卡数字字符）
	for i := 0; i < len(suffix); i++ {
		if suffix[i] < '0' || suffix[i] > '9' {
			return false
		}
	}
	return true
}

// buildTableRebuildSQL 构造在线重建 SQL（白名单校验通过才允许拼表名）
//
// ALGORITHM=INPLACE, LOCK=NONE：如果 MariaDB 无法在线执行，立即报错，绝不退化为锁表 COPY。
func buildTableRebuildSQL(tableName string, subTableNum int) (string, error) {
	if !isValidShardTableName(tableName, subTableNum) {
		return "", fmt.Errorf("非法分表名: %q", tableName)
	}
	return fmt.Sprintf("ALTER TABLE `%s` ENGINE=InnoDB, ALGORITHM=INPLACE, LOCK=NONE", tableName), nil
}

// buildOptimizeDSN 构造重建专用 DSN —— 刻意不包含 readTimeout / writeTimeout！
//
// database/connect.go 主连接池 DSN 的 readTimeout=30s 会让所有超过 30s 的 DDL 被驱动断开。
// 这里只保留建连超时 timeout=10s 与应用层 context 超时控制。
func buildOptimizeDSN(dbCfg config.DBMysqlConfig) string {
	return fmt.Sprintf("%s:%s@tcp(%s)/%s?charset=utf8mb4&parseTime=True&loc=Local&timeout=10s",
		dbCfg.User, dbCfg.Pwd, dbCfg.Url, dbCfg.DataBase)
}

// optimizeWindowContains 判断小时是否在允许窗口 [start, end) 内
//
// start == end → 全天允许；start < end → 普通区间；start > end → 跨零点区间（如 22→5）。
func optimizeWindowContains(hour, start, end int) bool {
	if start == end {
		return true
	}
	if start < end {
		return hour >= start && hour < end
	}
	return hour >= start || hour < end
}

// estimateRebuildTempBytes 预估重建所需临时表空间（1.2 × 有效数据 或 有效数据 + 64MB，取较大者）
func estimateRebuildTempBytes(liveBytes int64) int64 {
	if liveBytes < 0 {
		liveBytes = 0
	}
	a := liveBytes * 12 / 10
	b := liveBytes + optimizeMinFreeReserveMargin
	if b > a {
		a = b
	}
	return a
}

// evaluateOptimizeDiskBudget 检查重建磁盘预算（diskFreeBytes < 0 表示未知 → fail-closed 拒绝）
func evaluateOptimizeDiskBudget(liveBytes, diskFreeBytes, minDiskReserveBytes int64) (bool, string) {
	if diskFreeBytes < 0 {
		return false, "无法获取 MySQL 数据目录剩余磁盘空间，为防写满磁盘拒绝重建"
	}
	need := estimateRebuildTempBytes(liveBytes)
	if diskFreeBytes < need+minDiskReserveBytes {
		return false, fmt.Sprintf("磁盘剩余空间不足：当前可用 %s，重建临时表预计需 %s 且要求预留余量 %s",
			formatOptimizeBytes(diskFreeBytes), formatOptimizeBytes(need), formatOptimizeBytes(minDiskReserveBytes))
	}
	return true, ""
}

// evaluateTableRebuild 单表自动重建条件判定，返回 (是否可执行, 原因说明)
func evaluateTableRebuild(metric shardStorageMetric, pol tableOptimizePolicy, now time.Time,
	lastSuccess, lastAttempt time.Time, diskFreeBytes int64, bypassCooldown bool) (bool, string) {
	if !pol.enabled {
		return false, "自动碎片回收已关闭"
	}
	if !metric.Exists {
		return false, "表不存在"
	}
	if metric.FreeBytes < pol.minFreeBytes {
		return false, fmt.Sprintf("空洞 %s 未达阈值 %s", formatOptimizeBytes(metric.FreeBytes), formatOptimizeBytes(pol.minFreeBytes))
	}
	if metric.freeRatio()*100 < float64(pol.minFreeRatioPct) {
		return false, fmt.Sprintf("空洞占比 %.1f%% 未达阈值 %d%%", metric.freeRatio()*100, pol.minFreeRatioPct)
	}
	if !bypassCooldown {
		cooldown := time.Duration(pol.cooldownHours) * time.Hour
		if !lastSuccess.IsZero() && now.Sub(lastSuccess) < cooldown {
			remain := cooldown - now.Sub(lastSuccess)
			return false, fmt.Sprintf("距上次成功重建处于冷却期内（还需 %d 小时）", int(remain.Hours())+1)
		}
		if !lastAttempt.IsZero() && now.Sub(lastAttempt) < optimizeFailureRetryCooldown {
			return false, fmt.Sprintf("距上次重建尝试不足 %d 小时（失败冷却）", int(optimizeFailureRetryCooldown.Hours()))
		}
	}
	return evaluateOptimizeDiskBudget(metric.LiveBytes, diskFreeBytes, pol.minDiskFreeBytes)
}

// planAutoTableRebuilds 从全部分表指标中挑选本轮要重建的表
//
// 返回：selected（按 FreeBytes 降序，长度 ≤ pol.maxPerRun）与全部表的状态原因 map（供 API 展示跳过原因）。
func planAutoTableRebuilds(metrics []shardStorageMetric, pol tableOptimizePolicy, now time.Time,
	lastSuccess, lastAttempt map[string]time.Time, diskFreeBytes int64, bypassCooldown bool) ([]shardStorageMetric, map[string]string) {

	reasons := make(map[string]string, len(metrics))
	passing := make([]shardStorageMetric, 0, len(metrics))
	for _, m := range metrics {
		ok, why := evaluateTableRebuild(m, pol, now, lastSuccess[m.TableName], lastAttempt[m.TableName], diskFreeBytes, bypassCooldown)
		if ok {
			passing = append(passing, m)
		} else {
			reasons[m.TableName] = why
		}
	}

	// 按空洞字节降序：优先回收收益最大的表
	sort.Slice(passing, func(i, j int) bool {
		if passing[i].FreeBytes != passing[j].FreeBytes {
			return passing[i].FreeBytes > passing[j].FreeBytes
		}
		return passing[i].Index < passing[j].Index
	})

	limit := pol.maxPerRun
	if limit <= 0 {
		limit = 1
	}
	if len(passing) > limit {
		for _, m := range passing[limit:] {
			reasons[m.TableName] = fmt.Sprintf("超出本轮最大重建表数（%d 张），下轮继续处理", limit)
		}
		passing = passing[:limit]
	}
	for _, m := range passing {
		reasons[m.TableName] = "已列入本轮重建队列"
	}
	return passing, reasons
}

func formatOptimizeBytes(b int64) string {
	if b < 0 {
		b = 0
	}
	return fmt.Sprintf("%.2fGB", float64(b)/(1024.0*1024.0*1024.0))
}

func truncateOptimizeErr(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	r := []rune(s)
	return string(r[:maxRunes])
}

// ============================================================================
// 元数据 / 报告查询（使用 StatsDB 25s ctx，全部轻量 SQL，绝不 COUNT(*) 扫描分表）
// ============================================================================

type optimizeMetaRow struct {
	TableName   string `gorm:"column:TABLE_NAME"`
	DataLength  int64  `gorm:"column:DATA_LENGTH"`
	IndexLength int64  `gorm:"column:INDEX_LENGTH"`
	DataFree    int64  `gorm:"column:DATA_FREE"`
}

// loadShardStorageMetrics 查询全部目标分表的元数据（按精确表名匹配，不用 LIKE 以免误中备份表）
func loadShardStorageMetrics(subTableNum int) ([]shardStorageMetric, error) {
	out := make([]shardStorageMetric, 0, subTableNum)
	if database.DB == nil || isSQLiteDialect() {
		return out, fmt.Errorf("当前非 MySQL 数据库环境")
	}
	if subTableNum <= 0 {
		subTableNum = config.DEFAULT_SUB_TABLE_NUM
	}

	sdb, cancel := database.StatsDB()
	defer cancel()
	var rows []optimizeMetaRow
	if err := sdb.Raw(`
		SELECT TABLE_NAME,
		       COALESCE(DATA_LENGTH, 0)  AS DATA_LENGTH,
		       COALESCE(INDEX_LENGTH, 0) AS INDEX_LENGTH,
		       COALESCE(DATA_FREE, 0)    AS DATA_FREE
		FROM information_schema.TABLES
		WHERE TABLE_SCHEMA = DATABASE()
	`).Scan(&rows).Error; err != nil {
		return out, err
	}

	byName := make(map[string]optimizeMetaRow, len(rows))
	for _, r := range rows {
		byName[r.TableName] = r
	}
	for i := 0; i < subTableNum; i++ {
		name := fmt.Sprintf("TAgentHttpTransactionDataItem_%02d", i)
		m := shardStorageMetric{TableName: name, Index: i}
		if r, ok := byName[name]; ok {
			m.Exists = true
			m.LiveBytes = r.DataLength + r.IndexLength
			m.FreeBytes = r.DataFree
		}
		out = append(out, m)
	}
	return out, nil
}

// querySingleShardStorageMetric 单表最新元数据（重建前后各查一次以计算真实回收字节）
func querySingleShardStorageMetric(tableName string) (shardStorageMetric, error) {
	m := shardStorageMetric{TableName: tableName}
	if database.DB == nil || isSQLiteDialect() {
		return m, fmt.Errorf("当前非 MySQL 数据库环境")
	}
	sdb, cancel := database.StatsDB()
	defer cancel()
	var r optimizeMetaRow
	res := sdb.Raw(`
		SELECT TABLE_NAME,
		       COALESCE(DATA_LENGTH, 0)  AS DATA_LENGTH,
		       COALESCE(INDEX_LENGTH, 0) AS INDEX_LENGTH,
		       COALESCE(DATA_FREE, 0)    AS DATA_FREE
		FROM information_schema.TABLES
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ?
	`, tableName).Scan(&r)
	if res.Error != nil {
		return m, res.Error
	}
	if strings.TrimSpace(r.TableName) == "" {
		return m, fmt.Errorf("表 %s 不存在", tableName)
	}
	m.Exists = true
	m.LiveBytes = r.DataLength + r.IndexLength
	m.FreeBytes = r.DataFree
	return m, nil
}

// getMySQLDataDirFreeBytes 查询数据目录所在文件系统的可用字节（非 root 用户也可 Statfs）
func getMySQLDataDirFreeBytes() (int64, error) {
	if database.DB == nil || isSQLiteDialect() {
		return -1, fmt.Errorf("当前非 MySQL 数据库环境")
	}
	sdb, cancel := database.StatsDB()
	defer cancel()
	var dir string
	if err := sdb.Raw("SELECT @@datadir").Row().Scan(&dir); err != nil {
		return -1, err
	}
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return -1, fmt.Errorf("@@datadir 为空")
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return -1, err
	}
	// Bavail = 非特权用户可用块数（比 Bfree 保守，更贴近实际可写入空间）
	return int64(st.Bavail) * int64(st.Bsize), nil
}

// QueryOptimizeReports 分页查询重建报告（按 id 倒序）
func QueryOptimizeReports(page, pageSize int) ([]TAgentHttpTransactionOptimizeReport, int64, error) {
	out := make([]TAgentHttpTransactionOptimizeReport, 0)
	if database.DB == nil {
		return out, 0, fmt.Errorf("数据库未初始化")
	}
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 100 {
		pageSize = 10
	}
	q := database.DB.Table(OptimizeReportTableName)
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return out, 0, err
	}
	err := q.Order("id DESC").Offset((page - 1) * pageSize).Limit(pageSize).Scan(&out).Error
	return out, total, err
}

// loadOptimizeCooldownTimes 查询每表最近一次成功与最近一次任意尝试时间（持久化冷却依据）
func loadOptimizeCooldownTimes() (map[string]time.Time, map[string]time.Time) {
	lastSuccess := make(map[string]time.Time)
	lastAttempt := make(map[string]time.Time)
	if database.DB == nil {
		return lastSuccess, lastAttempt
	}
	var rows []TAgentHttpTransactionOptimizeReport
	err := database.DB.Table(OptimizeReportTableName).
		Select("table_name, status, created_at").
		Order("id DESC").
		Limit(optimizeReportHistoryLimit).
		Find(&rows).Error
	if err != nil {
		// 表尚未建好等情况：退化为空（首次运行无冷却记录）
		return lastSuccess, lastAttempt
	}
	for _, r := range rows {
		if _, ok := lastAttempt[r.TableName]; !ok {
			lastAttempt[r.TableName] = r.CreatedAt
		}
		if r.Status == "success" {
			if _, ok := lastSuccess[r.TableName]; !ok {
				lastSuccess[r.TableName] = r.CreatedAt
			}
		}
	}
	return lastSuccess, lastAttempt
}

func saveOptimizeReport(rep *TAgentHttpTransactionOptimizeReport) {
	if database.DB == nil || rep == nil {
		return
	}
	rep.ErrorMsg = truncateOptimizeErr(rep.ErrorMsg, 500) // 500 runes 保守小于 varchar(512)
	if err := database.DB.Table(OptimizeReportTableName).Create(rep).Error; err != nil {
		logger.Printf("[OPTIMIZE] failed to write optimize report for %s: %v", rep.TableName, err)
	}
}

// ============================================================================
// 重建执行器（专用无 readTimeout 连接）
// ============================================================================

// tableOptimizeRunner DDL 执行器签名（生产为 runOptimizeDDLReal，单测注入 fake）
type tableOptimizeRunner func(ctx context.Context, dbCfg *config.DBMysqlConfig, sqlStr string) error

// runOptimizeDDLReal 在独立连接上执行在线重建 DDL
//
// 不复用 database.DB（其 DSN 带 readTimeout=30s，30 秒后驱动强制断开连接）。
// ctx 取消时 go-sql-driver 会关闭底层 socket 并触发服务端中止 DDL；
// defer Close 双保险确保进程优雅退出时连接不泄漏。
func runOptimizeDDLReal(ctx context.Context, dbCfg *config.DBMysqlConfig, sqlStr string) error {
	if dbCfg == nil {
		return fmt.Errorf("DBMysql 配置为空")
	}
	dsn := buildOptimizeDSN(*dbCfg)
	sqlDB, err := sql.Open("mysql", dsn)
	if err != nil {
		return err
	}
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(0)
	defer sqlDB.Close()

	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	// 同一会话设置锁等待超时（纯整数拼接，避免驱动占位符与 SET 语句兼容性问题）
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("SET SESSION lock_wait_timeout = %d", optimizeLockWaitSeconds)); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("SET SESSION innodb_lock_wait_timeout = %d", optimizeLockWaitSeconds)); err != nil {
		return err
	}

	logger.Printf("[OPTIMIZE] start online table rebuild SQL=%s", sqlStr)
	_, err = conn.ExecContext(ctx, sqlStr)
	return err
}

// 确保可测试性：磁盘可用量查询可注入（单测替换为固定返回值并 defer 还原）
var optimizeDiskFreeProvider = func() int64 {
	v, err := getMySQLDataDirFreeBytes()
	if err != nil || v < 0 {
		return -1
	}
	return v
}

// computeReclaimedBytes 计算文件体积真实收缩量（还给操作系统的字节数）
func computeReclaimedBytes(beforeLive, beforeFree, afterLive, afterFree int64) int64 {
	beforeFile := beforeLive + beforeFree
	afterFile := afterLive + afterFree
	if beforeFile <= afterFile {
		return 0
	}
	return beforeFile - afterFile
}

// executeOneTableOptimize 执行单表重建（调用方须已持有全局运行锁）并落盘报告
func executeOneTableOptimize(ctx context.Context, cfg *config.LsmTokensServerConfig, metric shardStorageMetric,
	triggerType string, runner tableOptimizeRunner) TAgentHttpTransactionOptimizeReport {

	pol := buildTableOptimizePolicy(cfg)
	subNum := pol.subTableNum
	rep := TAgentHttpTransactionOptimizeReport{
		SubTableIndex: metric.Index,
		TableName:     metric.TableName,
		TriggerType:   triggerType,
		Status:        "success",
		CreatedAt:     time.Now(),
	}

	sqlStr, err := buildTableRebuildSQL(metric.TableName, subNum)
	if err != nil {
		rep.Status = "failed"
		rep.ErrorMsg = err.Error()
		rep.DurationMs = 0
		return rep
	}

	// 执行前实时刷新该表元数据（避免用过期快照做磁盘预算）
	if cur, qerr := querySingleShardStorageMetric(metric.TableName); qerr == nil {
		metric = cur
	}
	rep.BeforeLiveBytes = metric.LiveBytes
	rep.BeforeFreeBytes = metric.FreeBytes

	// 磁盘预算为最后安全闸（手动也绝不绕过）
	diskFree := optimizeDiskFreeProvider()
	optimizeState.mu.Lock()
	optimizeState.diskFreeBytes = diskFree
	optimizeState.currentTable = metric.TableName
	optimizeState.currentTableStart = time.Now()
	optimizeState.mu.Unlock()

	if ok, why := evaluateOptimizeDiskBudget(metric.LiveBytes, diskFree, pol.minDiskFreeBytes); !ok {
		rep.Status = "failed"
		rep.ErrorMsg = "磁盘预检未通过：" + why
		rep.DurationMs = 0
		return rep
	}

	timeoutMin := pol.timeoutMinutes
	cctx, cancel := context.WithTimeout(ctx, time.Duration(timeoutMin)*time.Minute)
	defer cancel()

	start := time.Now()
	logger.Printf("[OPTIMIZE] begin %s (%s): table=%s live=%s free=%s disk_avail=%s",
		triggerType, "rebuild", metric.TableName, formatOptimizeBytes(metric.LiveBytes),
		formatOptimizeBytes(metric.FreeBytes), formatOptimizeBytes(diskFree))

	err = runner(cctx, &cfg.DBMysql, sqlStr)
	rep.DurationMs = time.Since(start).Milliseconds()

	if err != nil {
		rep.Status = "failed"
		// 取消/超时单独给可读说明
		if cctx.Err() == context.DeadlineExceeded {
			rep.ErrorMsg = fmt.Sprintf("重建超过 %d 分钟超时被中止（已保留原表数据）", timeoutMin)
		} else if cctx.Err() != nil {
			rep.ErrorMsg = "服务退出或上下文取消，重建已中止（原表数据保留）"
		} else {
			rep.ErrorMsg = err.Error()
		}
		logger.Printf("[OPTIMIZE] rebuild FAILED table=%s duration=%dms err=%v", metric.TableName, rep.DurationMs, err)
	} else {
		// 重建后重新拉元数据计算实际还给 OS 的字节
		after, aerr := querySingleShardStorageMetric(metric.TableName)
		afterOK := aerr == nil && after.Exists
		if afterOK {
			rep.AfterLiveBytes = after.LiveBytes
			rep.AfterFreeBytes = after.FreeBytes
			rep.ReclaimedBytes = computeReclaimedBytes(rep.BeforeLiveBytes, rep.BeforeFreeBytes, rep.AfterLiveBytes, rep.AfterFreeBytes)
			logger.Printf("[OPTIMIZE] rebuild SUCCESS table=%s duration=%dms reclaimed=%s (%s → %s)",
				metric.TableName, rep.DurationMs, formatOptimizeBytes(rep.ReclaimedBytes),
				formatOptimizeBytes(rep.BeforeLiveBytes+rep.BeforeFreeBytes),
				formatOptimizeBytes(rep.AfterLiveBytes+rep.AfterFreeBytes))
		} else {
			logger.Printf("[OPTIMIZE] rebuild SUCCESS table=%s duration=%dms (重建后元数据刷新暂不可得，reclaimed 记 0)",
				metric.TableName, rep.DurationMs)
		}
	}
	return rep
}

// ============================================================================
// 运行状态与调度
// ============================================================================

type optimizeRuntimeState struct {
	mu               sync.Mutex
	running          bool
	currentTable     string
	currentTableStart time.Time
	triggerType      string
	lastStartAt      time.Time
	lastFinishAt     time.Time
	lastSummary      string
	lastError        string
	lastSkipped      map[string]string
	nextCheckAt      time.Time
	diskFreeBytes    int64
	loopStarted      bool
}

var optimizeState optimizeRuntimeState

// optimizeTriggerCh 清理完成后通知做一次碎片评估（容量 1 非阻塞）
var optimizeTriggerCh = make(chan struct{}, 1)

func notifyOptimizeEvaluate() {
	select {
	case optimizeTriggerCh <- struct{}{}:
	default:
	}
}

func isCleanupCurrentlyRunning() bool {
	cleanupState.mu.Lock()
	defer cleanupState.mu.Unlock()
	return cleanupState.running
}

// tryBeginOptimizeRun 全局单并发闸（进程内最多一张表在重建）
func tryBeginOptimizeRun(triggerType string) bool {
	optimizeState.mu.Lock()
	defer optimizeState.mu.Unlock()
	if optimizeState.running {
		return false
	}
	optimizeState.running = true
	optimizeState.triggerType = triggerType
	optimizeState.currentTable = ""
	optimizeState.lastStartAt = time.Now()
	optimizeState.lastError = ""
	return true
}

func endOptimizeRun(summary, errStr string, skipped map[string]string) {
	optimizeState.mu.Lock()
	optimizeState.running = false
	optimizeState.currentTable = ""
	optimizeState.currentTableStart = time.Time{}
	optimizeState.lastFinishAt = time.Now()
	optimizeState.lastSummary = summary
	optimizeState.lastError = errStr
	if skipped != nil {
		optimizeState.lastSkipped = skipped
	}
	optimizeState.mu.Unlock()
}

// runOptimizeJob 在后台 goroutine 中执行一批重建，带 panic 兜底确保 running 标志一定复位
func runOptimizeJob(parent context.Context, triggerType string, fn func(ctx context.Context) (string, string, map[string]string)) {
	defer func() {
		if r := recover(); r != nil {
			logger.Printf("[OPTIMIZE] panic recovered in optimize job: %v", r)
			endOptimizeRun("重建任务异常中断", fmt.Sprintf("internal panic: %v", r), nil)
		}
	}()
	summary, errStr, skipped := fn(parent)
	endOptimizeRun(summary, errStr, skipped)
	logger.Printf("[OPTIMIZE] batch finished (%s): %s %s", triggerType, summary, errStr)
}

// runOptimizeBatch 串行执行选中的分表并汇总结果
func runOptimizeBatch(parent context.Context, cfg *config.LsmTokensServerConfig, targets []shardStorageMetric,
	triggerType string, runner tableOptimizeRunner) (string, string, map[string]string) {


	var okCount, failCount int
	var reclaimedSum int64
	errs := make([]string, 0)

	for i, m := range targets {
		if parent.Err() != nil {
			errs = append(errs, fmt.Sprintf("服务退出，剩余 %d 张分表本次不再执行", len(targets)-i))
			break
		}
		rep := executeOneTableOptimize(parent, cfg, m, triggerType, runner)
		saveOptimizeReport(&rep)
		if rep.Status == "success" {
			okCount++
			reclaimedSum += rep.ReclaimedBytes
		} else {
			failCount++
			errs = append(errs, fmt.Sprintf("%s: %s", rep.TableName, rep.ErrorMsg))
		}
	}
	// 重建完成后让分表元数据缓存失效，页面立即看到最新体积
	InvalidateSubTableInspector()
	summary := fmt.Sprintf("本次重建 %d 张成功、%d 张失败，合计回收磁盘 %s", okCount, failCount, formatOptimizeBytes(reclaimedSum))
	return summary, strings.Join(errs, "; "), nil
}

// optimizeEvalResult 自动评估结果：ran=false 表示本轮仅评估未进入重建（窗口外/已关闭/清理中/无达标表）
type optimizeEvalResult struct {
	ran     bool
	summary string
	errStr  string
	skipped map[string]string
}

// runAutoOptimizeEvaluationWithParent 自动评估 + 达标批次执行（带父 ctx，随进程退出取消）
func runAutoOptimizeEvaluationWithParent(parent context.Context, cfg *config.LsmTokensServerConfig, runner tableOptimizeRunner) optimizeEvalResult {
	pol := buildTableOptimizePolicy(cfg)
	if !pol.enabled {
		return optimizeEvalResult{summary: "自动碎片回收已关闭"}
	}
	now := time.Now()
	if !optimizeWindowContains(now.Hour(), pol.windowStartHour, pol.windowEndHour) {
		return optimizeEvalResult{summary: fmt.Sprintf("当前不在低峰窗口（%02d:00–%02d:00）内", pol.windowStartHour, pol.windowEndHour)}
	}
	if isCleanupCurrentlyRunning() {
		return optimizeEvalResult{summary: "保留期数据清理正在执行中，本轮避让"}
	}
	return runAutoPlanAndBatch(parent, cfg, pol, now, false, runner)
}

func runAutoPlanAndBatch(parent context.Context, cfg *config.LsmTokensServerConfig, pol tableOptimizePolicy,
	now time.Time, ignoreCooldown bool, runner tableOptimizeRunner) optimizeEvalResult {

	metrics, err := loadShardStorageMetrics(pol.subTableNum)
	if err != nil {
		return optimizeEvalResult{summary: "读取分表空间元数据失败", errStr: err.Error()}
	}
	diskFree := optimizeDiskFreeProvider()
	optimizeState.mu.Lock()
	optimizeState.diskFreeBytes = diskFree
	optimizeState.mu.Unlock()

	lastSuccess, lastAttempt := loadOptimizeCooldownTimes()
	targets, reasons := planAutoTableRebuilds(metrics, pol, now, lastSuccess, lastAttempt, diskFree, ignoreCooldown)
	if len(targets) == 0 {
		return optimizeEvalResult{summary: "各分表均未达到自动重建条件（或处于冷却/磁盘预算限制）", skipped: reasons}
	}
	summary, errStr, _ := runOptimizeBatch(parent, cfg, targets, "auto", runner)
	return optimizeEvalResult{ran: true, summary: summary, errStr: errStr, skipped: reasons}
}

func contextOrBackground() context.Context {
	if ctx := getAppContext(); ctx != nil {
		return ctx
	}
	return context.Background()
}

// transactionOptimizeLoop 碎片回收后台循环（独立 goroutine，与清理循环通过状态互斥避让）
func transactionOptimizeLoop(cfg *config.LsmTokensServerConfig) {
	timer := time.NewTimer(optimizeInitialDelay)
	defer timer.Stop()

	scheduleNext := func(d time.Duration) {
		optimizeState.mu.Lock()
		optimizeState.nextCheckAt = time.Now().Add(d)
		optimizeState.mu.Unlock()
		timer.Reset(d)
	}
	optimizeState.mu.Lock()
	optimizeState.nextCheckAt = time.Now().Add(optimizeInitialDelay)
	optimizeState.mu.Unlock()

	for {
		select {
		case <-getAppContext().Done():
			logger.Printf("[OPTIMIZE] service stopping due to app context cancellation")
			return
		case <-timer.C:
			runScheduledAutoOptimize(cfg)
			scheduleNext(optimizeCheckInterval)
		case <-optimizeTriggerCh:
			// 清理刚结束：不立刻重置长定时器，先做评估再重排 15 分钟周期
			runScheduledAutoOptimize(cfg)
			scheduleNext(optimizeCheckInterval)
		}
	}
}

func runScheduledAutoOptimize(cfg *config.LsmTokensServerConfig) {
	if !tryBeginOptimizeRun("auto") {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			logger.Printf("[OPTIMIZE] panic recovered in auto optimize tick: %v", r)
			endOptimizeRun("碎片评估异常中断", fmt.Sprintf("%v", r), nil)
		}
	}()
	parent := contextOrBackground()
	res := runAutoOptimizeEvaluationWithParent(parent, cfg, runOptimizeDDLReal)
	if !res.ran {
		// 常规跳过：必须释放 running 标志（否则会永久阻塞后续手动触发），
		// 但保留上一次真实执行的 last_summary / last_error 不被覆盖
		releaseOptimizeRun(res.skipped)
		logger.Printf("[OPTIMIZE] auto tick skipped: %s %s", res.summary, res.errStr)
		return
	}
	endOptimizeRun(res.summary, res.errStr, res.skipped)
	logger.Printf("[OPTIMIZE] auto tick summary: %s %s", res.summary, res.errStr)
}

// releaseOptimizeRun 仅释放全局重建锁（跳过评估时使用），不覆盖 lastSummary/lastError
func releaseOptimizeRun(skipped map[string]string) {
	optimizeState.mu.Lock()
	optimizeState.running = false
	optimizeState.currentTable = ""
	optimizeState.currentTableStart = time.Time{}
	if skipped != nil {
		optimizeState.lastSkipped = skipped
	}
	optimizeState.mu.Unlock()
}

// startTransactionOptimizeLoopOnce 保证进程内只启动一个碎片回收 goroutine（供 StartTransactionCleanupService 调用）
func startTransactionOptimizeLoopOnce(cfg *config.LsmTokensServerConfig) {
	optimizeState.mu.Lock()
	if optimizeState.loopStarted {
		optimizeState.mu.Unlock()
		return
	}
	optimizeState.loopStarted = true
	optimizeState.mu.Unlock()
	go transactionOptimizeLoop(cfg)
}

// TriggerManualTransactionOptimize 管理端手动触发（异步执行，立即返回 started 与说明）
//
//   - tableName 非空：指定分表立即在线重建（跳过窗口/阈值/冷却检查，保留磁盘预算预检与单并发互斥）。
//   - tableName 为空：立即按阈值挑选达标候选忽略时间窗执行（cooldown 可通过 forceCooldown 忽略）。
func TriggerManualTransactionOptimize(tableName string, forceCooldown bool) (bool, string) {
	if database.DB == nil {
		return false, "数据库未初始化，无法执行重建"
	}
	if isSQLiteDialect() {
		return false, "当前不是 MySQL/MariaDB 数据库，不支持表重建"
	}
	cfg := config.G
	if cfg == nil {
		cfg = config.DefaultConfig()
	}
	subNum := cfg.DBMysqlSubTableNumber
	if subNum <= 0 {
		subNum = config.DEFAULT_SUB_TABLE_NUM
	}
	pol := buildTableOptimizePolicy(cfg)

	if tableName != "" {
		if !isValidShardTableName(tableName, subNum) {
			return false, fmt.Sprintf("非法或未知分表名: %s（仅允许 TAgentHttpTransactionDataItem_00~%02d）", tableName, subNum-1)
		}
		if !IsTableExists(tableName) {
			return false, fmt.Sprintf("分表 %s 不存在", tableName)
		}
		// 提前做磁盘预算预检，不足直接同步报错，不进入后台
		diskFree := optimizeDiskFreeProvider()
		var live int64
		if m, qerr := querySingleShardStorageMetric(tableName); qerr == nil {
			live = m.LiveBytes
		}
		if ok, why := evaluateOptimizeDiskBudget(live, diskFree, pol.minDiskFreeBytes); !ok {
			return false, "磁盘预检未通过：" + why
		}

		if !tryBeginOptimizeRun("manual") {
			return false, "已有分表重建任务正在执行中，请等待完成后再触发"
		}
		metric := shardStorageMetric{TableName: tableName}
		if idx, err := strconv.Atoi(strings.TrimPrefix(tableName, "TAgentHttpTransactionDataItem_")); err == nil {
			metric.Index = idx
		}
		go runOptimizeJob(contextOrBackground(), "manual", func(ctx context.Context) (string, string, map[string]string) {
			targets := []shardStorageMetric{metric}
			// 手动单表标记 triggerType=manual（runOptimizeBatch 默认写死 auto 参数，这里直接循环单张）
			rep := executeOneTableOptimize(ctx, cfg, targets[0], "manual", runOptimizeDDLReal)
			saveOptimizeReport(&rep)
			InvalidateSubTableInspector()
			if rep.Status != "success" {
				return fmt.Sprintf("%s 重建失败", tableName), rep.ErrorMsg, nil
			}
			return fmt.Sprintf("%s 重建成功，回收磁盘 %s（耗时 %d 秒）", tableName, formatOptimizeBytes(rep.ReclaimedBytes), rep.DurationMs/1000), "", nil
		})
		return true, fmt.Sprintf("已启动分表 %s 的在线重建（后台异步执行），可在本页面查看进度与结果", tableName)
	}

	// 空表名：立即评估所有达标候选（忽略窗口）
	if !pol.enabled {
		return false, "transactionOptimizeEnabled 已关闭，未执行"
	}
	if !tryBeginOptimizeRun("manual") {
		return false, "已有分表重建任务正在执行中，请等待完成后再触发"
	}
	go runOptimizeJob(contextOrBackground(), "manual", func(ctx context.Context) (string, string, map[string]string) {
		metrics, err := loadShardStorageMetrics(subNum)
		if err != nil {
			return "读取分表空间元数据失败", err.Error(), nil
		}
		diskFree := optimizeDiskFreeProvider()
		lastSuccess, lastAttempt := loadOptimizeCooldownTimes()
		now := time.Now()
		targets, reasons := planAutoTableRebuilds(metrics, pol, now, lastSuccess, lastAttempt, diskFree, forceCooldown)
		if len(targets) == 0 {
			return "当前没有满足碎片阈值的分表需要重建（可在单表列表手动指定重建）", "", reasons
		}
		// 使用 manual 触发类型落盘
		var okCount, failCount int
		var reclaimed int64
		errs := make([]string, 0)
		for _, m := range targets {
			if ctx.Err() != nil {
				break
			}
			rep := executeOneTableOptimize(ctx, cfg, m, "manual", runOptimizeDDLReal)
			saveOptimizeReport(&rep)
			if rep.Status == "success" {
				okCount++
				reclaimed += rep.ReclaimedBytes
			} else {
				failCount++
				errs = append(errs, fmt.Sprintf("%s: %s", rep.TableName, rep.ErrorMsg))
			}
		}
		InvalidateSubTableInspector()
		return fmt.Sprintf("本次重建 %d 张成功、%d 张失败，合计回收磁盘 %s", okCount, failCount, formatOptimizeBytes(reclaimed)),
			strings.Join(errs, "; "), reasons
	})
	return true, "已启动达标分表的在线碎片重建（后台异步执行）"
}

// GetTransactionOptimizeStateSnapshot 返回碎片回收运行状态与配置（供 /TransactionOptimizeInterface state 使用）
func GetTransactionOptimizeStateSnapshot(cfg *config.LsmTokensServerConfig) map[string]interface{} {
	if cfg == nil {
		cfg = config.G
	}
	pol := buildTableOptimizePolicy(cfg)
	now := time.Now()

	optimizeState.mu.Lock()
	out := map[string]interface{}{
		"enabled":               pol.enabled,
		"running":               optimizeState.running,
		"current_table":         optimizeState.currentTable,
		"current_elapsed_ms":    elapsedMsIfRunning(optimizeState.currentTableStart, optimizeState.running, now),
		"trigger_type":          optimizeState.triggerType,
		"last_start_at":         optimizeState.lastStartAt,
		"last_finish_at":        optimizeState.lastFinishAt,
		"last_summary":          optimizeState.lastSummary,
		"last_error":            optimizeState.lastError,
		"last_skipped":          optimizeState.lastSkipped,
		"next_check_at":         optimizeState.nextCheckAt,
		"disk_free_bytes":       optimizeState.diskFreeBytes,
		"in_window_now":         optimizeWindowContains(now.Hour(), pol.windowStartHour, pol.windowEndHour),
		"min_free_gb":           pol.minFreeBytes >> 30,
		"min_free_ratio_pct":    pol.minFreeRatioPct,
		"cooldown_hours":        pol.cooldownHours,
		"max_per_run":           pol.maxPerRun,
		"min_disk_free_gb":      pol.minDiskFreeBytes >> 30,
		"window_start_hour":     pol.windowStartHour,
		"window_end_hour":       pol.windowEndHour,
		"timeout_minutes":       pol.timeoutMinutes,
	}
	optimizeState.mu.Unlock()
	return out
}

func elapsedMsIfRunning(start time.Time, running bool, now time.Time) int64 {
	if !running || start.IsZero() {
		return 0
	}
	return now.Sub(start).Milliseconds()
}
