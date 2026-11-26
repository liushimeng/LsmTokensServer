// 时间跨度动态档位（20260826）：与后端 /TimeSpanConfigInterface 配套的纯逻辑工具。
//
// 统一 span 编码（与后端 v2.0.40/2.0.41 约定一致）：
//   span == 0   无限制（旧「全部」，新 UI 不再提供）
//   span  > 0   最近 span 天
//   span  < 0   最近 (-span) 小时
//
// 档位生成：最小 1 小时，最大 transactionRetentionDays + 1 天（≤365 天），
// 共 10 档，从「漂亮值」阶梯等距抽取，首尾固定。确定性算法，可单测。
//
// 运行：node src/shared/timeSpan.test.js（无第三方测试框架）

// 小时级「漂亮值」阶梯（1h ~ 18h）
const HOUR_STEPS = [1, 2, 3, 4, 6, 8, 12, 18]
// 天级「漂亮值」阶梯（1 ~ 365 天，换算为小时）
const DAY_STEPS_HOURS = [1, 2, 3, 4, 5, 7, 10, 14, 21, 30, 45, 60, 75, 90, 120, 150, 180, 270, 365].map((d) => d * 24)

// 默认档位数（产品约定 10 档）
export const DEFAULT_LEVELS = 10
// 配置接口拉取失败时的兜底上限（后端统计天上限 365 天）
export const FALLBACK_MAX_SPAN_HOURS = 365 * 24

// spanToHours 统一 span 编码换算为小时数
export function spanToHours(span) {
  if (span > 0) return span * 24
  if (span < 0) return -span
  return 0
}

// hoursToSpan 把「小时数」编码回统一 span：<24h 用负值（小时），≥24h 优先整天数
export function hoursToSpan(hours) {
  if (hours % 24 === 0 && hours >= 24) return hours / 24
  return -hours
}

// buildSpanLevels 生成动态档位列表。
// maxSpanHours：档位上限（小时）；levels：档数（默认 10，最小 2）。
// 返回 [{ span, hours }]，严格递增；首档 1 小时，末档 maxSpanHours。
//
// 算法：把 [1h, ...候选漂亮值, maxH] 视作一条序列，在序列上等距取 n 个下标
// （round(i*(len-1)/(n-1))），保证档位在整个区间上均匀分布且都是「漂亮值」。
// 候选不足 n-2 个时按几何插值补齐，仍不足时等差兜底。
export function buildSpanLevels(maxSpanHours, levels = DEFAULT_LEVELS) {
  const n = Math.max(2, Math.min(20, Math.floor(levels)))
  const maxH = Math.max(2, Math.floor(maxSpanHours))
  const midCount = n - 2 // 首尾之外的中间档数

  // 候选阶梯：严格位于 (1h, maxH) 开区间内的漂亮值
  const candidates = [...HOUR_STEPS, ...DAY_STEPS_HOURS].filter((v) => v > 1 && v < maxH)

  let picks = []
  if (candidates.length >= midCount) {
    // 首尾纳入序列整体等距抽取
    const seqLen = candidates.length + 2
    for (let i = 1; i <= midCount; i++) {
      const idx = Math.round((i * (seqLen - 1)) / (n - 1)) - 1 // -1：跳过序列首位的 1h
      picks.push(candidates[Math.min(Math.max(idx, 0), candidates.length - 1)])
    }
  } else {
    picks.push(...candidates)
    // 候选不足：按几何插值补齐
    const ratio = Math.pow(maxH, 1 / (n - 1))
    for (let i = 1; i <= midCount && picks.length < midCount; i++) {
      const v = Math.round(Math.pow(ratio, i))
      if (v > 1 && v < maxH && !picks.includes(v)) picks.push(v)
    }
  }

  // 首尾 + 去重 + 排序；若不足 n 档则用等差补齐兜底
  let all = [...new Set([1, ...picks, maxH])].sort((a, b) => a - b)
  if (all.length < n) {
    for (let i = 1; i <= n - 2 && all.length < n; i++) {
      const v = Math.max(2, Math.round((i * maxH) / (n - 1)))
      if (!all.includes(v)) all.push(v)
    }
    all = [...new Set([1, ...all.filter((v) => v > 1 && v < maxH), maxH])].sort((a, b) => a - b)
  }

  return all.map((h) => ({ span: hoursToSpan(h), hours: h }))
}

// buildDaySpanLevels 按天数数组构造档位（{span, hours}）。span 为正值天，与统一编码一致。
// 用于不使用动态档位（retention+1 天上限）的页面，如清理报告页。
export function buildDaySpanLevels(days) {
  return days.map((d) => ({ span: d, hours: d * 24 }))
}

