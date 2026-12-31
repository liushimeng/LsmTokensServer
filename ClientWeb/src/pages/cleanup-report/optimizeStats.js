// 阶段DL：CleanupReport 分表碎片优化卡片纯函数（无框架依赖，node 可直接自检）

export function liveBytesOf(e) {
  if (!e) return 0
  return (Number(e.data_bytes) || 0) + (Number(e.index_bytes) || 0)
}

// 空洞占比（0~100），分母 0 安全返回 0
export function freeRatioPct(freeBytes, liveBytes) {
  const free = Number(freeBytes) || 0
  const total = free + (Number(liveBytes) || 0)
  if (total <= 0 || free <= 0) return 0
  return (free * 100) / total
}

// 前端高亮提示：与后端自动阈值口径一致（仅提示展示，真实判定以后端为准）
export function isRebuildCandidate(e, st) {
  if (!e || !e.exists || !st) return false
  const minFreeBytes = (Number(st.min_free_gb) || 0) * 1024 * 1024 * 1024
  const minPct = Number(st.min_free_ratio_pct) || 0
  const free = Number(e.data_free) || 0
  return free >= minFreeBytes && freeRatioPct(free, liveBytesOf(e)) >= minPct
}
