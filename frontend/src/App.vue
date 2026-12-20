<script setup>
import { ref, computed, onMounted, onBeforeUnmount, watch } from 'vue'
import { marked } from 'marked'
import DOMPurify from 'dompurify'
import ConfigPanel from './components/ConfigPanel.vue'
import ResultTable from './components/ResultTable.vue'
import HistoryDialog from './components/HistoryDialog.vue'
import OptimizePanel from './components/OptimizePanel.vue'
import ProxyIPPanel from './components/ProxyIPPanel.vue'
import DomainPanel from './components/DomainPanel.vue'
import AutoSyncPanel from './components/AutoSyncPanel.vue'

const config = ref({
  threads: 200,
  pingTimes: 4,
  port: 443,
  sources: ['ipv4'],
  ipFile: 'ip.txt',
  ipText: '',
  customSources: '',
  httping: true,
  httpingCode: 0,
  colo: '',
  probeEnabled: false,
  probeDomain: '',
  maxDelay: 9999,
  minDelay: 0,
  maxLossRate: 1.0,
  minSpeed: 5,
  downloadTime: 10,
  testCount: 10,
  disableDownload: false,
  testAll: false,
  url: 'https://speed.cloudflare.com/__down?bytes=90000000',
  outputFile: 'result.csv',
  printNum: 10,
  debug: false,
  e2eEnabled: false,
  e2eProtocol: 'vless',
  e2eHost: '',
  e2ePort: 443,
  e2eTarget: 'http://cp.cloudflare.com/generate_204',
  e2eConcurrency: 16,
  e2eRetries: 3,
  e2eMaxLatency: 3000,
  e2eLimit: 150,
  e2eInsecure: false,
  poolEnabled: true,
  poolLimit: 200,
  coarseEnabled: true,
  coarseLimit: 60,
  coarseTimeout: 1500,
  countryFilter: [],
})

// 端到端凭据与 config 分开：不随 /api/config 持久化，只随启动请求提交。
const e2eSecrets = ref({ uuid: '', password: '', wsPath: '' })
const e2eCredStatus = ref({ hasUuid: false, hasPassword: false, hasPath: false })
const poolCount = ref(0)

const running = ref(false)
const phase = ref('idle') // idle | fetch | ping | download | done
const progress = ref({ current: 0, total: 0, available: 0, ip: '', port: 0, speed: 0, msg: '' })
const results = ref([])
// 在线 IP 抓取状态：由「获取 IP」按钮驱动，
// 让用户挑网络好的时候抓一次，确认结果后再测速
const fetchStatus = ref({ fetching: false, total: 0, time: '' })
// 优选域名体检状态
const domainState = ref({ running: false, done: 0, total: 0, results: [] })
// 稳定性测试：结果按 IP 增量追加，主表格通过 ip:port 关联
const stabilityResults = ref([])
const stabilityRunning = ref(false)
const stabilityProgress = ref({ done: 0, total: 0 })
const history = ref([])
const historyOpen = ref(false)
const snackbar = ref({ show: false, text: '', color: 'success' })
const version = ref('v1.0.0')
const elapsed = ref(0)
const currentPage = ref('prefer-ip')

// ProxyIP 检测状态：由 SSE 事件驱动，面板只负责展示和发请求
const proxyIPState = ref({
  running: false,
  done: 0,
  total: 0,
  okCount: 0,      // 真中转，能填 PROXYIP
  directCount: 0,  // 直连 Cloudflare，只能当客户端入口
  localIp: '',     // 本机公网出口，用于解释「直连」判定
  domain: '',
  results: [],
  finished: false,
  stopped: false,
  seconds: 0,
})

// 自动同步：配置、各面板待保存的密码（永不回显已保存的明文）、运行状态
const autoSyncConfig = ref({
  enabled: false,
  dailyTime: '03:00',
  panels: [], // 每项：{ id, name, panelUrl, userAgent, hasPassword }
  filters: { speedTopN: 10, maxDelay: 0, countries: [], minSpeed: 0 },
})
// 面板 ID → 本次新输入的密码；保存成功后清空
const autoSyncPasswords = ref({})
const autoSyncStatus = ref({
  enabled: false, running: false, dailyTime: '03:00',
  nextRun: '', lastRun: '', lastStatus: 'never', lastError: '', lastWarn: '',
  panels: [],
})
const autoSyncSaving = ref(false)
const autoSyncTestingId = ref('')
const e2eFetching = ref(false)

// 切换页面时回到顶部：从较长的页面切过来时，滚动位置不会残留
watch(currentPage, () => {
  window.scrollTo({ top: 0, behavior: 'auto' })
})
const updateDialog = ref(false)
const updateInfo = ref(null)
const diagnosis = ref(null)
const diagnosisDialog = ref(false)
const updateState = ref('idle') // idle | downloading | downloaded | installing
const downloadProgress = ref(0)
const downloadedPath = ref('')

// 测速前检测到系统代理时弹出的提醒
const proxyDialog = ref(false)
const proxyInfo = ref(null)

let timer = null
let startedAt = 0
let es = null

// 导航菜单：后续新增页面只需在此追加
const navItems = [
  { key: 'prefer-ip', title: '优选IP', icon: 'mdi-map-marker-radius-outline' },
  { key: 'domains', title: '优选域名', icon: 'mdi-earth' },
  { key: 'proxyip', title: 'ProxyIP', icon: 'mdi-swap-horizontal-bold' },
  { key: 'optimize', title: '优化工具', icon: 'mdi-tools' },
  { key: 'autosync', title: '自动同步', icon: 'mdi-sync' },
]

const pageMeta = {
  'prefer-ip': {
    title: '优选IP',
    desc: '测速 Cloudflare CDN 各 IP 的延迟与下载速度，筛出当前网络下最快的节点',
  },
  domains: {
    title: '优选域名',
    desc: '测出哪个优选域名在你网络下最稳定，避免 CNAME 到一个抽风的域名',
  },
  proxyip: {
    title: 'ProxyIP',
    desc: '检测哪些第三方服务器真的能作为反代中继，筛出当前网络下可用的 ProxyIP',
  },
  optimize: {
    title: '优化工具',
    desc: '把优选结果应用到直连访问与客户端订阅，减少连接超时',
  },
  autosync: {
    title: '自动同步',
    desc: '定时测速优选 IP，并自动推送到一个或多个 edgetunnel 面板的自定义订阅',
  },
}

const currentMeta = computed(() => pageMeta[currentPage.value] || { title: '', desc: '' })

// 更新说明为 Markdown 格式，渲染后仍需 sanitize 防止注入
const renderedUpdateBody = computed(() => {
  const body = updateInfo.value?.body
  if (!body) return ''
  return DOMPurify.sanitize(marked.parse(body, { gfm: true, breaks: true }))
})

// ---------------------------------------------------------------------------
// HTTP 通信
// ---------------------------------------------------------------------------

async function httpGet(path) {
  const r = await fetch(path)
  if (!r.ok) throw new Error(await r.text())
  return r.json()
}

async function httpPost(path, body) {
  const r = await fetch(path, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: body !== undefined ? JSON.stringify(body) : undefined,
  })
  if (!r.ok) throw new Error(await r.text())
  return r.json()
}

async function httpDelete(path) {
  const r = await fetch(path, { method: 'DELETE' })
  if (!r.ok) throw new Error(await r.text())
  return r.json()
}

// ---------------------------------------------------------------------------
// 自动同步
// ---------------------------------------------------------------------------

// 面板地址只保留域名部分：用户常从浏览器复制到 /admin 的地址。
function normalizePanelUrl(u) {
  const s = String(u || '').trim().replace(/\/+$/, '')
  return s.replace(/\/admin$/i, '')
}

