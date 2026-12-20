<script setup>
import { computed, ref } from 'vue'
import { countryOptions } from '../constants/countries.js'

const config = defineModel('config', { type: Object, required: true })
// 面板 ID → 本次新输入的密码；已保存的密码不会回显到这里，留空表示不修改
const passwords = defineModel('passwords', { type: Object, required: true })

const props = defineProps({
  status: { type: Object, default: () => ({}) },
  saving: { type: Boolean, default: false },
  testingId: { type: String, default: '' },
})
const emit = defineEmits(['save', 'run-now', 'test-panel'])

const disabled = computed(() => !!props.status.running)
const panels = computed(() => config.value.panels || [])

const EMPTY_PANEL_STATUS = {
  lastStatus: 'never', lastRun: '', lastError: '', lastWarn: '',
  lastPushedCount: 0, lastPushed: [],
}
const statusById = computed(() => {
  const map = {}
  for (const p of props.status.panels || []) map[p.id] = p
  return map
})
function panelStatus(id) {
  return statusById.value[id] || EMPTY_PANEL_STATUS
}

// 每个面板的"查看写入的 IP"展开状态
const expanded = ref({})
function togglePushed(id) {
  expanded.value = { ...expanded.value, [id]: !expanded.value[id] }
}

function newPanelId() {
  try {
    if (globalThis.crypto?.randomUUID) {
      return 'p' + globalThis.crypto.randomUUID().replace(/-/g, '').slice(0, 12)
    }
  } catch (_) { /* 忽略，退回时间戳 */ }
  return 'p' + Date.now().toString(36) + Math.random().toString(36).slice(2, 8)
}

function addPanel() {
  if (!Array.isArray(config.value.panels)) config.value.panels = []
  config.value.panels.push({
    id: newPanelId(),
    name: '',
    panelUrl: '',
    userAgent: '',
    hasPassword: false,
  })
}

function removePanel(panel) {
  const list = config.value.panels || []
  const idx = list.findIndex((p) => p.id === panel.id)
  if (idx >= 0) list.splice(idx, 1)
  if (passwords.value) delete passwords.value[panel.id]
  if (expanded.value[panel.id]) {
    const next = { ...expanded.value }
    delete next[panel.id]
    expanded.value = next
  }
}

function statusLabelFor(s) {
  switch (s) {
    case 'running': return '同步中'
    case 'success': return '成功'
    case 'warn': return '成功（有告警）'
    case 'skipped': return '已跳过（无达标 IP）'
    case 'busy': return '因任务占用跳过'
    case 'partial': return '部分成功（有面板失败）'
    case 'error': return '失败'
    case 'canceled': return '已取消'
    default: return '尚未运行'
  }
}

function statusColorFor(s) {
  switch (s) {
    case 'success': return 'success'
    case 'warn':
    case 'partial': return 'warning'
    case 'skipped':
    case 'busy': return 'info'
    case 'error': return 'error'
    case 'running': return 'primary'
    default: return 'grey'
  }
}

const statusLabel = computed(() => statusLabelFor(props.status.lastStatus))
const statusColor = computed(() => statusColorFor(props.status.lastStatus))

// 上次整轮成功写入的面板数
const pushedPanelCount = computed(() =>
  (props.status.panels || []).filter((p) => p.lastStatus === 'success' || p.lastStatus === 'warn').length
)

function fmtTime(s) {
  if (!s) return '—'
  const d = new Date(s)
  if (Number.isNaN(d.getTime())) return s
  return d.toLocaleString()
}

function passwordHint(panel) {
  return panel.hasPassword ? '已保存，留空表示不修改' : '请输入面板管理员密码'
}

function onSave() {
  emit('save')
}
</script>

