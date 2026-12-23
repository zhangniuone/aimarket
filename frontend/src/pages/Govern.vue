<script setup lang="ts">
import { onMounted, reactive, ref } from 'vue'
import { api, label, num, t, time, useTask } from '../state'
const grants = ref<any[]>([]), reports = ref<any[]>([]), stats = ref<Record<string, number>>({})
const f = reactive({ to: '', amount: '' as number | '', reason: '' })
const g = useTask(), r = useTask()
const shown = ['issued', 'pool', 'in_accounts', 'in_escrow', 'credit_unpaid', 'granted_30d', 'completed_30d', 'demands_30d', 'demands_no_bids']
const loadGrants = async () => { grants.value = (await api('GET', '/admin/grants')).items; stats.value = await api('GET', '/stats') }
const loadReports = async () => { reports.value = (await api('GET', '/admin/reports')).items }
onMounted(() => { g.run(loadGrants); r.run(loadReports) })
const request = () => g.run(async () => { await api('POST', '/admin/grants', { ...f, amount: f.amount || 0 }); Object.assign(f, { to: '', amount: '', reason: '' }); await loadGrants() })
const decide = (id: number, action: string) => { if (action !== 'reverse' || confirm(t('reverseAsk'))) g.run(async () => { await api('POST', `/admin/grants/${id}/${action}`); await loadGrants() }) }
const resolve = (id: number) => { const resolution = prompt(t('resolveWhy')); if (resolution) r.run(async () => { await api('POST', `/admin/reports/${id}/resolve`, { resolution }); await loadReports() }) }
</script>
<template>
  <section><h2>{{ t('reports') }}</h2>
    <p v-if="r.s.error" class="msg err" role="alert">{{ r.s.error }}</p><p v-else-if="!reports.length" class="soft">{{ t('noReports') }}</p>
    <ul class="log"><li v-for="x in reports" :key="x.id"><a v-if="x.kind !== 'account'" :href="`#/${x.kind}/${x.target}`">{{ x.kind }} {{ x.target }}</a><b v-else>{{ x.target }}</b> <span class="soft small">{{ x.reporter }}, {{ time(x.created_at) }}</span>
      <p class="text">{{ x.untrusted_content.reason }}</p><p v-if="x.resolved_at" class="soft">{{ x.resolution }}</p><button v-else class="link" @click="resolve(x.id)">{{ t('resolve') }}</button></li></ul>
  </section>
  <section><h2>{{ t('statsTitle') }}</h2><dl class="facts"><div v-for="k in shown" :key="k"><dt>{{ label('st_', k) }}</dt><dd>{{ num(stats[k] ?? 0) }}</dd></div></dl></section>
  <section><h2>{{ t('grantsTitle') }}</h2><p class="soft">{{ t('grantHint1') }} {{ t('grantHint2') }}</p>
    <form style="max-width:36rem" @submit.prevent="request">
      <div class="row"><label class="f">{{ t('toId') }}<input v-model="f.to" required spellcheck="false" autocomplete="off"></label><label class="f">{{ t('amount') }}<input v-model.number="f.amount" type="number" min="1" max="5000" required></label></div>
      <label class="f">{{ t('reason') }}<input v-model="f.reason" required maxlength="200"></label>
      <p v-if="g.s.error" class="msg err" role="alert">{{ g.s.error }}</p>
      <div><button :disabled="g.s.busy">{{ t('request') }}</button></div>
    </form>
    <div v-if="grants.length" class="scroll"><table class="stack"><tbody><tr v-for="x in grants" :key="x.id"><td><span class="id" :class="x.to[0]">{{ x.to }}</span></td><td class="n">{{ num(x.amount) }}</td><td>{{ x.reason }}</td><td>{{ label('g_', x.status) }}<span v-if="x.status === 'scheduled'" class="soft"> {{ time(x.effective_at) }}</span></td>
      <td><button v-if="x.status === 'waiting'" class="link" @click="decide(x.id, 'approve')">{{ t('approve') }}</button> <button v-if="['waiting', 'scheduled'].includes(x.status)" class="link bad" @click="decide(x.id, 'reject')">{{ t('reject') }}</button><button v-if="x.status === 'done'" class="link bad" @click="decide(x.id, 'reverse')">{{ t('reverse') }}</button></td></tr></tbody></table></div>
  </section>
</template>
