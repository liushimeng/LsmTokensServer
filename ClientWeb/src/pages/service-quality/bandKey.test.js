// service-quality/constants.js「时段带动态键」纯函数自检（node 直跑）：
//   node src/pages/service-quality/bandKey.test.js
//
// 20261126 阶段DI：遍历页面时发现 ServiceQuality 的「峰所在时段」在无峰模型上渲染出
// 原始键 "serviceQuality.band."（窗口内无样本 → 后端不返回 peak_valley → peak_hour
// 为 undefined → bandOfHour 返回 '' → t() 缺键原样返回）。bandKeyOfHour 即该缺陷的
// 守卫：无归属必须返回 null，调用方据此整段跳过，不得拼出以 "." 结尾的键。
import { bandOfHour, bandKeyOfHour, TIME_BANDS } from './constants.js'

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

console.log('bandKeyOfHour 自检')

// 六条业务时段带的边界（[start, end)）
const cases = [
  [0, 'dawn'], [5, 'dawn'],
  [6, 'morning'], [8, 'morning'],
  [9, 'forenoon'], [11, 'forenoon'],
  [12, 'noon'], [13, 'noon'],
  [14, 'afternoon'], [17, 'afternoon'],
  [18, 'evening'], [23, 'evening'],
]
for (const [h, want] of cases) {
  eq(bandKeyOfHour(h), want, `bandKeyOfHour(${h}) = ${want}`)
}
// TIME_BANDS 自身无空洞：相邻带首尾相接且覆盖 0..24（否则某些小时会漏判）
const sorted = [...TIME_BANDS].sort((a, b) => a.start - b.start)
eq(sorted[0].start, 0, '时段带从 0 点开始')
eq(sorted[sorted.length - 1].end, 24, '时段带覆盖到 24 点')
eq(sorted.every((b, i) => i === 0 || b.start === sorted[i - 1].end), true, '时段带首尾相接无空洞')

// 无峰 / 脏数据一律返回 null（关键回归：不得返回 ''，否则动态键退化为 "serviceQuality.band."）
for (const bad of [undefined, null, '', -1, 24, 25, 99, NaN, 'abc', {}]) {
  eq(bandKeyOfHour(bad), null, `bandKeyOfHour(${String(bad)}) = null`)
}
eq(bandKeyOfHour('9'), 'forenoon', '字符串数值按数值解析')
eq(bandKeyOfHour(9.5), 'forenoon', '小数小时落在所属带内')
// bandOfHour 保持原语义（''），bandKeyOfHour 只在其基础上做 null 兜底
eq(bandOfHour(undefined), '', 'bandOfHour 原语义仍为 ""')

if (failed) {
  console.error(`\n❌ bandKey 自检：${failed} 失败`)
  process.exit(1)
}
console.log('\n✅ bandKey 自检通过')
