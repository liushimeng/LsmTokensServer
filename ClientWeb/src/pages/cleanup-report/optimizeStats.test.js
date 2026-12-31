// ClientWeb/src/pages/cleanup-report/optimizeStats.test.js
// 阶段DL：碎片优化卡片纯函数自检 + i18n 三语齐全性检查
// 运行：node src/pages/cleanup-report/optimizeStats.test.js

import fs from 'node:fs'
import path from 'node:path'
import { fileURLToPath } from 'node:url'
import { liveBytesOf, freeRatioPct, isRebuildCandidate } from './optimizeStats.js'

const ROOT = path.join(path.dirname(fileURLToPath(import.meta.url)), '../..')
let pass = 0
let fail = 0
function ok(cond, msg) {
  if (cond) pass++
  else {
    fail++
    console.error(`❌ ${msg}`)
  }
}

const GB = 1024 * 1024 * 1024
ok(liveBytesOf({ data_bytes: 2 * GB, index_bytes: GB }) === 3 * GB, 'liveBytesOf 汇总数据+索引')
ok(liveBytesOf(null) === 0, 'liveBytesOf 空对象安全')
ok(freeRatioPct(20 * GB, 4 * GB) > 83 && freeRatioPct(20 * GB, 4 * GB) < 84, 'freeRatioPct 计算正确')
ok(freeRatioPct(0, 0) === 0 && freeRatioPct(0, 5 * GB) === 0, 'freeRatioPct 除零安全')

const st = { min_free_gb: 4, min_free_ratio_pct: 30 }
ok(isRebuildCandidate({ exists: true, data_bytes: 4 * GB, index_bytes: 0, data_free: 20 * GB }, st), '高占比大空洞判定为候选')
ok(!isRebuildCandidate({ exists: true, data_bytes: 100 * GB, index_bytes: 0, data_free: 10 * GB }, st), '占比不足不判为候选')
ok(!isRebuildCandidate({ exists: true, data_bytes: 1 * GB, index_bytes: 0, data_free: 2 * GB }, st), '绝对值不足不判为候选')
ok(!isRebuildCandidate({ exists: false, data_free: 50 * GB }, st), '不存在表不判为候选')

const required = [
  'cleanup.optTitle',
  'cleanup.optEnabled',
  'cleanup.optDisabled',
  'cleanup.optRunning',
  'cleanup.optIdle',
  'cleanup.optPolicy',
  'cleanup.optDiskFree',
  'cleanup.optRunAllEligible',
  'cleanup.optRunOne',
  'cleanup.optConfirm',
  'cleanup.optTable',
  'cleanup.optLiveSize',
  'cleanup.optFreeSize',
  'cleanup.optFreeRatio',
  'cleanup.optAction',
  'cleanup.optEligibleTag',
  'cleanup.optRecent',
  'cleanup.optTime',
  'cleanup.optTrigger',
  'cleanup.optStatus',
  'cleanup.optReclaimed',
  'cleanup.optDuration',
  'cleanup.optNoHistory',
  'cleanup.optAuto',
  'cleanup.optManual',
  'cleanup.optSubmitted',
]
const langs = ['zh-CN', 'en', 'ja'].map((l) =>
  JSON.parse(fs.readFileSync(path.join(ROOT, 'i18n/locales', `${l}.json`), 'utf8')),
)
for (const key of required) {
  ok(langs.every((m) => typeof m[key] === 'string' && m[key].length > 0), `i18n ${key} 三语齐全`)
}

console.log(`\n${fail === 0 ? '✅' : '❌'} optimizeStats 自检：${pass} 通过 / ${fail} 失败`)
process.exit(fail === 0 ? 0 : 1)