function normalizeAutoSyncConfig(c) {
  const cfg = c || {}
  const filters = cfg.filters || {}
  const panels = Array.isArray(cfg.panels)
    ? cfg.panels.map((p) => ({
      id: p.id || '',
      name: p.name || '',
      panelUrl: normalizePanelUrl(p.panelUrl || ''),
      userAgent: p.userAgent || '',
      hasPassword: !!p.hasPassword,
    }))
    : []
  return {
    enabled: !!cfg.enabled,
    dailyTime: cfg.dailyTime || '03:00',
    panels,
    filters: {
      speedTopN: Number(filters.speedTopN) || 0,
      maxDelay: Number(filters.maxDelay) || 0,
      countries: Array.isArray(filters.countries) ? filters.countries : [],
      minSpeed: Number(filters.minSpeed) || 0,
    },
  }
}

function normalizeAutoSyncStatus(st) {
  const s = st || {}
  const panels = Array.isArray(s.panels)
    ? s.panels.map((p) => ({
      id: p.id || '',
      name: p.name || '',
      panelUrl: p.panelUrl || '',
      hasPassword: !!p.hasPassword,
      lastRun: p.lastRun || '',
      lastStatus: p.lastStatus || 'never',
      lastError: p.lastError || '',
      lastWarn: p.lastWarn || '',
      lastPushedCount: Number(p.lastPushedCount) || 0,
      lastPushed: Array.isArray(p.lastPushed) ? p.lastPushed : [],
    }))
    : []
  return {
    enabled: !!s.enabled,
    running: !!s.running,
    dailyTime: s.dailyTime || '03:00',
    nextRun: s.nextRun || '',
    lastRun: s.lastRun || '',
    lastStatus: s.lastStatus || 'never',
    lastError: s.lastError || '',
    lastWarn: s.lastWarn || '',
    panels,
  }
}

// 只收集本次真正输入了内容的密码：留空表示不修改已保存的密码
function pendingAutoSyncPasswords() {
  const out = {}
  for (const [id, pw] of Object.entries(autoSyncPasswords.value || {})) {
    if (id && pw) out[id] = pw
  }
  return out
}

function panelDisplayName(panel) {
  if (!panel) return '面板'
  if (panel.name) return panel.name
  try {
    return new URL(panel.panelUrl).hostname || panel.panelUrl
  } catch (_) {
    return panel.panelUrl || '面板'
  }
}

async function loadAutoSync() {
  try {
    const [cfg, st] = await Promise.all([
      httpGet('/api/autosync/config'),
      httpGet('/api/autosync/status'),
    ])
    autoSyncConfig.value = normalizeAutoSyncConfig(cfg)
    autoSyncStatus.value = normalizeAutoSyncStatus(st)
    // 密码不回显：已保存的密码只通过 hasPassword 标记展示，新输入的统一清空
    autoSyncPasswords.value = {}
  } catch (_) {
    // 自动同步接口不可用时不影响其它页面
  }
}

async function refreshAutoSyncStatus() {
  try {
    autoSyncStatus.value = normalizeAutoSyncStatus(await httpGet('/api/autosync/status'))
  } catch (_) { /* 忽略，保留当前展示 */ }
}

function patchAutoSyncPanel(panelId, patch) {
  if (!panelId) return
  const list = [...(autoSyncStatus.value.panels || [])]
  const idx = list.findIndex((p) => p.id === panelId)
  if (idx >= 0) {
    list[idx] = { ...list[idx], ...patch }
  } else {
    const cfgPanel = (autoSyncConfig.value.panels || []).find((p) => p.id === panelId) || {}
    list.push({
      id: panelId,
      name: cfgPanel.name || '',
      panelUrl: cfgPanel.panelUrl || '',
      hasPassword: !!cfgPanel.hasPassword,
      lastRun: '',
      lastStatus: 'never',
      lastError: '',
      lastWarn: '',
      lastPushedCount: 0,
      lastPushed: [],
      ...patch,
    })
  }
  autoSyncStatus.value = { ...autoSyncStatus.value, panels: list }
}

// 在测试连接/自动获取前，把界面上新输入的密码静默保存到本地，
// 避免用户忘记点「保存设置」导致重启后丢失。
async function persistAutoSyncSecrets() {
  const pending = pendingAutoSyncPasswords()
  if (!Object.keys(pending).length) return
  try {
    const r = await httpPost('/api/autosync/config', {
      config: autoSyncConfig.value,
      passwords: pending,
    })
    for (const id of Object.keys(pending)) {
      const p = (autoSyncConfig.value.panels || []).find((x) => x.id === id)
      if (p) p.hasPassword = true
      delete autoSyncPasswords.value[id]
    }
    if (r?.status) autoSyncStatus.value = normalizeAutoSyncStatus(r.status)
  } catch (_) { /* 保存失败不阻断后续操作，请求里仍会带上刚输入的密码 */ }
}

async function saveAutoSync() {
  autoSyncSaving.value = true
  try {
    const body = { config: autoSyncConfig.value, passwords: pendingAutoSyncPasswords() }
    const r = await httpPost('/api/autosync/config', body)
    autoSyncPasswords.value = {}
    if (r?.status) autoSyncStatus.value = normalizeAutoSyncStatus(r.status)
    await loadAutoSync()
    toast('自动同步设置已保存', 'success')
  } catch (e) {
    toast(String(e.message || e), 'error')
  } finally {
    autoSyncSaving.value = false
  }
}

async function runAutoSyncNow() {
  const pending = pendingAutoSyncPasswords()
  try {
    await httpPost('/api/autosync/run', {
      config: autoSyncConfig.value,
      passwords: pending,
    })
    // 后端已把当前配置与刚输入的密码保存到本地，这里同步一下界面上的"已保存"状态
    for (const id of Object.keys(pending)) {
      const p = (autoSyncConfig.value.panels || []).find((x) => x.id === id)
      if (p) p.hasPassword = true
      delete autoSyncPasswords.value[id]
    }
    toast('已开始同步，测速进度可在「优选IP」页查看', 'info')
  } catch (e) {
    toast(String(e.message || e), 'error')
  }
}

// 从 edgetunnel 面板读取 UUID / WS 路径并填入端到端凭据。
// 多面板下取列表里的第一个面板；如该面板没填地址则提示先配置。
async function fetchE2EFromPanel() {
  const panel = (autoSyncConfig.value.panels || [])[0]
  if (!panel || !String(panel.panelUrl || '').trim()) {
    toast('请先在「自动同步」页填写 edgetunnel 面板地址', 'warning')
    return
  }
  e2eFetching.value = true
  const typedPassword = autoSyncPasswords.value[panel.id] || ''
  await persistAutoSyncSecrets()
  try {
    const r = await httpPost('/api/e2e/credentials/from-panel', {
      panelId: panel.id,
      panelUrl: panel.panelUrl,
      userAgent: panel.userAgent,
      password: typedPassword,
    })
    e2eSecrets.value = {
      uuid: r.uuid || '',
      password: r.password || '',
      wsPath: r.wsPath || '',
    }
    if (r.protocol) config.value.e2eProtocol = r.protocol
    if (r.host) config.value.e2eHost = r.host
    if (r.port) config.value.e2ePort = Number(r.port) || 443
    await loadE2ECredStatus()
    toast(
      `已从面板获取 ${(r.protocol || '').toUpperCase()} 凭据，WS 路径：${r.wsPath || '/'}`,
      'success',
    )
  } catch (e) {
    toast(String(e.message || e), 'error')
  } finally {
    e2eFetching.value = false
  }
}