// CLEANUP_REPORT_SPAN_DAYS 清理报告页的时间跨度档位（天）。
//
// 清理报告存于 TAgentHttpTransactionCleanupReport（每天 8 张分表各 1 行），**不受**
// transactionRetentionDays 物理清理（1 年 ≈ 2920 行）。因此报告历史的可查询窗口不应随
// 交易明细保留期收缩：保留期 8 天时若沿用动态档位，上限只有 9 天，运维将看不到
// 9 天之前的清理记录与每日趋势（20261126 阶段DI 修正）。
// 天粒度：报告按「清理日期 + 分表」记录，小时档没有意义。
export const CLEANUP_REPORT_SPAN_DAYS = [1, 3, 7, 14, 30, 60, 90, 180, 365]

// nearestSpan 旧值就近迁移：localStorage / URL 里存的历史档位不在新档位列表时，
// 找时间跨度最接近的档（0/全部 → 最大档）。
export function nearestSpan(levels, raw) {
  const n = parseInt(raw, 10)
  if (!levels || !levels.length) return n || 3
  if (levels.some((l) => l.span === n)) return n
  if (!Number.isFinite(n) || n === 0) return levels[levels.length - 1].span
  let best = levels[0]
  let bestDist = Infinity
  for (const l of levels) {
    const dist = Math.abs(l.hours - spanToHours(n))
    if (dist < bestDist) {
      bestDist = dist
      best = l
    }
  }
  return best.span
}

// spanLabelKey 档位文案：返回 i18n key + 插值（timeRange.* 命名空间，三语统一）
export function spanLabel(span, maxSpanHours) {
  const h = spanToHours(span)
  const isMax = maxSpanHours > 0 && h >= maxSpanHours
  if (h >= 24 && h % 24 === 0) {
    return { key: isMax ? 'timeRange.maxDays' : 'timeRange.lastNDays', vars: { n: h / 24 } }
  }
  return { key: 'timeRange.lastNHours', vars: { n: h } }
}

// spanRangeText 页面头部「时间范围」文案（PageHeader info 行）。
//
// 背景：档位里的小时档 span 为负值（如 -12 = 最近 12 小时）。页面头部原先直接把 span
// 代入「近 {days} 天」，小时档会显示成「近 -12 天」。保留期缩短后档位中约一半是小时档，
// 该问题暴露面明显扩大，故统一在此换算：负值 → 「最近 N 小时」；其余保持页面原有
// 「近 {days} 天」文案（fallbackKey 为页面专属的 *.daysRange，未变动）。
//
// @param {Function} t         i18n 翻译函数 useI18n().t
// @param {number|null} span   统一 span 编码（档位未就绪时为 null，保持原行为）
// @param {string} fallbackKey 页面专属的「近 {days} 天」文案键
export function spanRangeText(t, span, fallbackKey) {
  const n = parseInt(span, 10)
  if (Number.isFinite(n) && n < 0) return t('timeRange.lastNHours', { n: -n })
  return t(fallbackKey, { days: span })
}

// ---- /TimeSpanConfigInterface 配置拉取（模块级缓存 60s，双端同源） ----

let cachedConfig = null
let inflight = null
const CACHE_TTL_MS = 60 * 1000

export function resetTimeSpanConfigCache() {
  cachedConfig = null
  inflight = null
}

// fetchTimeSpanConfig 拉取档位上限配置；失败时返回兜底值（365 天），不抛异常。
// 阶段AY：失败路径不写缓存（避免 60s TTL 内反复兜底），下次调用会立即重试；
// 成功路径正常写入缓存。
export async function fetchTimeSpanConfig(fetchFn) {
  if (cachedConfig && Date.now() - cachedConfig.fetchedAt < CACHE_TTL_MS) {
    return cachedConfig.data
  }
  if (inflight) return inflight
  const doFetch = fetchFn || defaultFetch
  inflight = doFetch()
    .then((data) => {
      const d = normalizeConfig(data)
      cachedConfig = { fetchedAt: Date.now(), data: d }
      return d
    })
    .catch(() => {
      // 兜底：接口不可用（服务重启等）时按 365 天生成档位，不阻塞页面；
      // 不写 cachedConfig，避免 60s 内反复兜底（下次调用会立即重试拉取真实上限）。
      return normalizeConfig(null)
    })
    .finally(() => {
      inflight = null
    })
  return inflight
}

async function defaultFetch() {
  const res = await fetch(baseUrl() + 'TimeSpanConfigInterface', { credentials: 'include' })
  if (!res.ok) throw new Error('HTTP ' + res.status)
  return res.json()
}

function baseUrl() {
  const p = window.location.pathname
  return p.substring(0, p.lastIndexOf('/') + 1)
}

// normalizeConfig 校验响应并推导 maxSpanHours（与后端 timeSpanMaxDays 同规则）
export function normalizeConfig(data) {
  let maxDays = 365
  let retention = 0
  if (data && Number.isFinite(data.max_span_days) && data.max_span_days > 0) {
    maxDays = Math.min(365, Math.floor(data.max_span_days))
  }
  if (data && Number.isFinite(data.transaction_retention_days) && data.transaction_retention_days > 0) {
    retention = Math.floor(data.transaction_retention_days)
  }
  return { retentionDays: retention, maxSpanDays: maxDays, maxSpanHours: maxDays * 24, minSpanHours: 1, levels: DEFAULT_LEVELS }
}
