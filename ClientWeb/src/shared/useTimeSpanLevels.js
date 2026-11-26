// useTimeSpanLevels：时间跨度动态档位 React hook（20260826）
// 从 shared/ 提供（与 useUserModelOptions 同模式），避免组件文件混导非组件触发
// react(only-export-components) 告警。模块级 60s 缓存，多页面共享一次请求。
import { useEffect, useMemo, useState } from 'react'
import { buildSpanLevels, fetchTimeSpanConfig } from './timeSpan'

// @param {{enabled?: boolean}} [options] enabled=false 时不发起配置请求（页面使用自有固定档位时避免无谓请求）
export function useTimeSpanLevels(options) {
  const enabled = !options || options.enabled !== false
  const [config, setConfig] = useState(null)

  useEffect(() => {
    if (!enabled) return
    let alive = true
    fetchTimeSpanConfig().then((c) => {
      if (alive) setConfig(c)
    })
    return () => { alive = false }
  }, [enabled])

  const levels = useMemo(() => (config ? buildSpanLevels(config.maxSpanHours, config.levels) : []), [config])
  return { levels, loading: enabled && !config, config }
}