async function testAutoSyncPanel(panel) {
  if (!panel) return
  autoSyncTestingId.value = panel.id
  const typedPassword = autoSyncPasswords.value[panel.id] || ''
  await persistAutoSyncSecrets()
  try {
    const r = await httpPost('/api/autosync/test-panel', {
      panelId: panel.id,
      panelUrl: panel.panelUrl,
      userAgent: panel.userAgent,
      password: typedPassword,
    })
    const warnings = r?.readiness?.warnings || []
    const label = panelDisplayName(panel)
    if (warnings.length) {
      toast(`${label}：${warnings.join('；')}`, 'warning')
    } else {
      toast(`${label}：面板连接正常，优选订阅开关已就绪`, 'success')
    }
  } catch (e) {
    toast(`${panelDisplayName(panel)}：${String(e.message || e)}`, 'error')
  } finally {
    autoSyncTestingId.value = ''
  }
}

// ---------------------------------------------------------------------------
// 计算属性
// ---------------------------------------------------------------------------

const progressPercent = computed(() => {
  if (!progress.value.total) return 0
  return Math.min(100, (progress.value.current / progress.value.total) * 100)
})

// 按「显示结果数量」截断表格；0 表示不显示，空值表示全部
const displayResults = computed(() => {
  const n = Number(config.value.printNum)
  if (n === 0) return []
  if (!n || n >= results.value.length) return results.value
  return results.value.slice(0, n)
})

const phaseLabel = computed(() => {
  switch (phase.value) {
    case 'fetch': return '获取在线 IP 中'
    case 'probe': return '域名探测中'
    case 'ping': return '延迟测速中'
    case 'e2e': return '端到端测速中'
    case 'coarse': return '粗排测速中'
    case 'download': return '下载测速中'
    case 'done': return '测速完成'
    default: return '就绪'
  }
})

const phaseColor = computed(() => {
  switch (phase.value) {
    case 'fetch': return 'info'
    case 'probe': return 'warning'
    case 'ping': return 'primary'
    case 'e2e': return 'deep-purple'
    case 'coarse': return 'orange'
    case 'download': return 'secondary'
    case 'done': return 'success'
    default: return 'grey'
  }
})

// ---------------------------------------------------------------------------
// 工具
// ---------------------------------------------------------------------------

function toast(text, color = 'success') {
  snackbar.value = { show: true, text, color }
}

// 结果表格复制后的提示
function handleCopied(msg) {
  toast(msg, String(msg).startsWith('已复制') ? 'success' : 'error')
}

function startTimer() {
  stopTimer()
  startedAt = Date.now()
  elapsed.value = 0
  timer = setInterval(() => {
    elapsed.value = Math.floor((Date.now() - startedAt) / 1000)
  }, 1000)
}

function stopTimer() {
  if (timer) {
    clearInterval(timer)
    timer = null
  }
}

// ---------------------------------------------------------------------------
// 数据
// ---------------------------------------------------------------------------

async function loadConfig() {
  try {
    const c = await httpGet('/api/config')
    if (c) {
      // 旧存档没有 countryFilter，补成空数组，避免 v-select multiple 拿到 undefined。
      config.value = { ...c, countryFilter: Array.isArray(c.countryFilter) ? c.countryFilter : [] }
    }
  } catch (_) { /* 忽略 */ }
}

async function loadE2ECredStatus() {
  try {
    const s = await httpGet('/api/e2e/credentials')
    e2eCredStatus.value = s
    // 有已保存的凭据时，额外请求明文用于回填输入框，
    // 避免每次重启都要重新输入。
    if (s?.hasUuid || s?.hasPassword || s?.hasPath) {
      const full = await httpPost('/api/e2e/credentials/reveal', {})
      if (full) {
        e2eSecrets.value = {
          uuid: full.uuid || '',
          password: full.password || '',
          wsPath: full.wsPath || '',
        }
      }
    }
  } catch (_) { /* 忽略 */ }
}

async function loadPoolStatus() {
  try {
    poolCount.value = (await httpGet('/api/pool/status'))?.count || 0
  } catch (_) { /* 忽略 */ }
}

async function clearPool() {
  try {
    await httpDelete('/api/pool')
    await loadPoolStatus()
    toast('已清空历史优质 IP', 'info')
  } catch (e) {
    toast(String(e), 'error')
  }
}

async function loadHistory() {
  try {
    history.value = (await httpGet('/api/history')) || []
  } catch (_) { /* 忽略 */ }
}

// ---------------------------------------------------------------------------
// 操作
// ---------------------------------------------------------------------------

async function resetConfig() {
  try {
    const c = await httpPost('/api/config/reset')
    if (c) config.value = c
    toast('已恢复默认参数', 'info')
  } catch (e) {
    toast(String(e), 'error')
  }
}

// ---------------------------------------------------------------------------
// 场景预设
// ---------------------------------------------------------------------------

const PRESET_LABELS = { beginner: '新手推荐', worker: 'Worker 专用', fast: '极速扫描', e2e: '客户端口径' }

// 只覆盖测速策略相关字段，保留用户已填的域名、文件路径、端口等
const PRESET_CONFIGS = {
  beginner: {
    sources: ['ipv4', 'official'],
    httping: true,
    maxDelay: 200,
    minDelay: 0,
    maxLossRate: 0,
    minSpeed: 0,
    disableDownload: true,
    probeEnabled: false,
    testCount: 10,
  },
  worker: {
    sources: ['ipv4', 'bestcf', 'official'],
    httping: true,
    maxDelay: 200,
    minDelay: 0,
    maxLossRate: 0,
    minSpeed: 5,
    disableDownload: false,
    probeEnabled: true,
    testCount: 10,
  },
  fast: {
    sources: ['ipv4', 'bestcf'],
    httping: true,
    maxDelay: 300,
    minDelay: 0,
    maxLossRate: 1,
    minSpeed: 0,
    disableDownload: true,
    probeEnabled: false,
    testCount: 10,
  },
  // 与 Clash/V2RayN 一致：L1 只做粗筛，最终以端到端延迟为准。
  e2e: {
    sources: ['ipv4', 'bestcf', 'official'],
    httping: true,
    maxDelay: 9999,
    minDelay: 0,
    maxLossRate: 1,
    minSpeed: 0,
    disableDownload: false,
    probeEnabled: true,
    testCount: 10,
    e2eEnabled: true,
    e2eLimit: 150,
    e2eMaxLatency: 3000,
    coarseEnabled: true,
  },
}

function applyPreset(key) {
  const patch = PRESET_CONFIGS[key]
  if (!patch) return
  config.value = { ...config.value, ...patch }
  const name = PRESET_LABELS[key] || key
  if (key === 'worker' && !config.value.probeDomain) {
    toast(`已套用「${name}」，请填写你的域名`, 'warning')
  } else {
    toast(`已套用「${name}」预设`, 'info')
  }
}

// 点击「开始测速」：先检测系统代理。
// 走代理测出的延迟是到代理出口的，不能代表本地网络到 Cloudflare 的真实质量。
async function start() {
  try {
    const p = await httpGet('/api/proxy')
    if (p?.enabled) {
      proxyInfo.value = p
      proxyDialog.value = true
      return
    }
  } catch (_) {
    // 代理检测失败不阻塞测速
  }
  doStart()
}

// 用户在代理提醒中选择「仍然开始」
function startAnyway() {
  proxyDialog.value = false
  doStart()
}

async function doStart() {
  running.value = true
  results.value = []
  // 换了 IP 池，旧的稳定性结论就作废了
  stabilityResults.value = []
  phase.value = 'ping'
  progress.value = { current: 0, total: 0, available: 0, ip: '', port: 0, speed: 0, msg: '' }
  startTimer()
  try {
    await httpPost('/api/test/start', {
      config: config.value,
      secrets: e2eSecrets.value,
    })
  } catch (e) {
    toast(String(e), 'error')
    running.value = false
    phase.value = 'idle'
    stopTimer()
  }
}

async function stop() {
  try {
    await httpPost('/api/test/stop')
    toast('已请求停止测速', 'info')
  } catch (e) {
    toast(String(e), 'error')
  }
}

