import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { post } from '../shared/api'
import { retryGet } from '../shared/retry'
import { isAdminRole } from '../shared/auth'
import DataTable from '../components/DataTable'
import Modal from '../components/Modal'
import CollapsibleList from '../components/CollapsibleList'
import OrderButtons from '../components/OrderButtons'
import { moveItem, isFirst } from '../shared/listOrder'
import TimeRangeSelector from '../components/TimeRangeSelector'
import Skeleton from '../components/Skeleton'
import EmptyState from '../components/EmptyState'
import { usePersistedSpan } from '../shared/useListMemory'
import { useI18n } from '../i18n'
import { useConfirm } from '../components/ConfirmModal'
import PageHeader from '../components/PageHeader'

// 折叠/分页 localStorage 工具（带容错）
const safeGet = (k) => { try { return window.localStorage.getItem(k) } catch { return null } }
const safeSet = (k, v) => { try { window.localStorage.setItem(k, v) } catch { /* 忽略 */ } }
// 分页选项：精简为 10/20/50/100，默认 50。localStorage 中旧值（如 30）由 PAGE_SIZES.includes 校验后自动回落。
const PAGE_SIZES = [10, 20, 50, 100]
const DEFAULT_PAGE_SIZE = 50

// 智能路由管理（管理端）：AIRouteManageInterface（POST JSON {action:...}）
// action: list / list_models / list_endpoints / add / update / delete / batch_delete / batch_update / batch_stats
// 用户端（29001）：UserAIRouteInterface（action: list / list_endpoints / count_record_by_protocol /
// batch_count_record_by_protocol / update），仅限本人路由的受限编辑，无新增/删除/批量。

const protocolName = (t) => (parseInt(t, 10) === 1 ? 'Anthropic' : 'OpenAI')
const protocolSlug = (t) => (parseInt(t, 10) === 1 ? 'anthropic' : 'openai')
// 源站算法：1=协议直连（同协议）2=协议转换器（异协议）
const epAlgoForProtocol = (ep, routeProtocol) => (parseInt(ep.protocol_type, 10) === parseInt(routeProtocol, 10) ? 1 : 2)
const epAlgoValid = (ep, routeProtocol, algo) => {
  if (!ep || !routeProtocol) return true
  const same = parseInt(ep.protocol_type, 10) === parseInt(routeProtocol, 10)
  return algo === 1 ? same : !same
}

function emptyForm() {
  return {
    id: 0, user_id: '', user_model_id: '', protocol_type: '',
    algorithm_strategy_type: 1,
    endpoints: [], // [{id, algorithm_type, in_route_status}]
  }
}

