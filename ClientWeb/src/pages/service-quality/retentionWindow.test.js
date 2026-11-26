// service-quality/constants.js「保留期 vs 固定窗口」纯函数自检（node 直跑）：
//   node src/pages/service-quality/retentionWindow.test.js
//
// 20261126 阶段DI：交易明细保留期（transactionRetentionDays）收紧后，固定窗口（近 1 周 / 1 月）
// 可能只有尾部有数据，页面须明示受影响的窗口。
import { retentionLimitedWindows, WINDOW_DAYS, WINDOWS, trendWindowLabelKey } from './constants.js'

let failed = 0
function eq(actual, expected, msg) {
  const a = JSON.stringify(actual)
  const e = JSON.stringify(expected)
  if (a !== e) {
    failed++
    console.error(`  ✗ ${msg}: 期望 ${e}，实际 ${a}`)
  } else {
    console.log(`  ✓ ${msg}`)
  }
}

console.log('retentionLimitedWindows 自检')

// 窗口表与 WINDOW_DAYS 一一对应（新增窗口时不得漏登记）
eq(WINDOWS.map((w) => w.key).every((k) => k in WINDOW_DAYS), true, '每个窗口 key 都有对应天数')
eq(WINDOWS.map((w) => trendWindowLabelKey(w.key)).every((k) => k.startsWith('serviceQuality.window')), true, '每个窗口都有文案键')

// 保留期 8 天：现存最长 9 天 → 只有「近 1 个月」受影响
eq(retentionLimitedWindows(8, WINDOWS.map((w) => w.key)), ['30d'], '保留期 8 天 → [30d]')
// 保留期 29 天：现存 30 天 → 30 天窗口恰好完整
eq(retentionLimitedWindows(29, WINDOWS.map((w) => w.key)), [], '保留期 29 天 → 无受影响窗口')
// 保留期 30 天以上：不受影响
eq(retentionLimitedWindows(32, WINDOWS.map((w) => w.key)), [], '保留期 32 天 → 无受影响窗口')
// 保留期 3 天：近 1 周 + 近 1 月 都受影响，顺序与 WINDOWS 一致
eq(retentionLimitedWindows(3, WINDOWS.map((w) => w.key)), ['7d', '30d'], '保留期 3 天 → [7d, 30d]')
// 保留期不足 1 天的边界：现存 2 天 → 1 天窗口完整
eq(retentionLimitedWindows(1, WINDOWS.map((w) => w.key)), ['7d', '30d'], '保留期 1 天 → [7d, 30d]')
// 清理禁用 / 未知：数据长期保留，不受影响
eq(retentionLimitedWindows(0), [], '保留期 0（禁用清理）→ 无受影响窗口')
eq(retentionLimitedWindows(-1), [], '保留期负值 → 无受影响窗口')
eq(retentionLimitedWindows(undefined), [], '保留期未加载 → 无受影响窗口')
eq(retentionLimitedWindows('8', ['30d']), ['30d'], '字符串数值可比较')

if (failed) {
  console.error(`\n❌ retentionWindow 自检：${failed} 失败`)
  process.exit(1)
}
console.log('\n✅ retentionWindow 自检通过')
