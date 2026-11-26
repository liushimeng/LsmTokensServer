// ClientWeb/src/shared/timeSpan.test.js
//
// 时间跨度动态档位纯逻辑自检脚本（无第三方测试框架）。
//
// 运行：
//   node src/shared/timeSpan.test.js

import {
  buildSpanLevels,
  buildDaySpanLevels,
  CLEANUP_REPORT_SPAN_DAYS,
  nearestSpan,
  normalizeConfig,
  spanLabel,
  spanRangeText,
  spanToHours,
  hoursToSpan,
} from './timeSpan.js'

let pass = 0
let fail = 0

function eq(a, b, name) {
  const ja = JSON.stringify(a)
  const jb = JSON.stringify(b)
  if (ja === jb) {
    pass++
    // eslint-disable-next-line no-console
    console.log(`  ✓ ${name}`)
  } else {
    fail++
    // eslint-disable-next-line no-console
    console.error(`  ✗ ${name}\n      got  ${ja}\n      want ${jb}`)
  }
}

// ---------- span 编码换算 ----------
eq(spanToHours(0), 0, 'spanToHours(0)=0')
eq(spanToHours(3), 72, 'spanToHours(3)=72')
eq(spanToHours(-6), 6, 'spanToHours(-6)=6')
eq(hoursToSpan(1), -1, 'hoursToSpan(1)=-1')
eq(hoursToSpan(18), -18, 'hoursToSpan(18)=-18')
eq(hoursToSpan(24), 1, 'hoursToSpan(24)=1')
eq(hoursToSpan(1104), 46, 'hoursToSpan(1104)=46')

// ---------- 档位生成：结构不变量 ----------
// 216 = 9 天 × 24：保留期 8 天时的档位上限（transactionRetentionDays + 1）
for (const maxH of [48, 168, 216, 744, 1104, 2184, 8760]) {
  const levels = buildSpanLevels(maxH)
  eq(levels.length, 10, `maxH=${maxH} 恰好 10 档`)
  eq(levels[0].hours, 1, `maxH=${maxH} 首档 1 小时`)
  eq(levels[levels.length - 1].hours, maxH, `maxH=${maxH} 末档=上限`)
  let asc = true
  for (let i = 1; i < levels.length; i++) if (levels[i].hours <= levels[i - 1].hours) asc = false
  eq(asc, true, `maxH=${maxH} 严格递增无重复`)
}

// ---------- 档位生成：典型保留期 ----------
eq(
  buildSpanLevels(9 * 24).map((l) => l.span),
  [-1, -3, -4, -8, -12, 1, 2, 4, 5, 9],
  'retention=8 → 1h,3h,4h,8h,12h,1d,2d,4d,5d,9d',
)
eq(
  buildSpanLevels(46 * 24).map((l) => l.span),
  [-1, -3, -6, -12, 1, 4, 7, 14, 30, 46],
  'retention=45 → 1h,3h,6h,12h,1d,4d,7d,14d,30d,46d',
)
eq(
  buildSpanLevels(33 * 24).map((l) => l.span),
  [-1, -3, -6, -12, 1, 3, 5, 10, 21, 33],
  'retention=32 → 1h,3h,6h,12h,1d,3d,5d,10d,21d,33d',
)
eq(
  buildSpanLevels(31 * 24).map((l) => l.span),
  [-1, -3, -6, -12, 1, 3, 5, 10, 21, 31],
  'retention=30 → 1h,3h,6h,12h,1d,3d,5d,10d,21d,31d',
)

// ---------- 旧值就近迁移 ----------
const levels45 = buildSpanLevels(46 * 24)
eq(nearestSpan(levels45, 3), 4, '旧值 3 天 → 就近 4d 档（45d 档位无 3d）')
eq(nearestSpan(buildSpanLevels(31 * 24), 3), 3, '旧值 3 天 → 3d 档（30d 档位含 3d）')
eq(nearestSpan(levels45, 0), 46, '旧值 0(全部) → 最大档 46d')
eq(nearestSpan(levels45, 90), 46, '旧值 90 天(超上限) → 最大档')
eq(nearestSpan(levels45, 60), 46, '旧值 60 天 → 就近 46d')
eq(nearestSpan(levels45, -2), -1, '旧值 2 小时 → 就近 1h')
eq(nearestSpan(levels45, '-6'), -6, '字符串旧值 -6 → -6 档')
eq(nearestSpan(null, 3), 3, '档位未加载时透传')

