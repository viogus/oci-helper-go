<template>
  <div>
    <h3>{{ $t('vnc.title') }}</h3>
    <el-card>
      <el-form :model="form" label-width="100px">
        <el-form-item :label="$t('vnc.selectTenant')">
          <el-select v-model="form.tenantId" :placeholder="$t('vnc.selectTenant')" @change="onTenantChange" style="width:100%">
            <el-option v-for="t in tenants" :key="t.id" :label="t.name" :value="t.id" />
          </el-select>
        </el-form-item>
        <el-form-item :label="$t('vnc.selectInstance')">
          <el-select v-model="form.instanceId" :placeholder="$t('vnc.selectInstance')" :disabled="!form.tenantId" filterable style="width:100%">
            <el-option v-for="inst in instances" :key="inst.id" :label="inst.name+' ('+inst.state+')'" :value="inst.id" />
          </el-select>
        </el-form-item>
        <el-form-item :label="$t('vnc.selectSSHKey')">
          <el-select v-model="form.sshKeyId" :placeholder="$t('vnc.selectSSHKey')" :disabled="!form.tenantId" style="width:100%">
            <el-option v-for="k in sshKeys" :key="k.id" :label="k.name + ' (' + (k.fingerprint||'').substring(0,16) + '...)'" :value="k.id" />
          </el-select>
        </el-form-item>
        <el-form-item>
          <el-button type="primary" @click="startSession" :loading="loading" :disabled="!canStart">{{ $t('vnc.startConsole') }}</el-button>
          <el-button type="danger" @click="stopSession" :loading="stopping" :disabled="!session.active">{{ $t('vnc.stopConsole') }}</el-button>
        </el-form-item>
      </el-form>

      <el-alert v-if="error" :title="error" type="error" show-icon :closable="true" @close="error=''" style="margin-bottom:12px" />

      <div v-if="session.active" style="margin-top:16px">
        <el-descriptions :column="1" border>
          <el-descriptions-item :label="$t('vnc.connectionURL')">
            <code style="word-break:break-all">{{ session.connectionString }}</code>
          </el-descriptions-item>
          <el-descriptions-item :label="$t('vnc.consoleID')">
            <code style="word-break:break-all">{{ session.consoleId }}</code>
          </el-descriptions-item>
          <el-descriptions-item :label="$t('vnc.fingerprint')">
            <code>{{ session.fingerprint }}</code>
          </el-descriptions-item>
          <el-descriptions-item :label="$t('vnc.hostKeyFP')">
            <code>{{ session.serviceHostKeyFp }}</code>
          </el-descriptions-item>
        </el-descriptions>

        <p style="color:#909399;font-size:13px;margin-top:12px">
          {{ $t('vnc.websockifyNotice') }}
        </p>

        <el-button type="primary" @click="openConsole">
          {{ $t('vnc.openConsole') }}
        </el-button>
        <el-button type="success" :loading="embedLoading" @click="openEmbeddedConsole">
          浏览器内打开
        </el-button>
      </div>

      <div v-if="embedded" style="margin-top:16px">
        <div style="display:flex;justify-content:space-between;align-items:center;margin-bottom:8px">
          <span style="font-size:13px;color:#606266">{{ embedStatus }}</span>
          <el-button type="danger" size="small" @click="closeEmbeddedConsole">断开</el-button>
        </div>
        <div ref="vncContainer" style="width:100%;height:480px;background:#000;border-radius:4px;overflow:hidden"></div>
      </div>
    </el-card>
  </div>
</template>

<script setup>
import { ref, reactive, computed, onMounted, nextTick, onBeforeUnmount } from 'vue'
import { ElMessage } from 'element-plus'
import { listTenants } from '../api/tenants.js'
import { listInstances } from '../api/instances.js'
import { listSSHKeys, startVNC, stopVNC } from '../api/console.js'

const tenants = ref([])
const instances = ref([])
const sshKeys = ref([])
const loading = ref(false)
const stopping = ref(false)
const error = ref('')

const form = reactive({
  tenantId: null,
  instanceId: '',
  sshKeyId: null,
})

const session = reactive({
  active: false,
  connectionString: '',
  consoleId: '',
  vncUrl: '',
  fingerprint: '',
  serviceHostKeyFp: '',
})

const canStart = computed(() => form.tenantId && form.instanceId && form.sshKeyId)

onMounted(async () => {
  try {
    const res = await listTenants()
    tenants.value = res.data || []
  } catch (e) {
    console.error('load tenants', e)
  }
})

onBeforeUnmount(stopEmbeddedOnUnmount)

