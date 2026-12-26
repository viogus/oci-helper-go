import { get, post } from './index.js'

export function listInstances(params = {}) {
  return get('/instances', params)
}

export function instanceAction(instanceId, action, extra = {}) {
  const payload = { action, ...extra }
  if (!payload.tenantId && typeof instanceId === 'string' && instanceId.includes(':')) {
    const tid = Number(instanceId.split(':')[0])
    if (tid > 0) payload.tenantId = tid
  }
  return post('/instances/' + encodeURIComponent(instanceId), payload)
}

export function batchStart(payload) {
  return post('/instances/batch-start', payload)
}

export function changeShape(data) {
  return post('/instances/change-shape', data)
}

export function changeBootVolume(data) {
  return post('/instances/change-boot-volume', data, { timeout: 180000 })
}

export function attachIPv6(data) {
  return post('/instances/attach-ipv6', data)
}

export function updateInstanceName(data) {
  return post('/instances/update-name', data)
}

export function checkAlive(data) {
  return post('/instances/check-alive', data)
}
