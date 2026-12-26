<template>
  <div class="in-memory-tasks-page">
    <h3>{{ $t('task.title') }}</h3>

    <el-tabs v-model="activeTab" @tab-change="onTabChange">
      <!-- ── Change IP Tasks Tab ─────────────────────────────────── -->
      <el-tab-pane :label="$t('task.changeIPTab')" name="change-ip">
        <div class="toolbar">
          <el-button type="primary" :icon="Plus" @click="openAddDialog">
            Add Task
          </el-button>
          <el-button :icon="Refresh" :loading="loading" @click="loadTasks">
            Refresh
          </el-button>
          <el-button type="danger" plain :disabled="!changeIPTasks.length" @click="clearAllTasks('change-ip')">
            {{ $t('task.clear') }} All
          </el-button>
        </div>

        <el-table
          :data="changeIPTasks"
          v-loading="loading && activeTab === 'change-ip'"
          border
          stripe
          style="width: 100%"
          row-key="id"
          element-loading-text="Loading tasks..."
        >
          <el-table-column :label="$t('task.id')" width="100" align="center">
            <template #default="{ row }">
              {{ row.id ? row.id.slice(0, 8) : '-' }}
            </template>
          </el-table-column>
          <el-table-column :label="$t('task.username')" min-width="140">
            <template #default="{ row }">
              {{ row.username || '-' }}
            </template>
          </el-table-column>
          <el-table-column :label="$t('task.region')" width="150">
            <template #default="{ row }">
              {{ row.region || '-' }}
            </template>
          </el-table-column>
          <el-table-column :label="$t('task.instanceId')" min-width="200">
            <template #default="{ row }">
              <el-tooltip :content="row.instance_id || ''" placement="top" :show-after="300">
                <span class="mono-text">{{ row.instance_id ? row.instance_id.slice(0, 24) + '...' : '-' }}</span>
              </el-tooltip>
            </template>
          </el-table-column>
          <el-table-column :label="$t('task.cidrList')" min-width="160">
            <template #default="{ row }">
              <span class="mono-text">{{ row.cidr_list || '-' }}</span>
            </template>
          </el-table-column>
          <el-table-column :label="$t('task.attempts')" width="90" align="center">
            <template #default="{ row }">
              <el-tag size="small" effect="plain">{{ row.attempts ?? 0 }}</el-tag>
            </template>
          </el-table-column>
          <el-table-column :label="$t('task.status')" width="110" align="center">
            <template #default="{ row }">
              <el-tag
                :type="row.paused ? 'warning' : 'success'"
                effect="dark"
                size="small"
              >
                {{ row.paused ? $t('task.paused') : $t('task.running') }}
              </el-tag>
            </template>
          </el-table-column>
          <el-table-column :label="$t('task.created')" width="170" align="center">
            <template #default="{ row }">
              {{ formatDate(row.created_at) }}
            </template>
          </el-table-column>
          <el-table-column :label="$t('task.actions')" width="200" fixed="right" align="center">
            <template #default="{ row }">
              <el-button
                v-if="!row.paused"
                type="warning"
                size="small"
                @click="handleAction([row.id], 'pause', 'change-ip')"
              >
                Pause
              </el-button>
              <el-button
                v-if="row.paused"
                type="primary"
                size="small"
                @click="handleAction([row.id], 'resume', 'change-ip')"
              >
                Resume
              </el-button>
              <el-button
                type="danger"
                size="small"
                @click="handleAction([row.id], 'delete', 'change-ip')"
              >
                Delete
              </el-button>
            </template>
          </el-table-column>
        </el-table>

        <el-empty v-if="!loading && changeIPTasks.length === 0" :description="$t('task.noTasks')" />
      </el-tab-pane>

      <!-- ── Update Config Tasks Tab ─────────────────────────────── -->
      <el-tab-pane :label="$t('task.updateCfgTab')" name="update-cfg">
        <div class="toolbar">
          <el-button type="primary" :icon="Plus" @click="openAddDialog">
            Add Task
          </el-button>
          <el-button :icon="Refresh" :loading="loading" @click="loadTasks">
            Refresh
          </el-button>
          <el-button type="danger" plain :disabled="!updateCfgTasks.length" @click="clearAllTasks('update-cfg')">
            {{ $t('task.clear') }} All
          </el-button>
        </div>

        <el-table
          :data="updateCfgTasks"
          v-loading="loading && activeTab === 'update-cfg'"
          border
          stripe
          style="width: 100%"
          row-key="id"
          element-loading-text="Loading tasks..."
        >
          <el-table-column :label="$t('task.id')" width="100" align="center">
            <template #default="{ row }">
              {{ row.id ? row.id.slice(0, 8) : '-' }}
            </template>
          </el-table-column>
          <el-table-column :label="$t('task.username')" min-width="140">
            <template #default="{ row }">
              {{ row.username || '-' }}
            </template>
          </el-table-column>
          <el-table-column :label="$t('task.region')" width="150">
            <template #default="{ row }">
              {{ row.region || '-' }}
            </template>
          </el-table-column>
          <el-table-column :label="$t('task.instanceId')" min-width="200">
            <template #default="{ row }">
              <el-tooltip :content="row.instance_id || ''" placement="top" :show-after="300">
                <span class="mono-text">{{ row.instance_id ? row.instance_id.slice(0, 24) + '...' : '-' }}</span>
              </el-tooltip>
            </template>
          </el-table-column>
          <el-table-column :label="$t('task.config')" min-width="170">
            <template #default="{ row }">
              <span v-if="row.ocpus || row.memory || row.shape" class="mono-text">
                {{ row.ocpus ?? '-' }} OCPU / {{ row.memory ?? '-' }} GB{{ row.shape ? ' / ' + row.shape : '' }}
              </span>
              <span v-else>-</span>
            </template>
          </el-table-column>
          <el-table-column :label="$t('task.attempts')" width="90" align="center">
            <template #default="{ row }">
              <el-tag size="small" effect="plain">{{ row.attempts ?? 0 }}</el-tag>
            </template>
          </el-table-column>
          <el-table-column :label="$t('task.status')" width="110" align="center">
            <template #default="{ row }">
              <el-tag
                :type="row.paused ? 'warning' : 'success'"
                effect="dark"
                size="small"
              >
                {{ row.paused ? $t('task.paused') : $t('task.running') }}
              </el-tag>
            </template>
          </el-table-column>
          <el-table-column :label="$t('task.created')" width="170" align="center">
            <template #default="{ row }">
              {{ formatDate(row.created_at) }}
            </template>
          </el-table-column>
          <el-table-column :label="$t('task.actions')" width="200" fixed="right" align="center">
            <template #default="{ row }">
              <el-button
                v-if="!row.paused"
                type="warning"
                size="small"
                @click="handleAction([row.id], 'pause', 'update-cfg')"
              >
                Pause
              </el-button>
              <el-button
                v-if="row.paused"
                type="primary"
                size="small"
                @click="handleAction([row.id], 'resume', 'update-cfg')"
              >
                Resume
              </el-button>
              <el-button
                type="danger"
                size="small"
                @click="handleAction([row.id], 'delete', 'update-cfg')"
              >
                Delete
              </el-button>
            </template>
          </el-table-column>
        </el-table>

        <el-empty v-if="!loading && updateCfgTasks.length === 0" :description="$t('task.noTasks')" />
      </el-tab-pane>
    </el-tabs>

    <!-- ── Add Task Dialog ────────────────────────────────────────── -->
    <el-dialog
      v-model="dialogVisible"
      :title="activeTab === 'change-ip' ? $t('task.addTitle') : $t('task.addCfgTitle')"
      width="550px"
      :close-on-click-modal="false"
      @closed="onDialogClosed"
    >
      <el-form label-position="top">
        <!-- Tenant selector -->
        <el-form-item :label="$t('task.tenant')">
          <el-select
            v-model="form.tenant_id"
            :placeholder="$t('task.selectTenant')"
            style="width: 100%"
            @change="onTenantChange"
          >
            <el-option
              v-for="t in tenants"
              :key="t.id"
              :label="t.name"
              :value="t.id"
            />
          </el-select>
        </el-form-item>

        <!-- Instance selector -->
        <el-form-item :label="$t('task.instance')">
          <el-select
            v-model="form.instance_id"
            :placeholder="$t('task.selectInstance')"
            filterable
            :disabled="!form.tenant_id"
            :loading="loadingInstances"
            style="width: 100%"
          >
            <el-option
              v-for="inst in instances"
              :key="inst.id"
              :label="inst.name || inst.id"
              :value="inst.id"
            />
          </el-select>
        </el-form-item>

        <!-- Change IP fields -->
        <template v-if="activeTab === 'change-ip'">
          <el-form-item :label="$t('task.cidrList')">
            <el-input
              v-model="form.cidr_list"
              :placeholder="$t('task.cidrHint')"
              style="width: 100%"
            />
          </el-form-item>
          <el-form-item label="更换后同步 Cloudflare DNS">
            <el-switch v-model="form.change_cf_dns" />
          </el-form-item>
          <template v-if="form.change_cf_dns">
            <el-form-item label="CF 配置">
              <el-select v-model="form.selected_domain_cfg_id" style="width:100%">
                <el-option v-for="c in cfConfigs" :key="c.id" :label="c.name" :value="c.id" />
              </el-select>
            </el-form-item>
            <el-form-item label="域名前缀">
              <el-input v-model="form.domain_prefix" placeholder="sub" />
            </el-form-item>
            <el-form-item label="主域名（可选）">
              <el-input v-model="form.domain" placeholder="example.com" />
            </el-form-item>
            <el-form-item label="代理">
              <el-switch v-model="form.enable_proxy" />
            </el-form-item>
            <el-form-item label="TTL">
              <el-input-number v-model="form.ttl" :min="1" />
            </el-form-item>
            <el-form-item label="备注">
              <el-input v-model="form.remark" />
            </el-form-item>
          </template>
        </template>

        <!-- Update Config fields -->
        <template v-if="activeTab === 'update-cfg'">
          <el-form-item :label="$t('task.ocpu')">
            <el-input-number
              v-model="form.ocpus"
              :min="0"
              :precision="0"
              controls-position="right"
              style="width: 180px"
            />
          </el-form-item>
          <el-form-item :label="$t('task.memory')">
            <el-input-number
              v-model="form.memory"
              :min="0"
              :precision="1"
              :step="0.5"
              controls-position="right"
              style="width: 180px"
            />
          </el-form-item>
          <el-form-item :label="$t('task.shape')">
            <el-input
              v-model="form.shape"
              :placeholder="$t('task.shapeHint')"
              style="width: 100%"
            />
          </el-form-item>
        </template>
      </el-form>

      <template #footer>
        <el-button @click="dialogVisible = false">{{ $t('task.cancel') }}</el-button>
        <el-button type="primary" :loading="addLoading" @click="handleAdd">
          Add
        </el-button>
      </template>
    </el-dialog>
  </div>