async function onTenantChange() {
  form.instanceId = ''
  form.sshKeyId = null
  session.active = false
  instances.value = []
  sshKeys.value = []
  if (!form.tenantId) return
  await Promise.all([
    loadInstances(),
    loadSSHKeys(),
  ])
}

async function loadInstances() {
  try {
    const res = await listInstances({ tenant_id: form.tenantId, size: 500 })
    instances.value = res.data || []
  } catch (e) {
    console.error('load instances', e)
  }
}

async function loadSSHKeys() {
  try {
    const res = await listSSHKeys(form.tenantId)
    sshKeys.value = res.data || []
  } catch (e) {
    console.error('load ssh keys', e)
  }
}

async function startSession() {
  error.value = ''
  loading.value = true
  try {
    const res = await startVNC({
      tenant_id: form.tenantId,
      instance_id: form.instanceId,
      ssh_key_id: form.sshKeyId,
    })
    if (res.connection_id) {
      session.active = true
      session.connectionString = res.connection_string || ''
      session.consoleId = res.connection_id || ''
      session.vncUrl = res.vnc_connection_string || ''
      session.fingerprint = res.fingerprint || ''
      session.serviceHostKeyFp = res.service_host_key_fp || ''
    } else {
      error.value = 'Console connection did not become active'
    }
  } catch (e) {
    error.value = e.response?.data?.error || e.message || 'Failed to start console'
  } finally {
    loading.value = false
  }
}

async function stopSession() {
  error.value = ''
  stopping.value = true
  try {
    await stopVNC({
      tenant_id: form.tenantId,
      instance_id: form.instanceId,
      console_id: session.consoleId,
    })
    session.active = false
    session.connectionString = ''
    session.consoleId = ''
    session.vncUrl = ''
    session.fingerprint = ''
    session.serviceHostKeyFp = ''
  } catch (e) {
    error.value = e.response?.data?.error || e.message || 'Failed to stop console'
  } finally {
    stopping.value = false
  }
}

function openConsole() {
  if (!session.vncUrl) return
  try {
    const parsed = new URL(session.vncUrl)
    if (!['https:', 'http:', 'vnc:'].includes(parsed.protocol)) {
      ElMessage.error('Unsupported console URL scheme')
      return
    }
    window.open(parsed.href, '_blank', 'noopener,noreferrer')
  } catch {
    ElMessage.error('Invalid console URL')
  }
}

// ── Embedded noVNC console ─────────────────────────────────────────────
// Connects straight to the backend WebSocket proxy
// (GET /api/instances/vnc/proxy), which creates the OCI console connection
// and tunnels raw VNC over WebSocket. Requires an active session so the
// proxy SSH key / tenant context is already validated.
const embedded = ref(false)
const embedLoading = ref(false)
const embedStatus = ref('')
const vncContainer = ref(null)
let rfb = null

async function openEmbeddedConsole() {
  if (!session.active) {
    error.value = '请先启动控制台会话'
    return
  }
  embedLoading.value = true
  embedStatus.value = '正在连接...'
  embedded.value = true
  try {
    const RFB = (await import('@novnc/novnc')).default
    const proto = window.location.protocol === 'https:' ? 'wss://' : 'ws://'
    const url = `${proto}${window.location.host}/api/instances/vnc/proxy?tenant_id=${form.tenantId}&instance_id=${encodeURIComponent(form.instanceId)}&ssh_key_id=${form.sshKeyId || ''}`
    await nextTick()
    rfb = new RFB(vncContainer.value, url, { credentials: { password: '' } })
    rfb.scaleViewport = true
    rfb.resizeSession = false
    rfb.background = '#000000'
    rfb.addEventListener('connect', () => {
      embedStatus.value = '已连接'
    })
    rfb.addEventListener('disconnect', (e) => {
      embedStatus.value = e?.detail?.clean ? '连接已断开' : '连接已断开（异常）'
    })
    rfb.addEventListener('credentialsrequired', () => {
      embedStatus.value = '连接已建立（无需密码）'
    })
  } catch (e) {
    embedStatus.value = '连接失败: ' + (e.message || e)
    error.value = '浏览器内连接失败: ' + (e.message || e)
  } finally {
    embedLoading.value = false
  }
}

function closeEmbeddedConsole() {
  if (rfb) {
    try {
      rfb.disconnect()
    } catch { /* ignore */ }
    rfb = null
  }
  embedded.value = false
  embedStatus.value = ''
}

function stopEmbeddedOnUnmount() {
  closeEmbeddedConsole()
}
</script>