// 主动获取在线 IP。
//
// 抓取过程依赖外网（bestcf.pages.dev、GitHub 镜像、DoH），弱网下
// 部分来源会静默失败，导致每次拿到的总量不一样。让用户自己挑时机
// 抓一次、看到结果再测速，比在测速流程里隐式抓取可控。
async function fetchSources() {
  if (fetchStatus.value.fetching) return
  fetchStatus.value = { ...fetchStatus.value, fetching: true, progress: '', msg: '' }
  try {
    const res = await httpPost('/api/sources/fetch', config.value)
    fetchStatus.value = { fetching: false, total: res.total || 0, time: res.time || '' }
    toast(`已获取 ${res.total} 个在线 IP（测速时还会合并 ip.txt 和手动输入的）`, 'success')
  } catch (e) {
    fetchStatus.value = { ...fetchStatus.value, fetching: false, progress: '', msg: '' }
    toast(String(e), 'error')
  }
}

// ---- 优选域名体检 ----
async function startDomainCheck(payload) {
  domainState.value = { running: true, done: 0, total: payload.domains.length, results: [] }
  try {
    await httpPost('/api/domain/start', payload)
  } catch (e) {
    toast(String(e), 'error')
    domainState.value = { ...domainState.value, running: false }
  }
}

async function stopDomainCheck() {
  try {
    await httpPost('/api/domain/stop')
    toast('已请求停止体检', 'info')
  } catch (e) {
    toast(String(e), 'error')
  }
}

async function restoreDomainState() {
  try {
    const st = await httpGet('/api/domain/status')
    if (!st) return
    if (st.running || (st.results && st.results.length)) {
      domainState.value = {
        running: !!st.running,
        done: st.done || 0,
        total: st.total || 0,
        results: st.results || [],
      }
    }
  } catch (_) { /* 忽略 */ }
}

async function restoreFetchStatus() {
  try {
    const st = await httpGet('/api/sources/status')
    if (!st) return
    fetchStatus.value = {
      fetching: !!st.fetching,
      total: st.total || 0,
      time: st.time || '',
    }
  } catch (_) { /* 忽略 */ }
}

// 稳定性测试：结果由 SSE 逐条推送，这里只负责发起和停止
async function startStability(payload) {
  if (!results.value.length) {
    toast('还没有测速结果，请先完成一次测速', 'warning')
    return
  }
  if (running.value) {
    toast('主测速正在进行中，请等它结束', 'warning')
    return
  }
  stabilityResults.value = []
  stabilityRunning.value = true
  stabilityProgress.value = { done: 0, total: results.value.length }
  try {
    await httpPost('/api/stability/start', {
      targets: [], // 空表示测试当前全部结果
      rounds: payload.rounds,
      concurrency: payload.concurrency,
      keepAlive: payload.keepAlive,
      domain: payload.domain || config.value.probeDomain || '',
    })
  } catch (e) {
    toast(String(e), 'error')
    stabilityRunning.value = false
  }
}

async function stopStability() {
  try {
    await httpPost('/api/stability/stop')
    toast('已请求停止稳定性测试', 'info')
  } catch (e) {
    toast(String(e), 'error')
  }
}

async function exportCsv(order) {
  try {
    const res = await httpPost('/api/export', { order })
    toast('已导出到 ' + res.path, 'success')
  } catch (e) {
    toast(String(e), 'error')
  }
}

async function exportTxt(order) {
  try {
    const res = await httpPost('/api/export/txt', { order })
    toast('已导出到 ' + res.path, 'success')
  } catch (e) {
    toast(String(e), 'error')
  }
}

async function exportLog() {
  try {
    const res = await httpPost('/api/export/log')
    toast('日志已导出到 ' + res.path, 'success')
  } catch (e) {
    toast(String(e), 'error')
  }
}

async function pickIpFile() {
  const path = window.prompt('输入 IP 数据文件路径（相对或绝对）', config.value.ipFile)
  if (path) config.value.ipFile = path
}

async function loadRecord(rec) {
  config.value = {
    e2eEnabled: false,
    e2eProtocol: 'vless',
    e2eHost: '',
    e2ePort: 443,
    e2eTarget: 'http://cp.cloudflare.com/generate_204',
    e2eConcurrency: 16,
    e2eRetries: 3,
    e2eMaxLatency: 3000,
    e2eLimit: 100,
    e2eInsecure: false,
    ...rec.config,
  }
  results.value = rec.results || []
  // 同步给后端，否则基于 a.results 的导出会提示「没有可导出的测速结果」。
  try {
    await httpPost('/api/results', results.value)
  } catch (_) { /* 后端不可用时仍允许查看表格 */ }
  phase.value = 'done'
  historyOpen.value = false
  toast('已载入历史记录', 'info')
}

async function deleteHistory(id) {
  try {
    await httpDelete('/api/history/' + id)
    await loadHistory()
  } catch (e) {
    toast(String(e), 'error')
  }
}

async function clearHistory() {
  try {
    await httpDelete('/api/history')
    await loadHistory()
    toast('历史记录已清空', 'info')
  } catch (e) {
    toast(String(e), 'error')
  }
}

function openRepo() {
  httpPost('/api/open-url', { url: 'https://gitee.com/liliaic/cfstx' }).catch(() => {})
}

function openBestCF() {
  httpPost('/api/open-url', { url: 'https://bestcf.pages.dev/' }).catch(() => {})
}

function openCmliu() {
  httpPost('/api/open-url', { url: 'https://github.com/cmliu/cmliu' }).catch(() => {})
}

function openCFDomains() {
  httpPost('/api/open-url', { url: 'https://github.com/cmliu/CF-Pages-BestCF' }).catch(() => {})
}

// ---------------------------------------------------------------------------
// 更新检查
// ---------------------------------------------------------------------------

async function checkUpdate() {
  try {
    const r = await httpGet('/api/update/check')
    if (r && r.hasUpdate) {
      updateInfo.value = r
      updateState.value = 'idle'
      downloadProgress.value = 0
      downloadedPath.value = ''
      updateDialog.value = true
    }
  } catch (_) {
    // 网络异常时静默忽略
  }
}

function openReleasePage() {
  const url = updateInfo.value?.url || 'https://gitee.com/liliaic/cfstx/releases'
  httpPost('/api/open-url', { url }).catch(() => {})
  updateDialog.value = false
}

function findSetupAsset(assets) {
  if (!Array.isArray(assets)) return null
  return assets.find((a) => /^CFSTX-Setup-.*\.exe$/i.test(a.name)) || null
}

async function startDownload() {
  const asset = findSetupAsset(updateInfo.value?.assets)
  if (!asset) {
    toast('未找到安装包，已为你打开 Release 页面', 'warning')
    openReleasePage()
    return
  }
  updateState.value = 'downloading'
  downloadProgress.value = 0
  try {
    const r = await httpPost('/api/update/download', {
      url: asset.url,
      filename: asset.name,
    })
    downloadedPath.value = r.path
    updateState.value = 'downloaded'
  } catch (e) {
    toast(String(e), 'error')
    updateState.value = 'idle'
  }
}

async function installUpdate() {
  if (!downloadedPath.value) return
  updateState.value = 'installing'
  try {
    await httpPost('/api/update/install', { path: downloadedPath.value })
  } catch (e) {
    toast(String(e), 'error')
    updateState.value = 'downloaded'
  }
}

// ---------------------------------------------------------------------------
// SSE 事件
// ---------------------------------------------------------------------------

function compareResultItems(a, b) {
  const ae = a?.e2e
  const be = b?.e2e
  const aok = ae?.tested && ae?.ok
  const bok = be?.tested && be?.ok
  if (aok !== bok) return aok ? -1 : 1
  if (aok && bok && ae.best !== be.best) return ae.best - be.best
  return (b.speed || 0) - (a.speed || 0)
}