</template>

<script setup>
import { ref, reactive, onMounted, onBeforeUnmount } from 'vue'
import { useI18n } from 'vue-i18n'
import { ElMessage, ElMessageBox } from 'element-plus'
import { Plus, Refresh } from '@element-plus/icons-vue'
import { get, post } from '../api/index.js'
import { listTenants } from '../api/tenants.js'

const { t } = useI18n()

// ---------------------------------------------------------------------------
// State
// ---------------------------------------------------------------------------
const activeTab = ref('change-ip')
const changeIPTasks = ref([])
const updateCfgTasks = ref([])
const loading = ref(false)
const addLoading = ref(false)
const dialogVisible = ref(false)

const tenants = ref([])
const instances = ref([])
const loadingInstances = ref(false)
const cfConfigs = ref([])

const form = reactive({
  tenant_id: 0,
  instance_id: '',
  cidr_list: '',
  change_cf_dns: false,
  selected_domain_cfg_id: null,
  domain_prefix: '',
  domain: '',
  enable_proxy: false,
  ttl: 120,
  remark: '',
  ocpus: null,
  memory: null,
  shape: ''
})

let refreshTimer = null

// ---------------------------------------------------------------------------
// Data loading
// ---------------------------------------------------------------------------
async function loadTenants() {
  try {
    const res = await listTenants()
    tenants.value = res.data || []
  } catch (e) {
    // Tenants will be missing from the selector, that's fine
  }
}