export default function AIRouteManage() {
  const { t } = useI18n()
  const sysConfirm = useConfirm()
  const isAdmin = __APP_ROLE__ === 'manager' ? isAdminRole() : false // 用户端走 UserAIRouteInterface（本人路由 + 受限编辑，构建期裁剪管理分支）
  const [routes, setRoutes] = useState([])
  const [users, setUsers] = useState([])
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState('')
  const [selected, setSelected] = useState(new Set())
  const [form, setForm] = useState(null) // 编辑/新增表单
  const [formModels, setFormModels] = useState([])
  const [formEndpoints, setFormEndpoints] = useState([])
  const [userRoutes, setUserRoutes] = useState([])
  const [saving, setSaving] = useState(false)
  const [formError, setFormError] = useState('')
  // 阶段CS：时间跨度记忆（localStorage `lsm:airoute:span:{role}`，角色隔离；F5 刷新不丢档位，span 负值=小时）
  const { days, setDays, levels, levelsLoading } = usePersistedSpan('airoute', isAdmin, 3)
  const [stats, setStats] = useState({}) // route_id -> {anthropic_count, openai_count}
  const [statsError, setStatsError] = useState('') // 时间跨度统计查询失败提示（20261126：不再静默吞错）
  const statsSeqRef = useRef(0) // 统计请求序号：快速连续切换档位时丢弃过期响应
  const [batchEditOpen, setBatchEditOpen] = useState(false) // 批量编辑路由弹窗（追加/删除源站）
  // v2.0.x：批量编辑弹窗仅管理端使用。动态 import 经 __APP_ROLE__ === 'manager' 常量门控，
  // 静态替换后用户端 dist-user 中应无 BatchEditModal 代码（构建后 grep 复验）。
  const [BatchEditModalComp, setBatchEditModalComp] = useState(null)
  useEffect(() => {
    if (__APP_ROLE__ === 'manager' && !BatchEditModalComp) {
      import('../components/BatchEditModal').then((m) => setBatchEditModalComp(() => m.default))
    }
  }, [BatchEditModalComp])

  // 算法名称/描述（需 t() 内联，因为含变量）
  const ALGO_NAMES = { 1: t('aiRouteManage.algoDesignated'), 2: t('aiRouteManage.algoStable'), 3: t('aiRouteManage.algoEconomic') }
  const ALGO_DESC = {
    1: t('aiRouteManage.algoDirectDesc'),
    2: t('aiRouteManage.algoStableDesc'),
    3: t('aiRouteManage.algoEconomicDesc'),
  }

  // 天数标签（需 t() 内联，因为含变量）

  // 折叠/展开状态（按角色隔离 localStorage）
  const collapseKey = `lsm:airoute:collapsed:${isAdmin ? 'manager' : 'user'}`
  const [collapsedIds, setCollapsedIds] = useState(() => {
    try { const raw = safeGet(collapseKey); return new Set(raw ? JSON.parse(raw) : []) } catch { return new Set() }
  })
  const toggleCollapse = (id) => {
    setCollapsedIds((prev) => {
      const next = new Set(prev)
      next.has(id) ? next.delete(id) : next.add(id)
      safeSet(collapseKey, JSON.stringify([...next]))
      return next
    })
  }

  // 分页状态（按角色隔离 localStorage）
  const pageKey = `lsm:airoute:page:${isAdmin ? 'manager' : 'user'}`
  const [page, setPage] = useState(() => {
    try { const raw = safeGet(pageKey); if (raw) { const s = JSON.parse(raw); if (s && s.page > 0) return s.page } } catch { /* 忽略 */ }
    return 1
  })
  const [pageSize, setPageSize] = useState(() => {
    try { const raw = safeGet(pageKey); if (raw) { const s = JSON.parse(raw); if (s && PAGE_SIZES.includes(s.pageSize)) return s.pageSize } } catch { /* 忽略 */ }
    return DEFAULT_PAGE_SIZE
  })
  useEffect(() => { safeSet(pageKey, JSON.stringify({ page, pageSize })) }, [page, pageSize, pageKey])

  const loadRoutes = useCallback(() => {
    setLoading(true)
    setError('')
    // 阶段BZ：长查询自动 retry（800ms / 1600ms 指数退避，最多 2 次）。
    // 配合后端 ctx=300s 中间件，shard_00 133GB 首屏不再 5s 即超时被踢回。
    retryGet(isAdmin ? 'AIRouteManageInterface' : 'UserAIRouteInterface',
      { method: 'POST', body: { action: 'list' } },
      { maxRetries: 2, baseMs: 800, factor: 2 })
      .then((d) => { setRoutes((d && d.data) || []) })
      .catch((e) => setError(e.message || t('common.retryFailed')))
      .finally(() => setLoading(false))
  }, [isAdmin, t])

  useEffect(() => { loadRoutes() }, [loadRoutes])

  // 用户下拉数据（UserManageInterface list，仅管理端 mux 存在）
  useEffect(() => {
    if (!isAdmin) return
    post('UserManageInterface', { action: 'list' })
      .then((d) => setUsers((d && d.data) || []))
      .catch(() => {})
  }, [isAdmin])

  // 时间跨度统计：管理端 batch_stats 批量聚合；用户端 count_record_by_protocol 按模型逐条
  useEffect(() => {
    if (days === null) return // 等待动态档位加载
    if (!routes.length) { setStats({}); setStatsError(''); return }
    const seq = ++statsSeqRef.current
    if (isAdmin) {
      const items = routes
        .filter((r) => r.user_name && r.model_name)
        .map((r) => ({
          route_id: r.id,
          protocol_type: r.protocol_type || 0,
          days,
          key: { user_name: r.user_name, model_name: r.model_name, protocol_type: r.protocol_type || 0 },
        }))
      if (!items.length) return
      // 阶段BZ：管理端 batch_stats 走 retryGet（同 post 语义）。
      retryGet('AIRouteManageInterface',
        { method: 'POST', body: { action: 'batch_stats', batch_items: items } },
        { maxRetries: 2, baseMs: 1000, factor: 2 })
        .then((d) => { if (seq === statsSeqRef.current) { setStats((d && d.data) || {}); setStatsError('') } })
        .catch((e) => { if (seq === statsSeqRef.current) { setStats({}); setStatsError((e && e.message) || String(e)) } })
    } else {
      // 阶段DI（20261126）：用户端改为一次批量请求（服务端按 JWT 用户枚举本人全部路由）。
      // 旧实现每个模型一个 count_record_by_protocol：20 个模型 = 20 请求 / 次档位切换，
      // 而用户端限流 100 次/分钟/IP —— 连续切换几次时间档位即被 429 拦截且被静默吞掉，
      // 表格里的统计停留在旧档位、表头却已显示新档位。
      const toCounts = (it) => ({ anthropic_count: (it && it.anthropic) || 0, openai_count: (it && it.openai) || 0 })
      retryGet('UserAIRouteInterface',
        { method: 'POST', body: { action: 'batch_count_record_by_protocol', days } },
        { maxRetries: 2, baseMs: 800, factor: 2 })
        .then((d) => {
          if (seq !== statsSeqRef.current) return
          const s = (d && d.stats) || {}
          const next = {}
          routes.forEach((r) => { if (s[String(r.id)]) next[r.id] = toCounts(s[String(r.id)]) })
          setStats(next)
          setStatsError('')
        })
        .catch((e) => { if (seq === statsSeqRef.current) { setStats({}); setStatsError((e && e.message) || String(e)) } })
    }
  }, [routes, days, isAdmin])

  // 选择用户后联动加载：模型列表 / 源站列表 / 该用户已有路由（用于协议占用判断）
  const onUserChange = async (userId) => {
    setForm((f) => ({ ...f, user_id: userId, user_model_id: '', protocol_type: '', endpoints: [] }))
    if (!userId) { setFormModels([]); setFormEndpoints([]); setUserRoutes([]); return }
    // 阶段BZ：改 Promise.all → Promise.allSettled，单条失败不影响其他；
    // 并把 post → retryGet，三条都受超时/网络错误重试保护。
    const [m, e, r] = await Promise.allSettled([
      retryGet('AIRouteManageInterface',
        { method: 'POST', body: { action: 'list_models', user_id: parseInt(userId, 10) } },
        { maxRetries: 1, baseMs: 600 }),
      retryGet('AIRouteManageInterface',
        { method: 'POST', body: { action: 'list_endpoints', user_id: parseInt(userId, 10) } },
        { maxRetries: 1, baseMs: 600 }),
      retryGet('AIRouteManageInterface',
        { method: 'POST', body: { action: 'list', user_id: parseInt(userId, 10) } },
        { maxRetries: 1, baseMs: 600 }),
    ])
    setFormModels(m.status === 'fulfilled' ? ((m.value && m.value.data) || []) : [])
    setFormEndpoints(e.status === 'fulfilled' ? ((e.value && e.value.data) || []) : [])
    setUserRoutes(r.status === 'fulfilled' ? ((r.value && r.value.data) || []) : [])
    const failed = [m, e, r].filter((x) => x.status === 'rejected')
    if (failed.length) {
      // 局部提示，不打断弹窗（用户可继续编辑其它字段）
      setFormError(failed.map((f) => f.reason && f.reason.message).filter(Boolean).join('；'))
    }
  }

  // 某模型下可选协议（已配满则只保留编辑中的协议）
  const protocolOptions = () => {
    if (!form.user_model_id) return []
    const rs = userRoutes.filter((r) => r.user_model_id == form.user_model_id) // eslint-disable-line eqeqeq
    const hasA = rs.some((r) => r.protocol_type == 1) // eslint-disable-line eqeqeq
    const hasO = rs.some((r) => r.protocol_type == 2) // eslint-disable-line eqeqeq
    const editing = form.id ? routes.find((r) => r.id === form.id) : null
    const opts = []
    if (!hasA || (editing && editing.protocol_type == 1)) opts.push(1) // eslint-disable-line eqeqeq
    if (!hasO || (editing && editing.protocol_type == 2)) opts.push(2) // eslint-disable-line eqeqeq
    return opts
  }

  const openAdd = () => {
    setFormModels([]); setFormEndpoints([]); setUserRoutes([])
    setFormError('')
    setForm(emptyForm())
  }

  const openEdit = async (route) => {
    setFormError('')
    const ids = (route.dst_endpoint_id_list || '').split(',').map((s) => parseInt(s.trim(), 10)).filter((n) => !isNaN(n))
    const algos = (route.dst_endpoint_algorithm_type_list || '').split(',').map((s) => parseInt(s.trim(), 10)).filter((n) => n === 1 || n === 2)
    const statusLookup = {}
    ;(route.endpoint_list || []).forEach((e) => { statusLookup[e.id] = e.in_route_status })
    if (isAdmin) {
      await onUserChange(route.user_id)
    } else {
      // 用户端：源站下拉走 UserAIRouteInterface list_endpoints（本人源站）
      try {
        const e = await post('UserAIRouteInterface', { action: 'list_endpoints' })
        setFormEndpoints((e && e.data) || [])
      } catch (err) { setError(err.message); return }
    }
    setForm({
      id: route.id,
      user_id: route.user_id,
      user_model_id: route.user_model_id,
      protocol_type: route.protocol_type,
      algorithm_strategy_type: route.algorithm_strategy_type || 1,
      endpoints: ids.map((id, i) => ({
        id,
        algorithm_type: algos[i] || 1,
        in_route_status: statusLookup[id] === 0 ? 0 : 1,
      })),
    })
  }

  const addEndpoint = (epId) => {
    if (!epId) { alert(t('aiRouteManage.pleaseSelectEndpointFirst')); return }
    if (form.endpoints.some((x) => x.id === epId)) { alert(t('aiRouteManage.endpointAlreadyAdded')); return }
    const ep = formEndpoints.find((e) => e.id == epId) // eslint-disable-line eqeqeq
    setForm({ ...form, endpoints: [...form.endpoints, { id: epId, algorithm_type: epAlgoForProtocol(ep, form.protocol_type), in_route_status: 1 }] })
  }
  const removeEndpoint = (epId) => setForm({ ...form, endpoints: form.endpoints.filter((x) => x.id !== epId) })
  // 顺序调整（阶段CO）：目标下标由 OrderButtons 给出 —— 0=置顶、i-1=上移、i+1=下移、length-1=置底。
  // 列表下标即优先级：下标 0 最高，保存时同时作为主源站 dst_endpoint_id，
  // 稳定型/经济型算法失败切换时由后端把第 0 个滚动到末尾（models/mysql_http_ai_route_manage.go）。
  // 搬移收敛到 shared/listOrder.moveItem（纯函数、返回新数组、越界钳制），可单测。
  const reorderEndpoint = (from, to) => {
    setForm((f) => (f ? { ...f, endpoints: moveItem(f.endpoints, from, to) } : f))
  }
  const setEpAlgo = (idx, algo) => {
    const ep = formEndpoints.find((e) => e.id == form.endpoints[idx].id) // eslint-disable-line eqeqeq
    if (!epAlgoValid(ep, form.protocol_type, algo)) {
      alert(algo === 1 ? t('aiRouteManage.directProtocolMismatch') : t('aiRouteManage.converterProtocolMismatch'))
      return
    }
    const next = form.endpoints.slice()
    next[idx] = { ...next[idx], algorithm_type: algo }
    setForm({ ...form, endpoints: next })
  }
  const toggleEpStatus = (idx) => {
    const next = form.endpoints.slice()
    next[idx] = { ...next[idx], in_route_status: next[idx].in_route_status === 0 ? 1 : 0 }
    setForm({ ...form, endpoints: next })
  }

  const save = async () => {
    const editing = form.id ? routes.find((r) => r.id === form.id) : null
    const userId = editing ? editing.user_id : parseInt(form.user_id, 10) || 0
    const modelId = editing ? editing.user_model_id : parseInt(form.user_model_id, 10) || 0
    const protocolType = editing ? editing.protocol_type : parseInt(form.protocol_type, 10) || 0
    if (!isAdmin && (!editing || !editing.user_model_id || !editing.protocol_type)) { setFormError(t('aiRouteManage.routeInfoIncomplete')); return }
    if (!userId || !modelId || !protocolType) { setFormError(t('aiRouteManage.pleaseSelectUserModelProtocol')); return }
    if (!form.endpoints.length) { setFormError(t('aiRouteManage.pleaseSelectAtLeastOneEndpoint')); return }
    setSaving(true)
    setFormError('')
    try {
      if (!isAdmin) {
        // 用户端受限更新：仅允许调整源站列表（顺序/直连转换/启用禁用）与算法策略
        await post('UserAIRouteInterface', {
          action: 'update',
          id: form.id,
          dst_endpoint_id: form.endpoints[0].id,
          dst_endpoint_id_list: form.endpoints.map((x) => x.id).join(','),
          dst_endpoint_id_status_list: form.endpoints.map((x) => x.in_route_status).join(','),
          dst_endpoint_algorithm_type_list: form.endpoints.map((x) => x.algorithm_type).join(','),
          algorithm_strategy_type: parseInt(form.algorithm_strategy_type, 10) || 1,
        })
        setForm(null)
        loadRoutes()
        return
      }
      await post('AIRouteManageInterface', {
        action: form.id ? 'update' : 'add',
        id: form.id || 0,
        user_id: userId,
        user_model_id: modelId,
        protocol_type: protocolType,
        dst_endpoint_id: form.endpoints[0].id,
        dst_endpoint_id_list: form.endpoints.map((x) => x.id).join(','),
        dst_endpoint_id_status_list: form.endpoints.map((x) => x.in_route_status).join(','),
        dst_endpoint_algorithm_type_list: form.endpoints.map((x) => x.algorithm_type).join(','),
        algorithm_strategy_type: parseInt(form.algorithm_strategy_type, 10) || 1,
      })
      setForm(null)
      loadRoutes()
    } catch (e) { setFormError(e.message) } finally { setSaving(false) }
  }

  const deleteItem = async (route) => {
    if (!(await sysConfirm(t('aiRouteManage.deleteRouteConfirm', { userName: route.user_name || '', modelName: route.model_name || '' })))) return
    try {
      await post('AIRouteManageInterface', { action: 'delete', id: route.id })
      loadRoutes()
    } catch (e) { alert(e.message) }
  }

  const batchDelete = async () => {
    const ids = [...selected]
    if (!ids.length) { alert(t('aiRouteManage.pleaseSelectRouteToDelete')); return }
    if (!(await sysConfirm(t('aiRouteManage.deleteSelectedConfirm', { count: ids.length })))) return
    try {
      await post('AIRouteManageInterface', { action: 'batch_delete', ids })
      setSelected(new Set())
      loadRoutes()
    } catch (e) { alert(e.message) }
  }

  const batchUpdateAlgo = () => {
    const ids = [...selected]
    if (!ids.length) { alert(t('aiRouteManage.pleaseSelectRouteToEdit')); return }
    setBatchEditOpen(true)
  }

  const toggleSelect = (id) => {
    const next = new Set(selected)
    if (next.has(id)) next.delete(id); else next.add(id)
    setSelected(next)
  }

  // 将 route.endpoint_list 转换为 CollapsibleList 所需的 items
  const toEpItems = (list) => (list || []).map((ep) => ({
    id: ep.id,
    off: ep.in_route_status === 0,
    text: `${ep.platform_name} / ${ep.model_name}${ep.algorithm_name ? ' · ' + ep.algorithm_name : ''}`,
  }))

  // 展开态：完整多行 chip 列表
  const renderEpList = (route) => {
    const list = route.endpoint_list || []
    if (!list.length) return <span style={{ color: '#999', fontStyle: 'italic' }}>{t('aiRouteManage.noSelectedEndpoints')}</span>
    return <CollapsibleList items={toEpItems(list)} mode="multi" maxLines={6} />
  }

  // 折叠摘要：首条 + 数量 + 悬停 tooltip 全部
  const renderEpListPreview = (route) => {
    const list = route.endpoint_list || []
    if (!list.length) return <span style={{ color: '#999', fontStyle: 'italic' }}>{t('aiRouteManage.noSelectedEndpoints')}</span>
    return <CollapsibleList items={toEpItems(list)} mode="single" />
  }

  // 折叠摘要行：紧凑单行布局。显示 ID / 用户（管理端） / 模型 / 协议 / 算法策略 /
  // 源站摘要 / 汇总统计 / 最后成功记录 / 最后失败记录；操作列内容折叠态隐藏，
  // 仅在展开态恢复，避免折叠行过度拥挤。
  const renderAlgoTag = (route) => {
    const v = route.algorithm_strategy_type || 1
    const label = ALGO_NAMES[v] || '-'
    return <span className={`algo-badge algo-${v}`} title={label}>{label}</span>
  }

  const renderCollapsedStats = (route) => {
    const s = stats[route.id]
    if (!s) return <span className="collapsed-stat" style={{ color: '#999' }}>—</span>
    const a = s.anthropic_count || 0
    const o = s.openai_count || 0
    if (!a && !o) return <span className="collapsed-stat" style={{ color: '#999' }}>—</span>
    return (
      <span className="collapsed-stat">
        {a > 0 ? <span className="a">A:{a}</span> : null}
        {a > 0 && o > 0 ? <span style={{ color: '#c0c4cc', margin: '0 3px' }}>/</span> : null}
        {o > 0 ? <span className="o">O:{o}</span> : null}
      </span>
    )
  }

  const renderCollapsedLast = (route, kind) => {
    const failed = kind === 'success' ? route.last_success_failed : route.last_failure_failed
    const has = kind === 'success' ? route.last_success_has_record : route.last_failure_has_record
    if (failed) return <span className={`collapsed-last ${kind}`}><b>{t('aiRouteManage.queryFailed')}</b></span>
    if (!has) return <span className={`collapsed-last ${kind}`} style={{ color: '#999' }}>—</span>
    const status = (kind === 'success' ? route.last_success_status : route.last_failure_status) || t('aiRouteManage.transferError')
    const time = kind === 'success' ? route.last_success_at_text : route.last_failure_at_text
    return (
      <span className={`collapsed-last ${kind}`} title={`${status} · ${time}`}>
        <b>{status}</b>
        <span>{time}</span>
      </span>
    )
  }

  const renderCollapsedRow = (route, onToggle) => {
    return (
      <div className="collapsed-summary" onClick={onToggle}>
        <button type="button" className="collapse-btn" aria-label={t('common.expand')}>▶</button>
        <span className="collapsed-id">#{route.id}</span>
        {isAdmin && route.user_name ? <span className="collapsed-user" title={route.user_name}>{route.user_name}</span> : null}
        <span className="collapsed-model" title={route.model_name}>{route.model_name}</span>
        <span className={`protocol-badge protocol-${protocolSlug(route.protocol_type)}`}>{protocolName(route.protocol_type)}</span>
        {renderAlgoTag(route)}
        <span className="collapsed-endpoints">
          {renderEpListPreview(route)}
        </span>
        {renderCollapsedStats(route)}
        {renderCollapsedLast(route, 'success')}
        {renderCollapsedLast(route, 'failure')}
        <span className="collapsed-actions">
          <button className="btn btn-sm btn-primary" onClick={(e) => { e.stopPropagation(); openEdit(route) }}>{t('aiRouteManage.editRoute')}</button>
          {isAdmin ? <button className="btn btn-sm btn-danger" onClick={(e) => { e.stopPropagation(); deleteItem(route) }}>{t('aiRouteManage.deleteRoute')}</button> : null}
        </span>
      </div>
    )
  }

  const renderLastRecord = (route, kind) => {
    const failed = kind === 'success' ? route.last_success_failed : route.last_failure_failed
    const has = kind === 'success' ? route.last_success_has_record : route.last_failure_has_record
    if (failed) return <span style={{ color: '#c0392b', fontWeight: 600 }}>{t('aiRouteManage.queryFailed')}</span>
    if (!has) return <span style={{ color: '#999', fontStyle: 'italic' }}>{kind === 'success' ? t('aiRouteManage.noSuccessRecord') : t('aiRouteManage.noFailureRecord')}</span>
    const status = (kind === 'success' ? route.last_success_status : route.last_failure_status) || t('aiRouteManage.transferError')
    const time = kind === 'success' ? route.last_success_at_text : route.last_failure_at_text
    const model = kind === 'success' ? route.last_success_dst_model_name : route.last_failure_dst_model_name
    return (
      <span className="last-record-cell">
        <b style={{ color: kind === 'success' ? '#155724' : '#721c24' }}>{status}</b>
        <span>{time}</span>
        {model ? <span style={{ color: '#0c4a8f' }}>{model}</span> : null}
      </span>
    )
  }

  const columns = [
    ...(isAdmin ? [{
      key: 'checkbox', title: (
        <input type="checkbox" title={t('aiRouteManage.selectAll')}
          checked={routes.length > 0 && selected.size >= routes.length}
          onChange={(e) => setSelected(e.target.checked ? new Set(routes.map((r) => r.id)) : new Set())} />
      ), width: 36,
      render: (_, r) => <input type="checkbox" checked={selected.has(r.id)} onChange={() => toggleSelect(r.id)} />,
    }] : []),
    { key: 'id', title: t('aiRouteManage.id'), width: 60, sortable: true },
    ...(isAdmin ? [{ key: 'user_name', title: t('aiRouteManage.belongUser'), sortable: true }] : []),
    { key: 'model_name', title: t('aiRouteManage.modelName'), sortable: true },
    { key: 'endpoints', title: t('aiRouteManage.targetList'), render: (_, r) => renderEpList(r) },
    { key: 'protocol_type', title: t('aiRouteManage.protocol'), render: (v) => (
      <span className={`protocol-badge protocol-${protocolSlug(v)}`}>{protocolName(v)}</span>
    ) },
    { key: 'algorithm_name', title: t('aiRouteManage.algoStrategy'), render: (v, r) => v || ALGO_NAMES[r.algorithm_strategy_type] || '-' },
    {
      key: 'stats', title: (
        <span>
          {t('aiRouteManage.summaryStats')}{' '}
          {/* 阶段BZ：levels 尚未到达时不再 disabled（用户看不出还能点击），
              而是显示一个微缩骨架，提示「档位加载中」。 */}
          {levelsLoading && !levels.length ? (
            <span className="inline-skeleton" style={{ display: 'inline-block', width: 110, height: 22, verticalAlign: 'middle' }} />
          ) : (
            <TimeRangeSelector span={days ?? 3} onChange={setDays} levels={levels} loading={false} style={{ fontSize: 12 }} />
          )}
        </span>
      ),
      render: (_, r) => {
        const s = stats[r.id]
        if (!s) return <span style={{ color: '#999' }}>-</span>
        const a = s.anthropic_count || 0
        const o = s.openai_count || 0
        if (!a && !o) return <span style={{ color: '#999' }}>-</span>
        return (
          <span>
            {a > 0 ? <b style={{ color: '#6f42c1' }}>A:{a}</b> : null}
            {a > 0 && o > 0 ? <span style={{ color: '#c0c4cc' }}> / </span> : null}
            {o > 0 ? <b style={{ color: '#28a745' }}>O:{o}</b> : null}
          </span>
        )
      },
    },
    { key: 'last_success', title: t('aiRouteManage.lastSuccessRecord'), render: (_, r) => renderLastRecord(r, 'success') },
    { key: 'last_failure', title: t('aiRouteManage.lastFailureRecord'), render: (_, r) => renderLastRecord(r, 'failure') },
    {
      key: 'actions', title: t('aiRouteManage.operation'), width: 92,
      render: (_, r) => (
        <span className="op-btns op-btns-col">
          <button className="btn btn-sm btn-primary" onClick={() => openEdit(r)}>{t('aiRouteManage.editRoute')}</button>
          <a className="btn btn-sm btn-success" href={`#/ChatAnalysis?user_name=${encodeURIComponent(r.user_name || '')}&model_name=${encodeURIComponent(r.model_name || '')}`}>{t('aiRouteManage.dialogAnalysis')}</a>
          {isAdmin ? <button className="btn btn-sm btn-danger" onClick={() => deleteItem(r)}>{t('aiRouteManage.deleteRoute')}</button> : null}
        </span>
      ),
    },
  ]

  // 分页计算
  const totalPages = Math.max(1, Math.ceil(routes.length / pageSize))
  const safePage = Math.min(page, totalPages)
  const pagedRoutes = useMemo(() => {
    const start = (safePage - 1) * pageSize
    return routes.slice(start, start + pageSize)
  }, [routes, safePage, pageSize])

  return (
    <div className="page">
      <PageHeader icon="🧭" title={t('aiRouteManage.title')}
        breadcrumb={[t('nav.userRoute'), t('nav.aiRouteManage')]}
        info={[
          <span key="total">{t('aiRouteManage.totalCount', { count: routes.length }) || `共 ${routes.length} 条路由`}</span>,
          selected.size > 0 ? <span key="selected">{t('aiRouteManage.selected', { count: selected.size })}</span> : null,
        ]}
        actions={<>
          <button className="btn" onClick={loadRoutes}>{t('aiRouteManage.refresh')}</button>
          {isAdmin ? <button className="btn btn-primary" onClick={openAdd}>+ {t('aiRouteManage.addRoute')}</button> : null}
        </>}
      />
      {!isAdmin ? <div style={{ color: '#888', fontSize: 13, marginBottom: 12 }}>{t('aiRouteManage.userMode')}</div> : null}
      {selected.size > 0 ? (
        <div className="toolbar">
          <span>{t('aiRouteManage.selected', { count: selected.size })}</span>
          {isAdmin ? <button className="btn btn-sm" onClick={batchUpdateAlgo}>{t('aiRouteManage.batchEditAlgo')}</button> : null}
          {isAdmin ? <button className="btn btn-sm btn-danger" onClick={batchDelete}>{t('aiRouteManage.batchDelete')}</button> : null}
          <button className="btn btn-sm" onClick={() => setSelected(new Set())}>{t('aiRouteManage.cancelSelection')}</button>
        </div>
      ) : null}
      {error ? <div className="alert alert-error">{error}</div> : null}
      {/* 20261126：时间跨度统计查询失败不再静默吞掉（否则表格显示「-」或停留在旧档位，
          与表头档位不一致而被误读为「真的 0 条」）。 */}
      {statsError ? <div className="alert alert-error">{t('aiRouteManage.statsLoadFailed', { error: statsError })}</div> : null}
      <div className="card">
        {/* 阶段BZ：首屏未加载完显示骨架屏；加载失败时显示 EmptyState + 重试按钮，
            避免「请求超时，服务可能正在重启」无限 reload 死循环。 */}
        {loading ? (
          <Skeleton preset="table" rows={6} hint={t('aiRouteManage.loadingRoutes')} />
        ) : routes.length === 0 && error ? (
          <EmptyState
            icon="⚠️"
            title={t('aiRouteManage.loadFailedTitle')}
            hint={t('aiRouteManage.loadFailedHint')}
            warning={error}
            onRetry={loadRoutes}
            retryDisabled={loading}
            retryLabel={t('aiRouteManage.reloadList')}
          />
        ) : (
          <DataTable columns={columns} rows={pagedRoutes} loading={false} empty={t('aiRouteManage.noRoutesConfig')} rowKey="id"
            rowClass={(r) => 'row-protocol-' + protocolSlug(r.protocol_type)}
            collapsible collapsedIds={collapsedIds} onToggleCollapse={toggleCollapse}
            renderCollapsedRow={renderCollapsedRow}
            sortStorageKey={`lsm:airoute:sort:${isAdmin ? 'manager' : 'user'}`} />
        )}
        <div className="pager">
          <span>{t('aiRouteManage.totalPages', { total: routes.length, page: safePage, pages: totalPages })}</span>
          <select value={pageSize} onChange={(e) => { setPageSize(parseInt(e.target.value, 10)); setPage(1) }}>
            {PAGE_SIZES.map((n) => <option key={n} value={n}>{n}</option>)}
          </select>
          <button className="btn btn-sm" disabled={safePage <= 1} onClick={() => setPage((p) => Math.max(1, p - 1))}>{t('aiRouteManage.prevPage')}</button>
          <button className="btn btn-sm" disabled={safePage >= totalPages} onClick={() => setPage((p) => Math.min(totalPages, p + 1))}>{t('aiRouteManage.nextPage')}</button>
        </div>
      </div>

      {form ? (
        <Modal
          title={form.id ? t('aiRouteManage.editRoute') : t('aiRouteManage.addRoute')}
          // 阶段CO：行内新增「置顶/置底」后按钮变多，760 会把源站名称挤到换行、按钮簇变形 → 加宽 200px。
          // Modal 的 width 是 maxWidth（.modal-box 为 width:100%），窄屏自动回落、≤600px 由 CSS 转全屏。
          width={960}
          onClose={() => setForm(null)}
          closeOnOverlayClick={false}
          footer={
            <>
              <button className="btn" onClick={() => setForm(null)}>{t('aiRouteManage.cancel')}</button>
              <button className="btn btn-primary" disabled={saving} onClick={save}>{t('aiRouteManage.save')}</button>
            </>
          }
        >
          {formError ? <div className="alert alert-error">{formError}</div> : null}
          {!isAdmin ? (
            <dl className="kv" style={{ marginBottom: 10 }}>
              <dt>{t('aiRouteManage.model')}</dt><dd><b>{form.id ? (routes.find((r) => r.id === form.id) || {}).model_name : ''}</b></dd>
              <dt>{t('aiRouteManage.protocol')}</dt><dd>{protocolName(form.id ? (routes.find((r) => r.id === form.id) || {}).protocol_type : 0)}</dd>
            </dl>
          ) : null}
          {isAdmin ? (
          <>
          <label className="field"><span>{t('aiRouteManage.selectUser')}</span>
            <select value={form.user_id} disabled={!!form.id} onChange={(e) => onUserChange(e.target.value)}>
              <option value="">{t('aiRouteManage.pleaseSelectUser')}</option>
              {users.map((u) => (
                <option key={u.id} value={u.id}>{u.user_name}</option>
              ))}
            </select>
          </label>
          <label className="field"><span>{t('aiRouteManage.modelList')}</span>
            <select value={form.user_model_id} disabled={!!form.id} onChange={(e) => setForm({ ...form, user_model_id: parseInt(e.target.value, 10), protocol_type: '', endpoints: [] })}>
              <option value="">{form.user_id ? t('aiRouteManage.pleaseSelectModel') : t('aiRouteManage.pleaseSelectUserFirst')}</option>
              {formModels.map((m) => (
                <option key={m.id} value={m.id}>
                  {m.model_name} ({(m.api_key || '').substring(0, 8)}****)
                </option>
              ))}
            </select>
          </label>
          <label className="field"><span>{t('aiRouteManage.protocolType')}</span>
            <select value={form.protocol_type} disabled={!!form.id} onChange={(e) => setForm({ ...form, protocol_type: parseInt(e.target.value, 10), endpoints: [] })}>
              <option value="">{form.user_model_id ? t('aiRouteManage.pleaseSelectProtocol') : t('aiRouteManage.pleaseSelectModelFirst')}</option>
              {protocolOptions().map((p) => <option key={p} value={p}>{protocolName(p)}</option>)}
            </select>
          </label>
          </>
          ) : null}
          <div className="field"><span>{t('aiRouteManage.targetEndpoints')}</span>
            <div style={{ display: 'flex', gap: 8, marginBottom: 8 }}>
              <select style={{ flex: 1 }} value="" onChange={(e) => { if (e.target.value) addEndpoint(parseInt(e.target.value, 10)) }}>
                <option value="">{form.protocol_type ? t('aiRouteManage.pleaseSelectEndpoint') : t('aiRouteManage.pleaseSelectProtocolFirst')}</option>
                {form.protocol_type
                  ? (() => {
                      const available = formEndpoints
                        .filter((ep) => ep.status == 1 && !form.endpoints.some((x) => x.id === ep.id)) // eslint-disable-line eqeqeq
                        .sort((a, b) => ((a.platform_name || '') + (a.model_name || '')).localeCompare((b.platform_name || '') + (b.model_name || ''), 'zh-Hans-CN'))
                      const directEps = available.filter((ep) => epAlgoForProtocol(ep, form.protocol_type) === 1)
                      const converterEps = available.filter((ep) => epAlgoForProtocol(ep, form.protocol_type) === 2)
                      const renderOptions = (eps) => eps.map((ep) => (
                        <option key={ep.id} value={ep.id}>
                          {ep.platform_name} / {ep.model_name} [{protocolName(ep.protocol_type)}]
                        </option>
                      ))
                      return (
                        <>
                          {directEps.length > 0 ? <optgroup label={t('aiRouteManage.protocolDirect')}>{renderOptions(directEps)}</optgroup> : null}
                          {converterEps.length > 0 ? <optgroup label={t('aiRouteManage.protocolConverter')}>{renderOptions(converterEps)}</optgroup> : null}
                        </>
                      )
                    })()
                  : null}
              </select>
            </div>
            {/* 顺序即优先级：提示行显式说明，避免用户靠猜（置顶=主源站） */}
            <div className="sortable-list-hint">
              <b>{t('aiRouteManage.priority')}</b>
              <span>{t('aiRouteManage.orderHint')}</span>
            </div>
            {/* 限高内滚：十几条以上不再撑破弹窗，置顶/置底在滚动区内即可完成（.sortable-list） */}
            <div className="sortable-list">
              {form.endpoints.length === 0 ? (
                <span style={{ color: '#999', fontSize: 13 }}>{t('aiRouteManage.noSelectedEndpoints')}</span>
              ) : form.endpoints.map((sel, i) => {
                const ep = formEndpoints.find((e) => e.id == sel.id) // eslint-disable-line eqeqeq
                const primary = isFirst(form.endpoints, i)
                const epName = ep ? `${ep.platform_name} / ${ep.model_name} [${protocolName(ep.protocol_type)}]` : 'ID: ' + sel.id
                return (
                  <div key={sel.id} className={'sortable-row' + (primary ? ' sortable-row-primary' : '') + (sel.in_route_status === 0 ? ' sortable-row-off' : '')}>
                    <span className="sortable-row-main">
                      <span className="sortable-row-index" title={`${t('aiRouteManage.priority')}: ${i + 1}`}>{i + 1}.</span>
                      {primary ? <span className="primary-tag">{t('aiRouteManage.primaryTag')}</span> : null}
                      <span className="sortable-row-name" title={epName}>{epName}</span>
                    </span>
                    <span className="sortable-row-actions">
                      <label style={{ fontSize: 12 }}><input type="radio" checked={sel.algorithm_type === 1} onChange={() => setEpAlgo(i, 1)} disabled={ep && !epAlgoValid(ep, form.protocol_type, 1)} />{t('aiRouteManage.directConnect')}</label>
                      <label style={{ fontSize: 12 }}><input type="radio" checked={sel.algorithm_type === 2} onChange={() => setEpAlgo(i, 2)} disabled={ep && !epAlgoValid(ep, form.protocol_type, 2)} />{t('aiRouteManage.converter')}</label>
                      <button type="button" className="btn btn-sm" onClick={() => toggleEpStatus(i)}>{sel.in_route_status === 0 ? t('aiRouteManage.disabledStatus') : t('aiRouteManage.enabledStatus')}</button>
                      <OrderButtons index={i} total={form.endpoints.length} onMove={(to) => reorderEndpoint(i, to)} />
                      <span className="order-divider" aria-hidden="true" />
                      <button type="button" className="btn btn-sm btn-danger" onClick={() => removeEndpoint(sel.id)}>{t('aiRouteManage.removeOp')}</button>
                    </span>
                  </div>
                )
              })}
            </div>
          </div>
          <label className="field"><span>{t('aiRouteManage.algoStrategy')}</span>
            <select value={form.algorithm_strategy_type} onChange={(e) => setForm({ ...form, algorithm_strategy_type: parseInt(e.target.value, 10) })}>
              <option value={1}>{t('aiRouteManage.algoDesignated')}</option>
              <option value={2}>{t('aiRouteManage.algoStable')}</option>
              <option value={3}>{t('aiRouteManage.algoEconomic')}</option>
            </select>
            <div style={{ marginTop: 6, padding: 10, background: '#f0f7ff', borderRadius: 6, fontSize: 12, color: '#0066cc' }}>
              {ALGO_DESC[form.algorithm_strategy_type] || ''}
            </div>
          </label>
        </Modal>
      ) : null}

      {/* 批量编辑路由弹窗（追加/删除源站）—— 仅管理端 */}
      {batchEditOpen && BatchEditModalComp ? (
        <BatchEditModalComp
          open={batchEditOpen}
          onClose={() => setBatchEditOpen(false)}
          routes={routes.filter((r) => selected.has(r.id))}
          onSuccess={() => {
            setSelected(new Set())
            loadRoutes()
          }}
        />
      ) : null}
    </div>
  )
}