function handleEvent(event, data) {
  switch (event) {
    case 'test:started':
      phase.value = 'ping'
      break

    case 'test:progress':
      if (data.stage === 'fetch') {
        phase.value = 'fetch'
        progress.value = {
          current: data.current,
          total: data.total,
          available: 0,
          ip: '',
          port: 0,
          speed: 0,
          msg: data.msg || '',
        }
        // 主动抓取时，把进度同步到「获取 IP」按钮，让用户在
        // 60~100 秒的等待里能看到走到哪一步了
        if (fetchStatus.value.fetching) {
          fetchStatus.value = {
            ...fetchStatus.value,
            progress: data.total > 0 ? `${data.current}/${data.total}` : '',
            msg: data.msg || '',
          }
        }
      } else if (data.stage === 'probe') {
        phase.value = 'probe'
        progress.value = {
          current: data.current,
          total: data.total,
          available: 0,
          ip: '',
          port: 0,
          speed: 0,
          msg: '',
        }
      } else if (data.stage === 'ping') {
        phase.value = 'ping'
        progress.value = {
          current: data.current,
          total: data.total,
          available: data.available,
          ip: '',
          port: 0,
          speed: 0,
          msg: '',
        }
      } else if (data.stage === 'e2e') {
        phase.value = 'e2e'
        progress.value = {
          current: data.current,
          total: data.total,
          available: data.available || 0,
          ip: data.ip || '',
          port: data.port || 0,
          speed: 0,
          msg: data.msg || '',
        }
      } else if (data.stage === 'coarse') {
        phase.value = 'coarse'
        progress.value = {
          current: data.current,
          total: data.total,
          available: 0,
          ip: data.ip || '',
          port: data.port || 0,
          speed: data.speed || 0,
          msg: '',
        }
      } else {
        phase.value = 'download'
        progress.value = {
          current: data.current,
          total: data.total,
          available: progress.value.available,
          ip: data.ip,
          port: data.port || 0,
          speed: data.speed || 0,
          msg: '',
        }
      }
      break

    case 'test:result':
      // 有端到端的按真实延迟升序；没有则按速度降序。
      results.value = [...results.value, data].sort(compareResultItems)
      break

    case 'test:phase':
      phase.value = data
      break

    case 'test:finished':
      results.value = data?.results || []
      phase.value = 'done'
      running.value = false
      stopTimer()
      loadHistory()
      if (data?.diagnosis) {
        // 一个结果都没有：弹窗说明卡在哪一步，而不是静默失败
        diagnosis.value = data.diagnosis
        diagnosisDialog.value = true
      } else {
        toast(`测速完成，共 ${results.value.length} 个结果`, 'success')
      }
      break

    // ---- 自动同步 ----
    case 'autosync:started': {
      // 服务端按保存后的配置运行（空地址行已被丢弃），这里只标记真正会参与的面板
      const ids = (autoSyncConfig.value.panels || [])
        .filter((p) => String(p.panelUrl || '').trim())
        .map((p) => p.id)
      for (const id of ids) {
        patchAutoSyncPanel(id, { lastStatus: 'running', lastError: '', lastWarn: '' })
      }
      autoSyncStatus.value = {
        ...autoSyncStatus.value,
        running: true,
        lastStatus: 'running',
        lastError: '',
        lastWarn: '',
      }
      break
    }
    case 'autosync:panel': {
      // 单个面板出结果就实时更新，不等整轮结束
      if (!data?.panelId) break
      const patch = {
        lastRun: new Date().toISOString(),
        lastStatus: data.status || 'never',
        lastError: data.error || '',
        lastWarn: data.warn || '',
      }
      if (data.status === 'success' || data.status === 'warn') {
        patch.lastPushedCount = data.pushed ?? 0
      }
      patchAutoSyncPanel(data.panelId, patch)
      break
    }
    case 'autosync:skipped':
      autoSyncStatus.value = {
        ...autoSyncStatus.value,
        lastStatus: 'skipped',
        lastWarn: data?.message || '',
      }
      toast(data?.message || '本次没有达标 IP，已跳过推送', 'warning')
      break
    case 'autosync:error':
      autoSyncStatus.value = {
        ...autoSyncStatus.value,
        lastStatus: 'error',
        lastError: data?.message || '',
      }
      toast(data?.message || '自动同步失败', 'error')
      break
    case 'autosync:finished': {
      autoSyncStatus.value = {
        ...autoSyncStatus.value,
        running: false,
        lastStatus: data?.status || autoSyncStatus.value.lastStatus,
        lastError: data?.error || '',
        lastWarn: data?.warn || '',
        nextRun: data?.nextRun || autoSyncStatus.value.nextRun,
      }
      // 以服务端状态为准刷新各面板明细
      refreshAutoSyncStatus()
      const okPanels = data?.succeeded ?? 0
      const failedPanels = data?.failed ?? 0
      switch (data?.status) {
        case 'success':
          toast(`自动同步完成，已推送到 ${okPanels} 个面板`, 'success')
          break
        case 'warn':
          toast(`自动同步完成，已推送到 ${okPanels} 个面板（有告警）`, 'warning')
          break
        case 'partial':
          toast(`同步完成：成功 ${okPanels} 个面板，失败 ${failedPanels} 个面板`, 'warning')
          break
        case 'canceled':
          toast('自动同步已取消', 'info')
          break
        default:
          break
      }
      break
    }

    // ---- 稳定性测试 ----
    case 'stability:start':
      stabilityRunning.value = true
      stabilityResults.value = []
      stabilityProgress.value = { done: 0, total: data?.total || 0 }
      break

    case 'stability:result':
      if (data?.result) {
        stabilityResults.value = [...stabilityResults.value, data.result]
      }
      stabilityProgress.value = { done: data?.done || 0, total: data?.total || 0 }
      break

    case 'stability:done': {
      stabilityRunning.value = false
      const good = stabilityResults.value.filter((r) => r.score === 'S' || r.score === 'A').length
      toast(
        `稳定性测试完成：${good} 个 S/A 级（共 ${stabilityResults.value.length} 个）`,
        good > 0 ? 'success' : 'warning'
      )
      break
    }

    // ---- 优选域名体检 ----
    case 'domain:start':
      domainState.value = { running: true, done: 0, total: data?.total || 0, results: [] }
      break

    case 'domain:result':
      if (data?.result) {
        domainState.value = {
          ...domainState.value,
          done: data.done || 0,
          results: [...domainState.value.results, data.result],
        }
      }
      break

    case 'domain:done': {
      domainState.value = { ...domainState.value, running: false }
      const good = domainState.value.results.filter(
        (r) => r.rating === '推荐' || r.rating === '可用'
      ).length
      toast(
        `优选域名体检完成：${good} 个可用（共 ${domainState.value.results.length} 个）`,
        good > 0 ? 'success' : 'warning'
      )
      // 体检过程中是按完成顺序追加的，跑完后端才会按评级排名。
      // 这里重新拉一次，让表格变成「谁最好」的顺序。
      restoreDomainState()
      break
    }

    case 'update:progress':
      downloadProgress.value = data?.percent || 0
      break

    // ---- ProxyIP 检测 ----
    case 'proxyip:started':
      proxyIPState.value = {
        running: true,
        done: 0,
        total: data?.total || 0,
        okCount: 0,
        directCount: 0,
        localIp: data?.localIp || '',
        domain: data?.domain || '',
        results: [],
        finished: false,
        stopped: false,
        seconds: 0,
      }
      break

    case 'proxyip:progress':
      proxyIPState.value.done = data?.done || 0
      proxyIPState.value.okCount = data?.okCount || 0
      proxyIPState.value.directCount = data?.directCount || 0
      // 本机公网 IP 是第一次进度事件才带上的（它要等一次 HTTPS 往返）
      if (data?.localIp) proxyIPState.value.localIp = data.localIp
      if (data?.result) proxyIPState.value.results.push(data.result)
      break

    case 'proxyip:finished':
      proxyIPState.value = {
        running: false,
        done: data?.done || 0,
        total: data?.total || 0,
        okCount: data?.okCount || 0,
        directCount: data?.directCount || 0,
        localIp: data?.localIp || proxyIPState.value.localIp,
        domain: data?.domain || proxyIPState.value.domain,
        results: data?.results || proxyIPState.value.results,
        finished: true,
        stopped: !!data?.stopped,
        seconds: data?.seconds || 0,
      }
      if (data?.stopped) {
        toast(`检测已停止，${proxyIPState.value.okCount} 个真中转可用`, 'info')
      } else {
        toast(`检测完成，${proxyIPState.value.okCount} 个真中转可用`, 'success')
      }
      break
  }
}

