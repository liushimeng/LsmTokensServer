// 阶段DL：数据清理报告页「分表碎片优化（表重建）」管理端卡片
//
// 仅由 CleanupReport.jsx 在 __APP_ROLE__ === 'manager' 常量门控下挂载，Rollup 死代码
// 消除保证用户端 dist-user 产物不含本组件代码。
// 数据接口：POST /TransactionOptimizeInterface（管理端专用，受 ManagerAuthMiddleware 保护）。

import { useCallback, useEffect, useState } from 'react'
import { post } from '../../shared/api'
import { useI18n } from '../../i18n'
import { liveBytesOf, freeRatioPct, isRebuildCandidate } from './optimizeStats'

function fmtBytes(b) {
  b = Number(b) || 0
  if (b < 1024) return b + ' B'
  if (b < 1024 * 1024) return (b / 1024).toFixed(2) + ' KB'
  if (b < 1024 * 1024 * 1024) return (b / 1024 / 1024).toFixed(2) + ' MB'
  return (b / 1024 / 1024 / 1024).toFixed(2) + ' GB'
}

function fmtTime(v) {
  if (!v) return '-'
  const raw = String(v)
  if (raw.indexOf('0001-01-01') === 0) return '-'
  let d = new Date(raw)
  if (isNaN(d.getTime()) && raw.indexOf(' ') > 0) d = new Date(raw.replace(' ', 'T'))
  if (isNaN(d.getTime())) return '-'
  const p = (x) => String(x).padStart(2, '0')
  return `${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`
}