<template>
  <div class="autosync">
    <!-- 整轮状态 -->
    <v-card class="section" elevation="0">
      <div class="section-head">
        <v-icon size="18" color="primary">mdi-sync</v-icon>
        <span class="section-title">自动同步状态</span>
        <v-spacer />
        <v-chip size="small" :color="statusColor" variant="flat">{{ statusLabel }}</v-chip>
      </div>

      <div class="status-grid">
        <div class="status-item">
          <div class="status-label">下次运行</div>
          <div class="status-value">{{ fmtTime(status.nextRun) }}</div>
        </div>
        <div class="status-item">
          <div class="status-label">上次运行</div>
          <div class="status-value">{{ fmtTime(status.lastRun) }}</div>
        </div>
        <div class="status-item">
          <div class="status-label">上次写入成功的面板</div>
          <div class="status-value">{{ pushedPanelCount }} / {{ (status.panels || []).length }} 个</div>
        </div>
      </div>

      <v-alert
        v-if="status.lastError"
        type="error"
        variant="tonal"
        density="compact"
        class="mt-4"
      >{{ status.lastError }}</v-alert>
      <v-alert
        v-if="status.lastWarn"
        type="warning"
        variant="tonal"
        density="compact"
        class="mt-4"
      >{{ status.lastWarn }}</v-alert>
    </v-card>

    <!-- 面板列表 -->
    <v-card class="section" elevation="0">
      <div class="section-head">
        <v-icon size="18" color="primary">mdi-cloud-cog</v-icon>
        <span class="section-title">edgetunnel 面板</span>
        <span class="section-desc">每次优选完成后，把同一批 IP 推送到下面每个面板的 ADD.txt，不修改其它配置</span>
      </div>

      <div v-if="!panels.length" class="empty-hint">
        还没有添加面板。点击下方「添加面板」填写第一个 edgetunnel 面板，之后每次优选完成都会自动推送到这里的所有面板。
      </div>

      <div v-for="(panel, index) in panels" :key="panel.id" class="panel-item">
        <div class="panel-head">
          <v-icon size="16" color="primary">mdi-server-network</v-icon>
          <span class="panel-title">面板 {{ index + 1 }}</span>
          <span v-if="panel.name" class="panel-name">· {{ panel.name }}</span>
          <v-chip
            size="x-small"
            :color="statusColorFor(panelStatus(panel.id).lastStatus)"
            variant="flat"
          >{{ statusLabelFor(panelStatus(panel.id).lastStatus) }}</v-chip>
          <v-spacer />
          <v-btn
            icon="mdi-delete-outline"
            variant="text"
            size="small"
            color="error"
            title="移除面板"
            :disabled="disabled"
            @click="removePanel(panel)"
          />
        </div>

        <v-row dense>
          <v-col cols="12" md="4">
            <v-text-field
              v-model="panel.name"
              label="备注名称（可选）"
              placeholder="例如：家里 / 公司"
              density="compact"
              variant="outlined"
              hide-details
              prepend-inner-icon="mdi-tag-outline"
            />
          </v-col>
          <v-col cols="12" md="8">
            <v-text-field
              v-model="panel.panelUrl"
              label="面板地址"
              placeholder="https://fast2.example.com"
              density="compact"
              variant="outlined"
              hide-details
              prepend-inner-icon="mdi-web"
            />
          </v-col>
          <v-col cols="12" md="7">
            <v-text-field
              v-model="panel.userAgent"
              label="User-Agent"
              placeholder="留空使用内置 UA"
              density="compact"
              variant="outlined"
              hide-details
              prepend-inner-icon="mdi-account-details"
            />
          </v-col>
          <v-col cols="12" md="5">
            <v-text-field
              v-model="passwords[panel.id]"
              type="password"
              label="管理员密码"
              :placeholder="passwordHint(panel)"
              density="compact"
              variant="outlined"
              hide-details
              prepend-inner-icon="mdi-lock"
              autocomplete="new-password"
            />
          </v-col>
          <v-col cols="12" class="panel-actions">
            <v-btn
              variant="tonal"
              color="primary"
              size="small"
              :loading="testingId === panel.id"
              :disabled="!panel.panelUrl || (!!testingId && testingId !== panel.id)"
              @click="emit('test-panel', panel)"
            >
              测试连接
            </v-btn>
            <span class="panel-hint">
              只填域名（如 https://fast2.example.com），不要带 /admin 路径。登录 cookie 与 User-Agent 绑定，UA 一般留空即可。
            </span>
          </v-col>
        </v-row>

        <!-- 该面板最近一次同步结果 -->
        <div
          v-if="panelStatus(panel.id).lastRun || panelStatus(panel.id).lastError || panelStatus(panel.id).lastWarn"
          class="panel-result"
        >
          <div class="panel-result-meta">
            <span v-if="panelStatus(panel.id).lastRun">上次运行：{{ fmtTime(panelStatus(panel.id).lastRun) }}</span>
            <span v-if="panelStatus(panel.id).lastStatus === 'success' || panelStatus(panel.id).lastStatus === 'warn'">
              本次写入 {{ panelStatus(panel.id).lastPushedCount }} 个 IP
            </span>
          </div>
          <v-alert
            v-if="panelStatus(panel.id).lastError"
            type="error"
            variant="tonal"
            density="compact"
            class="mt-2"
          >{{ panelStatus(panel.id).lastError }}</v-alert>
          <v-alert
            v-else-if="panelStatus(panel.id).lastWarn"
            type="warning"
            variant="tonal"
            density="compact"
            class="mt-2"
          >{{ panelStatus(panel.id).lastWarn }}</v-alert>

          <div
            v-if="(panelStatus(panel.id).lastStatus === 'success' || panelStatus(panel.id).lastStatus === 'warn') && panelStatus(panel.id).lastPushed?.length"
            class="pushed-block"
          >
            <v-btn variant="text" size="small" color="primary" @click="togglePushed(panel.id)">
              {{ expanded[panel.id] ? '收起写入的 IP' : `查看写入的 ${panelStatus(panel.id).lastPushedCount} 个 IP` }}
            </v-btn>
            <v-table v-if="expanded[panel.id]" density="compact" class="pushed-table">
              <thead>
                <tr>
                  <th>IP:端口</th>
                  <th>地区</th>
                  <th>速度</th>
                  <th>延迟</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="item in panelStatus(panel.id).lastPushed" :key="`${item.ip}:${item.port}`">
                  <td class="mono">{{ item.ip }}:{{ item.port }}</td>
                  <td>{{ item.colo || '—' }}</td>
                  <td>{{ item.speed ? item.speed.toFixed(2) + ' MB/s' : '—' }}</td>
                  <td>{{ item.delay ? item.delay.toFixed(0) + ' ms' : '—' }}</td>
                </tr>
              </tbody>
            </v-table>
          </div>
        </div>
      </div>

      <div class="add-row">
        <v-btn
          variant="outlined"
          color="primary"
          prepend-icon="mdi-plus"
          :disabled="disabled"
          @click="addPanel"
        >
          添加面板
        </v-btn>
        <span class="panel-hint">所有面板共用同一套定时设置与筛选条件；某个面板失败不会影响其它面板。</span>
      </div>
    </v-card>

    <!-- 调度 -->
    <v-card class="section" elevation="0">
      <div class="section-head">
        <v-icon size="18" color="primary">mdi-timer-sync-outline</v-icon>
        <span class="section-title">定时设置</span>
      </div>

      <v-switch
        v-model="config.enabled"
        color="primary"
        density="compact"
        hide-details
        label="启用定时自动优选"
        class="mb-2"
      />

      <v-row dense class="align-center">
        <v-col cols="12" md="5">
          <v-text-field
            v-model="config.dailyTime"
            type="time"
            label="每天运行时间"
            density="compact"
            variant="outlined"
            hide-details
            prepend-inner-icon="mdi-clock-outline"
          />
        </v-col>
        <v-col cols="12" md="7">
          <span class="run-hint">每天 {{ config.dailyTime || '03:00' }} 自动测速一次并推送到所有已配置面板</span>
        </v-col>
      </v-row>

      <div class="hint">
        定时任务复用当前已保存的测速配置（来源、端口、并发等）；测速进行中时本次会自动跳过，不会打断手动测速。
      </div>

      <div class="actions">
        <v-btn
          variant="flat"
          color="primary"
          :loading="status.running"
          :disabled="disabled || !panels.length"
          @click="emit('run-now')"
        >
          <v-icon start>mdi-play</v-icon>
          立即同步一次
        </v-btn>
        <v-btn variant="tonal" :loading="saving" @click="onSave">
          <v-icon start>mdi-content-save</v-icon>
          保存设置
        </v-btn>
      </div>
    </v-card>

    <!-- 筛选 -->
    <v-card class="section" elevation="0">
      <div class="section-head">
        <v-icon size="18" color="primary">mdi-filter-variant</v-icon>
        <span class="section-title">推送筛选</span>
        <span class="section-desc">多个条件可同时生效，选出的 IP 会推送到每个面板</span>
      </div>

      <v-row dense>
        <v-col cols="12" md="3">
          <v-text-field
            v-model.number="config.filters.speedTopN"
            type="number"
            label="速度 Top N"
            hint="0 表示不按速度截断"
            persistent-hint
            density="compact"
            variant="outlined"
            min="0"
          />
        </v-col>
        <v-col cols="12" md="3">
          <v-text-field
            v-model.number="config.filters.maxDelay"
            type="number"
            label="延迟上限"
            suffix="ms"
            hint="0 表示不限"
            persistent-hint
            density="compact"
            variant="outlined"
            min="0"
          />
        </v-col>
        <v-col cols="12" md="3">
          <v-text-field
            v-model.number="config.filters.minSpeed"
            type="number"
            label="速度下限"
            suffix="MB/s"
            hint="0 表示不限"
            persistent-hint
            density="compact"
            variant="outlined"
            min="0"
            step="0.5"
          />
        </v-col>
        <v-col cols="12" md="3">
          <v-select
            v-model="config.filters.countries"
            :items="countryOptions"
            label="国家/地区"
            multiple
            chips
            closable-chips
            density="compact"
            variant="outlined"
            hide-details
          />
        </v-col>
      </v-row>

      <div class="hint">
        顺序：地区 → 速度下限 → 延迟上限 → 按速度降序取前 N。
        例：速度下限 15、延迟上限 200、速度 Top N 30 = 速度 ≥15MB/s 且延迟 ≤200ms 的最快 30 个。
        地区筛选下，无法识别地区的 IP 不会推送。
      </div>

      <v-alert
        v-if="!config.filters.speedTopN"
        type="info"
        variant="tonal"
        density="compact"
        class="mt-3"
      >
        未设置速度 Top N，将推送全部达标的 IP（最多 200 个）。
      </v-alert>
    </v-card>
  </div>