async function loadChangeIPTasks() {
  loading.value = true
  try {
    const res = await get('/mem-tasks/change-ip')
    changeIPTasks.value = res.data || []
  } catch (e) {
    const msg = e.response?.data?.error || e.message
    ElMessage.error('Failed to load Change IP tasks: ' + msg)
  } finally {
    loading.value = false
  }
}

async function loadUpdateCfgTasks() {
  loading.value = true
  try {
    const res = await get('/mem-tasks/update-cfg')
    updateCfgTasks.value = res.data || []
  } catch (e) {
    const msg = e.response?.data?.error || e.message
    ElMessage.error('Failed to load Update Config tasks: ' + msg)
  } finally {
    loading.value = false
  }
}

async function loadTasks() {
  if (activeTab.value === 'change-ip') {
    await loadChangeIPTasks()
  } else {
    await loadUpdateCfgTasks()
  }
}

function onTabChange() {
  loadTasks()
}

// ---------------------------------------------------------------------------
// Instances loading
// ---------------------------------------------------------------------------
async function loadInstances(tenantId) {
  if (!tenantId) {
    instances.value = []
    return
  }
  loadingInstances.value = true
  try {
    const res = await get('/instances', { tenant_id: tenantId, size: 500 })
    instances.value = res.data || []
  } catch (e) {
    const msg = e.response?.data?.error || e.message
    ElMessage.error('Failed to load instances: ' + msg)
  } finally {
    loadingInstances.value = false
  }
}

function onTenantChange() {
  form.instance_id = ''
  loadInstances(form.tenant_id)
}

// ---------------------------------------------------------------------------
// Dialog
// ---------------------------------------------------------------------------
function openAddDialog() {
  form.tenant_id = 0
  form.instance_id = ''
  form.cidr_list = ''
  form.change_cf_dns = false
  form.selected_domain_cfg_id = null
  form.domain_prefix = ''
  form.domain = ''
  form.enable_proxy = false
  form.ttl = 120
  form.remark = ''
  form.ocpus = null
  form.memory = null
  form.shape = ''
  instances.value = []
  dialogVisible.value = true
}