export default function OptimizeCard() {
  const { t } = useI18n()
  const [st, setSt] = useState(null)
  const [tables, setTables] = useState([])
  const [reports, setReports] = useState([])
  const [msg, setMsg] = useState('')

  const load = useCallback(() => {
    post('TransactionOptimizeInterface', { action: 'state' })
      .then((d) => {
        const payload = (d && d.state) ? d : (d && d.data) || {}
        setSt(payload.state || null)
        setTables(payload.tables || [])
        setReports(payload.reports || [])
      })
      .catch(() => {})
  }, [])

  useEffect(() => {
    load()
  }, [load])

  // 仅当重建运行中时每 10 秒轮询一次；停止或卸载立即清理定时器
  useEffect(() => {
    if (!st || !st.running) return undefined
    const timer = setInterval(load, 10000)
    return () => clearInterval(timer)
  }, [st && st.running, load]) // eslint-disable-line react-hooks/exhaustive-deps

  const triggerRun = async (table) => {
    if (table && !window.confirm(t('cleanup.optConfirm', { table }))) return
    setMsg('')
    try {
      const d = await post('TransactionOptimizeInterface', { action: 'run', table: table || '' })
      const payload = d || {}
      setMsg(payload.message || t('cleanup.optSubmitted', { msg: '' }))
      load()
    } catch (e) {
      setMsg(e.message || String(e))
    }
  }

  const running = !!(st && st.running)

  return (
    <div className="card">
      <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', flexWrap: 'wrap', gap: 8 }}>
        <h3 style={{ margin: 0 }}>{t('cleanup.optTitle')}</h3>
        <button className="btn btn-primary btn-sm" disabled={running} onClick={() => triggerRun('')}>
          {t('cleanup.optRunAllEligible')}
        </button>
      </div>

      {st ? (
        <div style={{ fontSize: 12, color: '#475569', margin: '10px 0', lineHeight: 1.8 }}>
          <div>
            <span className={`status-dot ${st.enabled ? 'status-on' : 'status-off'}`} />
            {st.enabled ? t('cleanup.optEnabled') : t('cleanup.optDisabled')}
            {' · '}
            {running ? (
              <b style={{ color: '#d97706' }}>{t('cleanup.optRunning', { table: st.current_table || '-', sec: Math.round((Number(st.current_elapsed_ms) || 0) / 1000) })}</b>
            ) : (
              <span>{t('cleanup.optIdle')}</span>
            )}
            {st.last_summary ? <span style={{ marginLeft: 12, color: '#64748b' }}>{st.last_summary}</span> : null}
          </div>
          <div>
            {t('cleanup.optPolicy', {
              gb: st.min_free_gb, pct: st.min_free_ratio_pct,
              ws: String(st.window_start_hour).padStart(2, '0'), we: String(st.window_end_hour).padStart(2, '0'),
              cd: st.cooldown_hours,
            })}
          </div>
          <div>{t('cleanup.optDiskFree', { size: fmtBytes(st.disk_free_bytes) })}</div>
          {st.last_error ? <div style={{ color: '#b91c1c' }}>{st.last_error}</div> : null}
        </div>
      ) : null}

      {msg ? <div style={{ fontSize: 12, marginBottom: 10, color: '#0369a1', background: '#f0f9ff', padding: '8px 10px', borderRadius: 8 }}>{msg}</div> : null}

      {tables && tables.length ? (
        <div style={{ overflowX: 'auto' }}>
          <table style={{ width: '100%', borderCollapse: 'collapse', fontSize: 12, marginBottom: 14 }}>
            <thead>
              <tr style={{ textAlign: 'left', color: '#64748b', borderBottom: '1px solid #e5e7eb' }}>
                <th style={{ padding: '6px 8px' }}>{t('cleanup.optTable')}</th>
                <th style={{ padding: '6px 8px' }}>{t('cleanup.optLiveSize')}</th>
                <th style={{ padding: '6px 8px' }}>{t('cleanup.optFreeSize')}</th>
                <th style={{ padding: '6px 8px' }}>{t('cleanup.optFreeRatio')}</th>
                <th style={{ padding: '6px 8px' }}>{t('cleanup.optAction')}</th>
              </tr>
            </thead>
            <tbody>
              {tables.map((e) => {
                const pct = freeRatioPct(e.data_free, liveBytesOf(e))
                const cand = isRebuildCandidate(e, st)
                return (
                  <tr key={e.table_name} style={{ borderBottom: '1px solid #f1f5f9' }}>
                    <td style={{ padding: '6px 8px', fontFamily: 'monospace' }}>{e.table_name}</td>
                    <td style={{ padding: '6px 8px' }}>{e.exists ? fmtBytes(liveBytesOf(e)) : '-'}</td>
                    <td style={{ padding: '6px 8px' }}>{e.exists ? fmtBytes(e.data_free) : '-'}</td>
                    <td style={{ padding: '6px 8px' }}>
                      {e.exists ? `${pct.toFixed(1)}%` : '-'}
                      {cand ? <span style={{ marginLeft: 6, fontSize: 10, background: '#fef3c7', color: '#92400e', borderRadius: 6, padding: '1px 6px' }}>{t('cleanup.optEligibleTag')}</span> : null}
                    </td>
                    <td style={{ padding: '6px 8px' }}>
                      <button className="btn btn-sm" disabled={running || !e.exists} onClick={() => triggerRun(e.table_name)}>
                        {t('cleanup.optRunOne')}
                      </button>
                    </td>
                  </tr>
                )
              })}
            </tbody>
          </table>
        </div>
      ) : null}

      <h4 style={{ fontSize: 13, margin: '6px 0' }}>{t('cleanup.optRecent')}</h4>
      {reports && reports.length ? (
        <div style={{ overflowX: 'auto' }}>
          <table style={{ width: '100%', borderCollapse: 'collapse', fontSize: 12 }}>
            <thead>
              <tr style={{ textAlign: 'left', color: '#64748b', borderBottom: '1px solid #e5e7eb' }}>
                <th style={{ padding: '5px 8px' }}>{t('cleanup.optTime')}</th>
                <th style={{ padding: '5px 8px' }}>{t('cleanup.optTable')}</th>
                <th style={{ padding: '5px 8px' }}>{t('cleanup.optTrigger')}</th>
                <th style={{ padding: '5px 8px' }}>{t('cleanup.optStatus')}</th>
                <th style={{ padding: '5px 8px' }}>{t('cleanup.optReclaimed')}</th>
                <th style={{ padding: '5px 8px' }}>{t('cleanup.optDuration')}</th>
              </tr>
            </thead>
            <tbody>
              {reports.map((r) => (
                <tr key={r.id} style={{ borderBottom: '1px solid #f1f5f9' }}>
                  <td style={{ padding: '5px 8px' }}>{fmtTime(r.created_at)}</td>
                  <td style={{ padding: '5px 8px', fontFamily: 'monospace' }}>{r.table_name}</td>
                  <td style={{ padding: '5px 8px' }}>{r.trigger_type === 'manual' ? t('cleanup.optManual') : t('cleanup.optAuto')}</td>
                  <td style={{ padding: '5px 8px', color: r.status === 'success' ? '#059669' : '#dc2626' }}>{r.status}</td>
                  <td style={{ padding: '5px 8px' }}>{fmtBytes(r.reclaimed_bytes)}</td>
                  <td style={{ padding: '5px 8px', color: r.error_msg ? '#b91c1c' : '#475569', wordBreak: 'break-all' }}>
                    {r.error_msg ? r.error_msg : `${Math.round((Number(r.duration_ms) || 0) / 1000)}s`}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      ) : (
        <div style={{ fontSize: 12, color: '#94a3b8' }}>{t('cleanup.optNoHistory')}</div>
      )}
    </div>
  )
}