function bindEvents() {
  es = new EventSource('/api/events')
  es.onmessage = (e) => {
    let msg
    try {
      msg = JSON.parse(e.data)
    } catch (_) {
      return
    }
    handleEvent(msg.event, msg.data)
  }
}

// 页面刷新后把上一次的测速结果捞回来。
// 否则「测完 → 刷新 → 优化工具里一个 IP 都没有」，看起来像功能坏了。
async function restoreRunState() {
  try {
    const st = await httpGet('/api/test/status')
    const rs = st?.results || []
    if (st?.running) {
      running.value = true
      phase.value = st.phase || 'ping'
      if (st.progress) progress.value = st.progress
      results.value = rs
      startTimer()
    } else if (rs.length) {
      results.value = rs
      phase.value = 'done'
    }
  } catch (_) { /* 忽略 */ }

  // 稳定性结果同理：跑了几分钟后刷新页面不该丢
  try {
    const st = await httpGet('/api/stability/status')
    const list = st?.results || []
    if (list.length) {
      stabilityResults.value = list
      stabilityProgress.value = {
        done: st.done || list.length,
        total: st.total || list.length,
      }
      stabilityRunning.value = !!st.running
    }
  } catch (_) { /* 忽略 */ }
}

// 页面刷新后把上一次的 ProxyIP 检测结果捞回来，
// 否则跑了几分钟的 562 条结果一刷新就没了
async function restoreProxyIPState() {
  try {
    const st = await httpGet('/api/proxyip/status')
    const rs = st?.results || []
    if (!st?.running && rs.length === 0) return
    proxyIPState.value = {
      running: !!st.running,
      done: st.done || 0,
      total: st.total || 0,
      okCount: rs.filter((r) => r.ok && !r.direct).length,
      directCount: rs.filter((r) => r.ok && r.direct).length,
      localIp: st.localIp || '',
      domain: st.domain || '',
      results: rs,
      finished: !st.running,
      stopped: false,
      seconds: 0,
    }
  } catch (_) { /* 忽略 */ }
}

onMounted(async () => {
  bindEvents()
  await loadConfig()
  await loadE2ECredStatus()
  await loadPoolStatus()
  await loadHistory()
  await restoreRunState()
  await restoreProxyIPState()
  await restoreFetchStatus()
  await restoreDomainState()
  await loadAutoSync()
  try {
    const v = await httpGet('/api/version')
    if (v?.version) version.value = v.version
  } catch (_) { /* 忽略 */ }

  // 延迟检查更新，避免影响启动速度
  setTimeout(checkUpdate, 1500)
})

onBeforeUnmount(() => {
  if (es) {
    es.close()
    es = null
  }
  stopTimer()
})
</script>

