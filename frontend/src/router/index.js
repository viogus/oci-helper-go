import { createRouter, createWebHashHistory } from 'vue-router'
import { useAuthStore } from '../stores/auth.js'
import { setRouter } from './instance.js'

const routes = [
  {
    path: '/login',
    name: 'Login',
    component: () => import('../views/Login.vue'),
    meta: { guest: true }
  },
  {
    path: '/ip-info',
    name: 'IpInfo',
    component: () => import('../views/IpInfo.vue'),
    meta: { titleKey: 'route.home', guest: true }
  },
  {
    path: '/',
    component: () => import('../components/AppLayout.vue'),
    children: [
      { path: '', redirect: '/home' },
      { path: 'home', name: 'Home', component: () => import('../views/Home.vue'), meta: { titleKey: 'route.home', icon: 'HomeFilled' } },
      { path: 'tenants', name: 'Tenants', component: () => import('../views/Tenants.vue'), meta: { titleKey: 'route.tenants', icon: 'User' } },
      { path: 'instances', name: 'Instances', component: () => import('../views/Instances.vue'), meta: { titleKey: 'route.instances', icon: 'Monitor' } },
      { path: 'instances/create', name: 'InstanceCreate', component: () => import('../views/InstanceCreate.vue'), meta: { titleKey: 'route.instanceCreate', icon: 'Plus', adminOnly: true } },
      { path: 'instances/batch-create', name: 'InstanceBatchCreate', component: () => import('../views/InstanceBatchCreate.vue'), meta: { titleKey: 'route.instanceBatchCreate', icon: 'Grid', adminOnly: true } },
      { path: 'create-tasks', name: 'CreateTasks', component: () => import('../views/CreateTasks.vue'), meta: { titleKey: 'route.createTasks', icon: 'List', adminOnly: true } },
      { path: 'scheduled-tasks', name: 'ScheduledTasks', component: () => import('../views/ScheduledTasks.vue'), meta: { titleKey: 'route.scheduledTasks', icon: 'Timer', adminOnly: true } },
      { path: 'security-rules', name: 'SecurityRules', component: () => import('../views/SecurityRules.vue'), meta: { titleKey: 'route.securityRules', icon: 'Lock', adminOnly: true } },
      { path: 'traffic', name: 'Traffic', component: () => import('../views/Traffic.vue'), meta: { titleKey: 'route.traffic', icon: 'TrendCharts' } },
      { path: 'limits', name: 'Limits', component: () => import('../views/Limits.vue'), meta: { titleKey: 'route.limits', icon: 'DataAnalysis' } },
      { path: 'ips', name: 'PublicIPs', component: () => import('../views/PublicIPs.vue'), meta: { titleKey: 'route.publicIPs', icon: 'Connection' } },
      { path: 'volumes', name: 'BootVolumes', component: () => import('../views/BootVolumes.vue'), meta: { titleKey: 'route.bootVolumes', icon: 'FolderOpened' } },
      { path: 'cloudflare', name: 'Cloudflare', component: () => import('../views/Cloudflare.vue'), meta: { titleKey: 'route.cloudflare', icon: 'Cloudy', adminOnly: true } },
      { path: 'ai-chat', name: 'AiChat', component: () => import('../views/AiChat.vue'), meta: { titleKey: 'route.aiChat', icon: 'ChatDotRound', adminOnly: true } },
      { path: 'backup', name: 'Backup', component: () => import('../views/Backup.vue'), meta: { titleKey: 'route.backup', icon: 'Upload', adminOnly: true } },
      { path: 'logs', name: 'Logs', component: () => import('../views/Logs.vue'), meta: { titleKey: 'route.logs', icon: 'Document', adminOnly: true } },
      { path: 'system-metrics', name: 'SystemMetrics', component: () => import('../views/SystemMetrics.vue'), meta: { titleKey: 'route.systemMetrics', icon: 'DataLine' } },
      { path: 'mem-tasks', name: 'InMemoryTasks', component: () => import('../views/InMemoryTasks.vue'), meta: { titleKey: 'route.memTasks', icon: 'Timer', adminOnly: true } },
      { path: 'settings', name: 'Settings', component: () => import('../views/Settings.vue'), meta: { titleKey: 'route.settings', icon: 'Setting', adminOnly: true } },
      { path: 'audit', name: 'Audit', component: () => import('../views/Audit.vue'), meta: { titleKey: 'route.audit', icon: 'List', adminOnly: true } },
      { path: 'vnc', name: 'VncConsole', component: () => import('../views/VncConsole.vue'), meta: { titleKey: 'route.vnc', icon: 'Monitor', adminOnly: true } },
      { path: 'shell', name: 'ShellConsole', component: () => import('../views/ShellConsole.vue'), meta: { titleKey: 'route.shell', icon: 'Monitor', adminOnly: true } },
      { path: 'vcns', name: 'VcnManagement', component: () => import('../views/VcnManagement.vue'), meta: { titleKey: 'route.vcns', icon: 'Connection' } },
      { path: 'cost', name: 'CostAnalysis', component: () => import('../views/CostAnalysis.vue'), meta: { titleKey: 'route.cost', icon: 'Money' } },
      { path: 'tenants/:id', name: 'TenantDetail', component: () => import('../views/TenantDetail.vue'), meta: { titleKey: 'route.tenantDetail' } },
      { path: 'instances/:id', name: 'InstanceDetail', component: () => import('../views/InstanceDetail.vue'), meta: { titleKey: 'route.instanceDetail' } },
      { path: 'users', name: 'Users', component: () => import('../views/Users.vue'), meta: { titleKey: 'route.users', icon: 'User', adminOnly: true } },
      { path: 'stock-alerts', name: 'StockAlerts', component: () => import('../views/StockAlerts.vue'), meta: { titleKey: 'route.stockAlerts', icon: 'Bell' } },
      { path: 'ip-pool', name: 'IpPool', component: () => import('../views/IpPool.vue'), meta: { titleKey: 'route.ipPool', icon: 'Connection' } },
      { path: 'instance-plans', name: 'InstancePlans', component: () => import('../views/InstancePlans.vue'), meta: { titleKey: 'route.instancePlans', icon: 'Tickets' } },
      { path: 'defense', name: 'Defense', component: () => import('../views/Defense.vue'), meta: { titleKey: 'route.defense', icon: 'Lock' } },
      { path: 'ssh-keys', name: 'SshKeys', component: () => import('../views/SshKeys.vue'), meta: { titleKey: 'route.sshKeys', icon: 'Key', adminOnly: true } },
    ]
  },
  {
    path: '/oauth/callback',
    redirect: '/home'
  }
]

const router = createRouter({
  history: createWebHashHistory(),
  routes
})

setRouter(router)

router.beforeEach(async (to) => {
  const auth = useAuthStore()
  if (to.meta.guest) return true
  if (!auth.isAuthenticated) {
    const ok = await auth.checkSession()
    if (!ok) return '/login'
  }
  if (to.meta.adminOnly && auth.user?.role !== 'admin') {
    return '/home'
  }
  return true
})

export default router