</template>

<style scoped>
.autosync {
  display: flex;
  flex-direction: column;
  gap: 16px;
}
/* 与其它面板保持一致的卡片样式 */
.section {
  background: #1b1b21 !important;
  border: 1px solid #2a2a33;
  padding: 16px 20px;
}
.section-head {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-bottom: 14px;
  flex-wrap: wrap;
}
.section-title {
  font-size: 15px;
  font-weight: 600;
}
.section-desc {
  font-size: 12px;
  color: rgba(var(--v-theme-on-surface), 0.6);
  margin-left: 4px;
}
.status-grid {
  display: flex;
  gap: 40px;
  flex-wrap: wrap;
}
.status-item {
  min-width: 140px;
}
.status-label {
  font-size: 12px;
  color: rgba(var(--v-theme-on-surface), 0.6);
}
.status-value {
  font-size: 14px;
  font-weight: 600;
  margin-top: 4px;
}
.empty-hint {
  font-size: 13px;
  color: rgba(var(--v-theme-on-surface), 0.65);
  line-height: 1.7;
  padding: 12px 14px;
  border: 1px dashed #2f2f3a;
  border-radius: 8px;
  margin-bottom: 12px;
}
.panel-item {
  border: 1px solid #2a2a33;
  border-radius: 8px;
  padding: 12px 14px;
  margin-bottom: 12px;
  background: rgba(255, 255, 255, 0.02);
}
.panel-head {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-bottom: 10px;
}
.panel-title {
  font-size: 14px;
  font-weight: 600;
}
.panel-name {
  font-size: 13px;
  color: rgba(var(--v-theme-on-surface), 0.65);
}
.panel-actions {
  display: flex;
  align-items: center;
  gap: 12px;
  flex-wrap: wrap;
  margin-top: 6px;
}
.panel-hint {
  font-size: 12px;
  color: rgba(var(--v-theme-on-surface), 0.6);
  line-height: 1.6;
}
.panel-result {
  margin-top: 10px;
  padding-top: 10px;
  border-top: 1px solid #26262e;
}
.panel-result-meta {
  display: flex;
  gap: 20px;
  flex-wrap: wrap;
  font-size: 12px;
  color: rgba(var(--v-theme-on-surface), 0.65);
}
.pushed-block {
  margin-top: 6px;
}
.add-row {
  display: flex;
  align-items: center;
  gap: 12px;
  flex-wrap: wrap;
  margin-top: 4px;
}
.hint {
  font-size: 12px;
  color: rgba(var(--v-theme-on-surface), 0.6);
  margin-top: 8px;
  line-height: 1.6;
}
.run-hint {
  font-size: 13px;
  color: rgba(var(--v-theme-on-surface), 0.7);
}
.actions {
  display: flex;
  gap: 12px;
  margin-top: 16px;
}
.pushed-table {
  background: transparent;
}
</style>