<template>
  <v-app>
    <!-- 左侧导航栏 -->
    <v-navigation-drawer permanent width="220" color="surface" class="nav-drawer">
      <div class="brand">
        <v-icon color="primary" size="30">mdi-speedometer</v-icon>
        <div>
          <div class="brand-name">CFSTX</div>
          <div class="brand-sub">Cloudflare 优选测速</div>
        </div>
      </div>

      <v-divider />

      <v-list nav density="comfortable" class="nav-list">
        <v-list-item
          v-for="item in navItems"
          :key="item.key"
          :prepend-icon="item.icon"
          :title="item.title"
          :active="currentPage === item.key"
          color="primary"
          rounded="lg"
          @click="currentPage = item.key"
        />
      </v-list>

      <template #append>
        <v-divider />
        <div class="nav-footer">
          <div class="d-flex align-center justify-space-between mb-2">
            <span class="text-caption text-medium-emphasis">{{ version }}</span>
            <v-btn icon size="x-small" variant="text" title="历史记录" @click="historyOpen = true">
              <v-icon size="16">mdi-history</v-icon>
            </v-btn>
          </div>
          <v-btn
            variant="text"
            size="small"
            block
            prepend-icon="mdi-open-in-new"
            class="justify-start"
            @click="openRepo"
          >
            项目主页
          </v-btn>
        </div>
      </template>
    </v-navigation-drawer>

    <!-- 主内容区 -->
    <v-main class="main-bg">
      <div class="page">
        <!-- 页头 -->
        <div class="page-header">
          <div>
            <h1 class="page-title">{{ currentMeta.title }}</h1>
            <p class="page-desc">{{ currentMeta.desc }}</p>
          </div>
          <v-btn
            v-if="currentPage === 'prefer-ip'"
            variant="text"
            size="small"
            prepend-icon="mdi-restore"
            :disabled="running"
            @click="resetConfig"
          >
            恢复默认
          </v-btn>
        </div>

        <template v-if="currentPage === 'prefer-ip'">
        <!-- 测速操作栏（吸顶） -->
        <v-card class="action-bar" elevation="0">
          <div class="action-inner">
            <v-btn
              v-if="!running"
              color="primary"
              size="large"
              prepend-icon="mdi-play"
              class="px-8"
              @click="start"
            >
              开始测速
            </v-btn>
            <v-btn
              v-else
              color="error"
              size="large"
              prepend-icon="mdi-stop"
              class="px-8"
              @click="stop"
            >
              停止
            </v-btn>

            <v-divider vertical class="mx-2" style="height: 40px" />

            <div class="status-block">
              <div class="status-label">状态</div>
              <div class="d-flex align-center ga-2">
                <span class="status-dot" :class="`bg-${phaseColor}`" />
                <span class="status-value">{{ phaseLabel }}</span>
              </div>
            </div>

            <div class="status-block">
              <div class="status-label">用时</div>
              <div class="status-value mono">{{ elapsed }} s</div>
            </div>

            <div v-if="phase === 'fetch'" class="status-block wide">
              <div class="status-label">正在抓取</div>
              <div class="status-value mono text-truncate">{{ progress.msg || 'bestcf.pages.dev' }}</div>
            </div>

            <div v-if="phase === 'ping'" class="status-block">
              <div class="status-label">可用 IP</div>
              <div class="status-value mono text-success">{{ progress.available }}</div>
            </div>

            <div v-if="phase === 'download'" class="status-block wide">
              <div class="status-label">当前 IP</div>
              <div class="status-value mono">
                {{ progress.ip || '—' }}<span v-if="progress.port" class="text-medium-emphasis">:{{ progress.port }}</span>
              </div>
            </div>

            <div v-if="phase === 'download'" class="status-block">
              <div class="status-label">当前速度</div>
              <div class="status-value mono text-primary">{{ (progress.speed || 0).toFixed(2) }} MB/s</div>
            </div>

            <v-spacer />

            <div class="status-block">
              <div class="status-label">结果</div>
              <div class="status-value mono">{{ results.length }} 个</div>
            </div>
          </div>

          <v-progress-linear
            v-if="running"
            :model-value="progressPercent"
            :color="phase === 'download' ? 'secondary' : 'primary'"
            height="3"
            striped
          />
        </v-card>

        <!-- 进度条 -->
        <v-card v-if="running" class="progress-card" elevation="0">
          <div class="d-flex align-center justify-space-between mb-2">
            <span class="text-body-2 text-medium-emphasis">
              {{ phase === 'fetch' ? '在线 IP 获取进度' : phase === 'probe' ? '域名探测进度' : phase === 'ping' ? '延迟测速进度' : '下载测速进度' }}
            </span>
            <span class="mono text-body-2">
              {{ progress.current }} / {{ progress.total }}
              <span class="text-medium-emphasis ml-2">{{ progressPercent.toFixed(1) }}%</span>
            </span>
          </div>
          <v-progress-linear
            :model-value="progressPercent"
            :color="phase === 'download' ? 'secondary' : 'primary'"
            height="8"
            rounded
            striped
          />
        </v-card>

        <!-- 设置 -->
        <ConfigPanel
          v-model:config="config"
          v-model:secrets="e2eSecrets"
          :e2e-cred-status="e2eCredStatus"
          :pool-count="poolCount"
          :running="running"
          :fetch-status="fetchStatus"
          :fetching-e2e="e2eFetching"
          @pick-ip-file="pickIpFile"
          @fetch-e2e-from-panel="fetchE2EFromPanel"
          @open-bestcf="openBestCF"
          @open-cmliu="openCmliu"
          @open-cfdomains="openCFDomains"
          @apply-preset="applyPreset"
          @fetch-sources="fetchSources"
          @clear-pool="clearPool"
        />

        <!-- 结果 -->
        <ResultTable
          :results="displayResults"
          :total="results.length"
          :loading="running"
          :stability="stabilityResults"
          :stability-running="stabilityRunning"
          :stability-progress="stabilityProgress"
          :default-domain="config.probeDomain || config.e2eHost"
          :e2e-max-latency="config.e2eMaxLatency"
          @export="exportCsv"
          @export-txt="exportTxt"
          @copied="handleCopied"
          @test-stability="startStability"
          @stop-stability="stopStability"
        />
        </template>

        <DomainPanel
          v-else-if="currentPage === 'domains'"
          :state="domainState"
          :default-host="config.probeDomain"
          :disabled="running"
          @start="startDomainCheck"
          @stop="stopDomainCheck"
          @toast="(text, color) => toast(text, color)"
        />

        <ProxyIPPanel
          v-else-if="currentPage === 'proxyip'"
          :state="proxyIPState"
          :speed-testing="running"
          @toast="(text, color) => toast(text, color)"
        />

        <OptimizePanel
          v-else-if="currentPage === 'optimize'"
          :results="results"
          @toast="(text, color) => toast(text, color)"
        />

        <AutoSyncPanel
          v-else-if="currentPage === 'autosync'"
          v-model:config="autoSyncConfig"
          v-model:passwords="autoSyncPasswords"
          :status="autoSyncStatus"
          :saving="autoSyncSaving"
          :testing-id="autoSyncTestingId"
          @save="saveAutoSync"
          @run-now="runAutoSyncNow"
          @test-panel="testAutoSyncPanel"
        />
      </div>
    </v-main>

    <HistoryDialog
      v-model="historyOpen"
      :history="history"
      @load="loadRecord"
      @delete="deleteHistory"
      @clear="clearHistory"
    />

    <v-snackbar
      v-model="snackbar.show"
      :color="snackbar.color"
      timeout="3000"
      location="bottom right"
    >
      {{ snackbar.text }}
    </v-snackbar>

    <!-- 检测到系统代理时的提醒 -->
    <v-dialog v-model="proxyDialog" max-width="520">
      <v-card class="diagnosis-card">
        <v-card-title class="d-flex align-center py-4">
          <v-icon color="warning" class="mr-2">mdi-shield-alert-outline</v-icon>
          <span class="text-h6">检测到系统代理已开启</span>
        </v-card-title>
        <v-divider />
        <v-card-text class="py-5">
          <div class="proxy-addr mono">{{ proxyInfo?.address }}</div>
          <p class="text-body-2 mt-4" style="line-height: 1.75">
            测速流量会经过系统代理。此时得到的<b>延迟</b>和<b>下载速度</b>反映的是
            <b>你的电脑到代理出口</b>的情况，而不是本地网络直连 Cloudflare 的真实质量。
          </p>
          <p class="text-body-2 mt-2" style="line-height: 1.75">
            如果要筛选用于<b>直连</b>的 IP，建议先关闭代理再测速。
          </p>
        </v-card-text>
        <v-divider />
        <v-card-actions class="py-3">
          <v-spacer />
          <v-btn variant="text" @click="proxyDialog = false">取消</v-btn>
          <v-btn color="warning" variant="flat" @click="startAnyway">仍然开始</v-btn>
        </v-card-actions>
      </v-card>
    </v-dialog>

    <!-- 测速结果为 0 时的诊断弹窗 -->
    <v-dialog v-model="diagnosisDialog" max-width="600">
      <v-card class="diagnosis-card" v-if="diagnosis">
        <v-card-title class="d-flex align-center py-4">
          <v-icon color="warning" class="mr-2">mdi-alert-circle-outline</v-icon>
          <span class="text-h6">本次测速没有筛选出任何 IP</span>
        </v-card-title>
        <v-divider />
        <v-card-text class="pt-4">
          <div class="diagnosis-reason">{{ diagnosis.reason }}</div>

          <div class="diagnosis-steps mt-4">
            <div class="diag-row" :class="{ zero: !diagnosis.totalTargets }">
              <span class="diag-label">加载到的测速目标</span>
              <span class="diag-value">{{ diagnosis.totalTargets }}</span>
            </div>
            <div
              v-if="diagnosis.probePassed >= 0"
              class="diag-row"
              :class="{ zero: diagnosis.totalTargets > 0 && !diagnosis.probePassed }"
            >
              <span class="diag-label">域名探测通过</span>
              <span class="diag-value">{{ diagnosis.probePassed }}</span>
            </div>
            <div
              class="diag-row"
              :class="{
                zero:
                  (diagnosis.probePassed < 0 ? diagnosis.totalTargets : diagnosis.probePassed) > 0 &&
                  !diagnosis.available,
              }"
            >
              <span class="diag-label">延迟测速连通</span>
              <span class="diag-value">{{ diagnosis.available }}</span>
            </div>
            <div class="diag-row" :class="{ zero: diagnosis.available > 0 && !diagnosis.afterDelay }">
              <span class="diag-label">通过延迟/丢包过滤</span>
              <span class="diag-value">{{ diagnosis.afterDelay }}</span>
            </div>
            <div class="diag-row" :class="{ zero: diagnosis.afterDelay > 0 && !diagnosis.downloadTested }">
              <span class="diag-label">完成下载测速</span>
              <span class="diag-value">{{ diagnosis.downloadTested }}</span>
            </div>
            <div class="diag-row" :class="{ zero: diagnosis.downloadTested > 0 && !diagnosis.maxSpeed }">
              <span class="diag-label">最高下载速度</span>
              <span class="diag-value">{{ (diagnosis.maxSpeed || 0).toFixed(2) }} MB/s</span>
            </div>
          </div>

          <v-alert type="info" variant="tonal" density="compact" class="mt-4">
            <div class="text-body-2">{{ diagnosis.suggestion }}</div>
          </v-alert>
        </v-card-text>
        <v-card-actions class="px-4 pb-3">
          <v-btn
            variant="tonal"
            size="small"
            prepend-icon="mdi-file-document-outline"
            @click="exportLog"
          >
            导出日志
          </v-btn>
          <v-spacer />
          <v-btn variant="text" @click="diagnosisDialog = false">知道了</v-btn>
        </v-card-actions>
      </v-card>
    </v-dialog>

    <!-- 发现新版本 -->
    <v-dialog v-model="updateDialog" max-width="620">
      <v-card class="update-card">
        <v-card-title class="d-flex align-center py-4">
          <v-icon color="primary" class="mr-2">mdi-update</v-icon>
          <span>发现新版本 {{ updateInfo?.latest }}</span>
        </v-card-title>
        <v-divider />
        <v-card-text>
          <div class="d-flex align-center ga-3 mb-4">
            <v-chip size="small" variant="tonal">当前 {{ updateInfo?.current }}</v-chip>
            <v-icon size="16">mdi-arrow-right</v-icon>
            <v-chip size="small" color="primary" variant="tonal">{{ updateInfo?.latest }}</v-chip>
          </div>
          <div v-if="renderedUpdateBody" class="update-body" v-html="renderedUpdateBody"></div>
          <div v-else class="update-body">暂无更新说明</div>
        </v-card-text>
        <v-divider />

        <v-card-actions v-if="updateState === 'idle'" class="pa-3">
          <v-spacer />
          <v-btn variant="text" @click="updateDialog = false">稍后</v-btn>
          <v-btn color="primary" prepend-icon="mdi-download" @click="startDownload">立即更新</v-btn>
        </v-card-actions>

        <div v-else-if="updateState === 'downloading'" class="px-6 pb-5">
          <div class="d-flex justify-space-between text-caption mb-2">
            <span>正在下载安装包...</span>
            <span class="mono">{{ downloadProgress.toFixed(1) }}%</span>
          </div>
          <v-progress-linear :model-value="downloadProgress" color="primary" height="8" rounded />
        </div>

        <div v-else-if="updateState === 'downloaded'" class="px-6 pb-4">
          <v-alert
            type="info"
            variant="tonal"
            density="compact"
            class="mb-3 text-caption"
          >
            首次更新时 Windows 可能提示「无法验证发布者」，请点击「更多信息」→「仍要运行」继续
          </v-alert>
          <div class="d-flex justify-end ga-2">
            <v-btn variant="text" @click="updateDialog = false">稍后</v-btn>
            <v-btn color="primary" prepend-icon="mdi-cog-play" @click="installUpdate">立即安装</v-btn>
          </div>
        </div>

        <div v-else-if="updateState === 'installing'" class="px-6 pb-5">
          <div class="d-flex align-center ga-2 text-caption">
            <v-progress-circular indeterminate size="16" width="2" color="primary" />
            <span>正在启动安装程序，应用即将退出...</span>
          </div>
        </div>
      </v-card>
    </v-dialog>
  </v-app>