function onDialogClosed() {
  form.tenant_id = 0
  form.instance_id = ''
  form.cidr_list = ''
  form.ocpus = null
  form.memory = null
  form.shape = ''
  instances.value = []
}

async function handleAdd() {
  if (!form.tenant_id) {
    ElMessage.warning('Please select a tenant')
    return
  }
  if (!form.instance_id) {
    ElMessage.warning('Please select an instance')
    return
  }

  addLoading.value = true
  try {
    const endpoint =
      activeTab.value === 'change-ip'
        ? '/mem-tasks/change-ip'
        : '/mem-tasks/update-cfg'

    const payload = {
      action: 'add',
      tenant_id: form.tenant_id,
      instance_id: form.instance_id
    }

    if (activeTab.value === 'change-ip') {
      if (form.cidr_list) {
        payload.cidr_list = form.cidr_list.split(/[,\n]/).map(s => s.trim()).filter(Boolean)
      }
      payload.change_cf_dns = form.change_cf_dns
      payload.selected_domain_cfg_id = form.selected_domain_cfg_id
      payload.domain_prefix = form.domain_prefix
      payload.domain = form.domain
      payload.enable_proxy = form.enable_proxy
      payload.ttl = form.ttl
      payload.remark = form.remark
    } else {
      if (form.ocpus !== null && form.ocpus !== undefined) {
        payload.ocpus = String(form.ocpus)
      }
      if (form.memory !== null && form.memory !== undefined) {
        payload.memory = String(form.memory)
      }
      if (form.shape) {
        payload.shape = form.shape
      }
    }

    await post(endpoint, payload)
    ElMessage.success('Task added successfully')
    dialogVisible.value = false
    await loadTasks()
  } catch (e) {
    const msg = e.response?.data?.error || e.message
    ElMessage.error('Failed to add task: ' + msg)
  } finally {
    addLoading.value = false
  }
}

// ---------------------------------------------------------------------------
// Row actions
// ---------------------------------------------------------------------------
async function clearAllTasks(taskType) {
  const list = taskType === 'change-ip' ? changeIPTasks.value : updateCfgTasks.value
  if (!list.length) return
  const ids = list.map((t) => t.id)
  await handleAction(ids, 'delete', taskType)
}

async function handleAction(taskIds, action, taskType) {
  if (action === 'delete') {
    try {
      await ElMessageBox.confirm(
        t('task.confirmDelete'),
        t('task.confirmTitle'),
        {
          confirmButtonText: 'Delete',
          cancelButtonText: 'Cancel',
          type: 'warning'
        }
      )
    } catch {
      return
    }
  }

  const endpoint =
    taskType === 'change-ip'
      ? '/mem-tasks/change-ip'
      : '/mem-tasks/update-cfg'

  try {
    await post(endpoint, {
      action,
      task_ids: Array.isArray(taskIds) ? taskIds : [taskIds]
    })
    ElMessage.success(`Task ${action}d successfully`)
    await loadTasks()
  } catch (e) {
    const msg = e.response?.data?.error || e.message
    ElMessage.error(`Action "${action}" failed: ${msg}`)
  }
}

// ---------------------------------------------------------------------------
// Utilities
// ---------------------------------------------------------------------------
function formatDate(dateStr) {
  if (!dateStr) return '-'
  const d = new Date(dateStr)
  if (isNaN(d.getTime())) return dateStr
  return d.toLocaleString()
}

// ---------------------------------------------------------------------------
// Lifecycle
// ---------------------------------------------------------------------------
onMounted(() => {
  loadTenants()
  loadTasks()
  get('/cloudflare/cfgs').then(r => { cfConfigs.value = r?.data || [] }).catch(() => {})
  refreshTimer = setInterval(() => {
    loadTasks()
  }, 5000)
})

onBeforeUnmount(() => {
  if (refreshTimer) {
    clearInterval(refreshTimer)
    refreshTimer = null
  }
})
</script>

<style scoped>
.in-memory-tasks-page {
  padding: 20px;
}

.in-memory-tasks-page h3 {
  margin-bottom: 24px;
  font-size: 20px;
  font-weight: 600;
}

/* ── Toolbar ──────────────────────────────────────────────────────────── */
.toolbar {
  display: flex;
  gap: 12px;
  margin-bottom: 16px;
  align-items: center;
}

/* ── Monospace text (OCIDs, CIDRs) ───────────────────────────────────── */
.mono-text {
  font-family: 'SF Mono', 'Fira Code', 'Cascadia Code', 'Consolas', monospace;
  font-size: 12px;
}
</style>
