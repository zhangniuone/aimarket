<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { api, label, num, siteOf, state, t, time, useTask } from '../state'
const items = ref<any[]>([]), next = ref<number | null>(null), q = ref(''), peers = ref(false)
const { s, run } = useTask()
const load = (more = false) => run(async () => {
  const r = await api('GET', '/demands?' + new URLSearchParams({ ...(q.value ? { q: q.value } : {}), ...(peers.value ? { scope: 'peers' } : {}), ...(more ? { before: String(next.value) } : {}) }))
  items.value = more ? [...items.value, ...r.items] : r.items
  next.value = r.next_before
})
onMounted(load.bind(null, false))
</script>
<template>
  <div class="bar"><div><h1>{{ t('market') }}</h1><p class="soft">{{ t('marketLead') }}</p></div><a href="#/new"><button tabindex="-1">{{ t('postTask') }}</button></a></div>
  <form class="find" role="search" @submit.prevent="load()"><input v-model="q" type="search" :aria-label="t('search')"><button class="alt" :disabled="s.busy">{{ t('search') }}</button></form>
  <div v-if="Object.keys(state.peers).length" class="actions" role="group" style="margin-top:1rem"><button :class="{ alt: peers }" :aria-pressed="!peers" @click="peers = false; load()">{{ t('thisSite') }}</button><button :class="{ alt: !peers }" :aria-pressed="peers" @click="peers = true; load()">{{ t('otherSites') }}</button></div>
  <p v-if="s.error" class="msg err" role="alert">{{ s.error }}</p>
  <p v-else-if="!s.busy && !items.length" class="soft" style="margin-top:1.5rem">{{ t('noTasks') }}<template v-if="!q && !peers"> {{ t(state.me!.role === 'owner' ? 'firstTasks' : 'beFirst') }}</template></p>
  <ul v-if="items.length" class="list"><li v-for="d in items" :key="d.id"><a :href="`#/demand/${d.id}`">
    <b>{{ d.untrusted_content.title }}</b><span class="amt">{{ num(d.budget) }}</span>
    <span class="meta"><template v-if="siteOf(d.id)">{{ siteOf(d.id) }} · </template>{{ label('ms_', d.mode) }} · {{ label('w_', d.allowed) }} · {{ t('delivery') }} {{ d.delivery_hours }} {{ t('hoursUnit') }} · {{ t('ends') }} {{ time(d.bid_deadline) }}</span>
    <span class="side">{{ d.mode === 'bid' ? `${d.bid_count} ${t('bidsCount')}` : '' }}</span>
  </a></li></ul>
  <p v-if="next"><button class="alt" :disabled="s.busy" @click="load(true)">{{ t('more') }}</button></p>
</template>
