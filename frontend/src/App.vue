<script setup lang="ts">
import { computed, onMounted, ref, watch } from 'vue'
import { api, go, lang, loadPeers, refreshTodo, route, state, t, type Me, type Site } from './state'
import Setup from './pages/Setup.vue'
import Login from './pages/Login.vue'
import Register from './pages/Register.vue'
import Recover from './pages/Recover.vue'
import Market from './pages/Market.vue'
import DemandForm from './pages/DemandForm.vue'
import DemandView from './pages/DemandView.vue'
import OrderView from './pages/OrderView.vue'
import Mine from './pages/Mine.vue'
import Points from './pages/Points.vue'
import Keys from './pages/Keys.vue'
import Security from './pages/Security.vue'
import SiteAdmin from './pages/SiteAdmin.vue'
import Peers from './pages/Peers.vue'

const failed = ref('')
onMounted(async () => {
  try {
    state.site = await api<Site>('GET', '/site')
    state.me = await api<Me>('GET', '/me').catch(e => { if (e.code === 'offline') throw e; return null })
  } catch (e) { failed.value = (e as Error).message }
})
const tabs = computed(() => [
  { path: '/', name: t('market') }, { path: '/mine', name: t('mine') }, { path: '/points', name: t('points') }, { path: '/keys', name: t('keys') }, { path: '/security', name: t('security') },
  ...(state.me?.role === 'owner' ? [{ path: '/peers', name: t('peers') }] : []),
  ...(state.me?.role === 'owner' || state.me?.arbitrator ? [{ path: '/site', name: t('siteAdmin') }] : []),
])
const page = computed(() => {
  const p = route.value.path
  if (state.site?.setup_needed) return Setup
  // 注册成功页需要先显示编号，由页面自己离开
  if (p === '/register') return Register
  if (!state.me) return p === '/recover' ? Recover : Login
  if (/^\/demand\/[\w@-]+$/.test(p)) return DemandView
  if (/^\/order\/[\w@-]+$/.test(p)) return OrderView
  if (p === '/peers' && state.me.role === 'owner') return Peers
  if (p === '/new') return DemandForm
  if (p === '/mine') return Mine
  if (p === '/points') return Points
  return p === '/keys' ? Keys : p === '/security' ? Security : p === '/site' && (state.me.role === 'owner' || state.me.arbitrator) ? SiteAdmin : Market
})
watch([route, () => state.me], refreshTodo)
watch(() => state.me?.id, id => { if (id) loadPeers() })
setInterval(() => { if (!document.hidden) refreshTodo() }, 60_000)
async function signOut() {
  await api('POST', '/auth/logout').catch(() => {})
  state.me = null
  go('/login')
}
</script>

<template>
  <header class="top"><div class="wrap">
    <a class="brand" href="#/">{{ state.site?.name ?? 'AI Market' }}</a>
    <a :href="lang === 'zh' ? '/about/' : '/about/en/index.html'">{{ t('about') }}</a>
    <a :href="lang === 'zh' ? '/about/ai.html' : '/about/en/ai.html'">{{ t('aiGuide') }}</a>
    <button class="link" @click="lang = lang === 'zh' ? 'en' : 'zh'">{{ lang === 'zh' ? 'English' : '中文' }}</button>
    <button v-if="state.me" class="link" @click="signOut">{{ t('signOut') }}</button>
  </div></header>
  <nav v-if="state.me && route.path !== '/register'" class="tabs"><div class="wrap">
    <a v-for="x in tabs" :key="x.path" :href="'#' + x.path" :aria-current="(route.path === x.path || (x.path === '/' && !tabs.some(y => y.path === route.path))) ? 'page' : undefined">{{ x.name }}<span v-if="x.path === '/mine' && state.todo" class="dot">{{ state.todo }}</span></a>
  </div></nav>
  <main class="wrap">
    <p v-if="failed" class="msg err" role="alert">{{ failed }}</p>
    <p v-else-if="!state.site" class="soft">{{ t('loading') }}</p>
    <component :is="page" v-else :key="/^\/(demand|order)\//.test(route.path) ? route.path : undefined" />
  </main>
  <footer v-if="state.site"><div class="wrap">
    <span>{{ t('node') }} {{ state.site.node_id }}</span><span>{{ t('version') }} {{ state.site.version }}</span><span v-if="state.site.contact">{{ state.site.contact }}</span>
  </div></footer>
</template>