// ---------- 保留期 8 天：各页面默认档位就近吸附 ----------
// 档位上限从 16 天收缩到 9 天后，页面硬编码的默认天数（3/7/30）与旧 localStorage
// 记忆值都必须吸附到新档位内，绝不能落到上限之外。
const levels8 = buildSpanLevels(9 * 24)
eq(levels8[levels8.length - 1].hours, 216, 'retention=8 末档 216h（9 天）')
eq(nearestSpan(levels8, 30), 9, '动态档位下 30 天 → 最大档 9d（CleanupReport 已改用自有固定档位，见下）')
eq(nearestSpan(levels8, 7), 5, 'ChatAnalysisTotal 默认 7 天 → 就近 5d')
eq(nearestSpan(levels8, 3), 2, '多数页面默认 3 天 → 就近 2d')
eq(nearestSpan(levels8, 16), 9, '旧记忆值 16 天（retention=15 的上限档）→ 9d')
eq(nearestSpan(levels8, 0), 9, '旧值 0(全部) → 最大档 9d')
for (const raw of [30, 60, 90, 365]) {
  const snap = nearestSpan(levels8, raw)
  eq(snap <= 9 && levels8.some((l) => l.span === snap), true, `旧值 ${raw} 天吸附后落在档位内（${snap}）`)
}

// ---------- 清理报告页固定档位（20261126 阶段DI） ----------
// 清理报告表不受 transactionRetentionDays 清理，报告历史长期保留，
// 因此该页的时间跨度不再随交易明细保留期收缩（保留期 8 天时仍可回看 365 天）。
const reportLevels = buildDaySpanLevels(CLEANUP_REPORT_SPAN_DAYS)
eq(reportLevels.map((l) => l.span), [1, 3, 7, 14, 30, 60, 90, 180, 365], '清理报告档位为 9 档天粒度')
eq(reportLevels.map((l) => l.hours), [24, 72, 168, 336, 720, 1440, 2160, 4320, 8760], '清理报告档位小时数正确')
eq(nearestSpan(reportLevels, 30), 30, '清理报告默认 30 天 → 精确命中 30d 档')
eq(nearestSpan(reportLevels, 9), 7, '清理报告旧记忆值 9 天 → 就近 7d 档')
eq(nearestSpan(reportLevels, 0), 365, '清理报告旧值 0(全部) → 最大档 365d')
eq(nearestSpan(reportLevels, -12), 1, '清理报告旧值 12 小时 → 就近 1d 档')
eq(nearestSpan(reportLevels, 90), 90, '清理报告 90 天 → 精确命中')
eq(spanLabel(365, 0), { key: 'timeRange.lastNDays', vars: { n: 365 } }, 'plainMaxLabel：末档用普通「最近 N 天」文案（不带「全部保留期」）')
eq(spanLabel(365, 365 * 24), { key: 'timeRange.maxDays', vars: { n: 365 } }, '动态档位末档仍带「全部保留期」文案')

// ---------- 页面头部时间范围文案 ----------
// 小时档位 span 为负值，不得再显示成「近 -12 天」
const fakeT = (key, vars) => key + JSON.stringify(vars === undefined ? {} : vars)
eq(spanRangeText(fakeT, -12, 'page.daysRange'), 'timeRange.lastNHours{"n":12}', '头部文案 12 小时档 → 最近 N 小时')
eq(spanRangeText(fakeT, -1, 'page.daysRange'), 'timeRange.lastNHours{"n":1}', '头部文案 1 小时档 → 最近 N 小时')
eq(spanRangeText(fakeT, 9, 'page.daysRange'), 'page.daysRange{"days":9}', '头部文案 9 天档 → 保持页面原文案')
eq(spanRangeText(fakeT, null, 'page.daysRange'), 'page.daysRange{"days":null}', '头部文案 档位未就绪 → 保持原行为')

// ---------- 档位文案 ----------
eq(spanLabel(-3), { key: 'timeRange.lastNHours', vars: { n: 3 } }, 'label 3 小时')
eq(spanLabel(5), { key: 'timeRange.lastNDays', vars: { n: 5 } }, 'label 5 天')
eq(spanLabel(46, 46 * 24), { key: 'timeRange.maxDays', vars: { n: 46 } }, 'label 最大档(全部保留期)')

// ---------- 配置归一化 ----------
eq(normalizeConfig({ transaction_retention_days: 45, max_span_days: 46, max_span_hours: 1104 }), {
  retentionDays: 45, maxSpanDays: 46, maxSpanHours: 1104, minSpanHours: 1, levels: 10,
}, 'normalize 正常响应')
eq(normalizeConfig(null).maxSpanDays, 365, 'normalize 空响应回落 365 天')
eq(normalizeConfig({ transaction_retention_days: 0, max_span_days: 0 }).maxSpanDays, 365, 'normalize 禁用清理回落 365 天')
eq(normalizeConfig({ max_span_days: 9999 }).maxSpanDays, 365, 'normalize 超大值封顶 365')
eq(normalizeConfig({ transaction_retention_days: 8, max_span_days: 9, max_span_hours: 216 }), {
  retentionDays: 8, maxSpanDays: 9, maxSpanHours: 216, minSpanHours: 1, levels: 10,
}, 'normalize 保留期 8 天响应（/TimeSpanConfigInterface 实际下发值）')

// eslint-disable-next-line no-console
console.log(`\n${pass} passed, ${fail} failed`)
if (fail > 0) process.exit(1)