</template>

<style scoped>
.nav-drawer {
  border-right: 1px solid #23232b !important;
}

.brand {
  display: flex;
  align-items: center;
  gap: 12px;
  padding: 20px 20px 18px;
}

.brand-name {
  font-size: 18px;
  font-weight: 700;
  letter-spacing: 0.5px;
  color: #f4f4f5;
  line-height: 1.2;
}

.brand-sub {
  font-size: 11px;
  color: #71717a;
  margin-top: 2px;
}

.nav-list {
  padding: 8px 10px;
}

.nav-footer {
  padding: 12px 16px 16px;
}

.main-bg {
  background: #121216;
}

.page {
  height: 100%;
  overflow-y: auto;
  padding: 24px 28px 32px;
  display: flex;
  flex-direction: column;
  gap: 16px;
}

.page-header {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 16px;
}

.page-title {
  font-size: 24px;
  font-weight: 600;
  color: #f4f4f5;
  margin: 0 0 6px;
}

.page-desc {
  font-size: 13px;
  color: #71717a;
  margin: 0;
}

.action-bar {
  background: #1b1b21 !important;
  border: 1px solid #2a2a33;
  position: sticky;
  top: 0;
  z-index: 10;
}

.action-inner {
  display: flex;
  align-items: center;
  gap: 20px;
  padding: 14px 20px;
}

.status-block {
  min-width: 84px;
}

.status-block.wide {
  min-width: 150px;
}

.status-label {
  font-size: 11px;
  color: #71717a;
  margin-bottom: 3px;
}

.status-value {
  font-size: 14px;
  color: #e4e4e7;
  font-weight: 500;
}

.status-dot {
  width: 8px;
  height: 8px;
  border-radius: 50%;
  display: inline-block;
}

.progress-card {
  background: #1b1b21 !important;
  border: 1px solid #2a2a33;
  padding: 16px 20px;
}

.mono {
  font-family: 'JetBrains Mono', 'Cascadia Code', Consolas, monospace;
  font-variant-numeric: tabular-nums;
}

.update-card {
  background: #1b1b21 !important;
  border: 1px solid #2a2a33;
}

/* 测速诊断弹窗 */
.diagnosis-card {
  background: #1b1b21 !important;
  border: 1px solid #2a2a33;
}

/* 系统代理提醒弹窗 */
.proxy-addr {
  display: inline-block;
  padding: 5px 12px;
  border-radius: 6px;
  background: #26262e;
  border: 1px solid #3a3a46;
  color: #fbbf24;
  font-size: 13px;
}

.diagnosis-reason {
  font-size: 15px;
  color: #fbbf24;
  line-height: 1.6;
}

.diagnosis-steps {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.diag-row {
  display: flex;
  justify-content: space-between;
  align-items: center;
  padding: 9px 12px;
  border-radius: 6px;
  background: #17171c;
  font-size: 13px;
}

.diag-row.zero {
  background: rgba(239, 68, 68, 0.12);
  border-left: 3px solid #ef4444;
}

.diag-label {
  color: #8b8b96;
}

.diag-value {
  font-family: 'Cascadia Mono', 'Consolas', monospace;
  color: #e4e4e7;
  font-weight: 600;
}

.diag-row.zero .diag-value {
  color: #ef4444;
}

.update-body {
  font-size: 13px;
  line-height: 1.7;
  color: #a1a1aa;
  max-height: 320px;
  overflow-y: auto;
  padding: 14px 16px;
  background: #16161a;
  border-radius: 8px;
  border: 1px solid #23232b;
}

.update-body :deep(h1),
.update-body :deep(h2),
.update-body :deep(h3) {
  color: #e4e4e7;
  font-weight: 600;
  margin: 14px 0 8px;
  line-height: 1.4;
}

.update-body :deep(h1) { font-size: 18px; }
.update-body :deep(h2) { font-size: 16px; }
.update-body :deep(h3) { font-size: 14px; }

.update-body :deep(h1:first-child),
.update-body :deep(h2:first-child),
.update-body :deep(h3:first-child) {
  margin-top: 0;
}

.update-body :deep(p) {
  margin: 8px 0;
}

.update-body :deep(ul),
.update-body :deep(ol) {
  padding-left: 20px;
  margin: 8px 0;
}

.update-body :deep(li) {
  margin: 4px 0;
}

.update-body :deep(code) {
  background: #26262e;
  padding: 2px 5px;
  border-radius: 4px;
  font-family: 'JetBrains Mono', 'Cascadia Code', Consolas, monospace;
  font-size: 12px;
  color: #c4b5fd;
}

.update-body :deep(pre) {
  background: #101014;
  padding: 12px;
  border-radius: 6px;
  overflow-x: auto;
  margin: 8px 0;
}

.update-body :deep(pre code) {
  background: none;
  padding: 0;
  color: #d4d4d8;
}

.update-body :deep(a) {
  color: #8b5cf6;
  text-decoration: none;
}

.update-body :deep(a:hover) {
  text-decoration: underline;
}

.update-body :deep(table) {
  border-collapse: collapse;
  width: 100%;
  margin: 10px 0;
  font-size: 12px;
}

.update-body :deep(th),
.update-body :deep(td) {
  border: 1px solid #2a2a33;
  padding: 6px 10px;
  text-align: left;
}

.update-body :deep(th) {
  background: #22222a;
  color: #d4d4d8;
  font-weight: 600;
}

.update-body :deep(blockquote) {
  border-left: 3px solid #3a3a45;
  padding-left: 12px;
  margin: 8px 0;
  color: #71717a;
}

.update-body :deep(hr) {
  border: none;
  border-top: 1px solid #2a2a33;
  margin: 12px 0;
}

.update-body :deep(strong) {
  color: #e4e4e7;
  font-weight: 600;
}
</style>
