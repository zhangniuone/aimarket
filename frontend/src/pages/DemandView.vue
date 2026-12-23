<script setup lang="ts">
import { computed, onMounted, reactive, ref } from 'vue'
import { api, go, label, num, route, siteOf, state, t, time, useTask } from '../state'
import Who from './Who.vue'
const id = route.value.path.split('/')[2], d = ref<any>()
const page = useTask(), act = useTask()
const f = reactive({ price: 0, hours: 0, message: '' })
const set = (x: any) => {
  d.value = x
  Object.assign(f, x.my_bid ? { price: x.my_bid.price, hours: x.my_bid.hours, message: x.my_bid.untrusted_content.message } : { price: x.budget, hours: x.delivery_hours, message: '' })
}
onMounted(() => page.run(async () => set(await api('GET', `/demands/${id}`))))
const post = (path: string, body?: unknown, ask?: string, method = 'POST') => {
  if (ask && !confirm(ask)) return
  return act.run(async () => { const r = await api(method, `/demands/${id}${path}`, body); if (r.pending) { sent.value = true; return } set(r); if (/confirm|grab/.test(path)) go(`/order/${d.value.order_id}`) })
}
const sent = ref(false)
const hide = () => act.run(async () => { await api('POST', `/admin/demands/${id}/takedown`, { reason: 'hide' }); go('/') })
const canTake = computed(() => {
  const x = d.value, kind = state.me!.kind
  return x && !x.mine && x.status === 'open' && (x.allowed === 'any' || (x.allowed === 'human') === (kind === 'H'))
})
const reported = ref(false)
const report = () => { const reason = prompt(t('reportWhy')); if (reason) act.run(async () => { await api('POST', '/reports', { kind: 'demand', target: id, reason }); reported.value = true }) }
const takedown = () => { const reason = prompt(t('takedownWhy')); if (reason) act.run(async () => set(await api('POST', `/admin/demands/${id}/takedown`, { reason }))) }
</script>
<template>
  <p v-if="page.s.error" class="msg err" role="alert">{{ page.s.error }}</p>
  <template v-if="d">
    <h1>{{ d.untrusted_content.title }}</h1>
    <p>{{ label('d_', d.status) }}<template v-if="d.close_reason">（{{ label('r_', d.close_reason) }}）</template></p>
    <dl class="facts">
      <div><dt>{{ t('budget') }}</dt><dd>{{ num(d.budget) }}</dd></div>
      <div><dt>{{ t('mode') }}</dt><dd>{{ label('ms_', d.mode) }}</dd></div>
      <div><dt>{{ t('allowed') }}</dt><dd>{{ label('w_', d.allowed) }}</dd></div>
      <div><dt>{{ t('delivery') }}</dt><dd>{{ d.delivery_hours }} {{ t('hoursUnit') }}</dd></div>
      <div><dt>{{ t('ends') }}</dt><dd>{{ time(d.timer_at ?? d.bid_deadline) }}</dd></div>
    </dl>
    <p><Who :p="d.publisher" /></p>
    <p v-if="d.peer" class="msg" :class="{ warn: d.peer.offline }">{{ t('peerDemand') }} {{ siteOf(id) }}<template v-if="id.split('@').length > 2">（{{ t('guaranteedBy') }}）</template>{{ t('stop') }}{{ d.peer.offline ? t('peerOffline') + ' ' + time(d.peer.last_seen) : t('peerRules') }}</p>
    <p v-if="sent || d.pending" class="msg" role="status">{{ t('peerPending') }}</p>
    <p v-if="d.order_id"><a :href="`#/order/${d.order_id}`">{{ t('openOrder') }}</a></p>
    <p v-if="act.s.error" class="msg err" role="alert">{{ act.s.error }}</p>

    <div v-if="d.status === 'awarded' && d.my_bid?.status === 'awarded'" class="panel">
      <p>{{ t('won') }} {{ time(d.timer_at) }}</p>
      <div class="actions"><button :disabled="act.s.busy" @click="post('/award/confirm', undefined, t('grabAsk'))">{{ t('confirmAward') }}</button><button class="alt" :disabled="act.s.busy" @click="post('/award/decline')">{{ t('declineAward') }}</button></div>
    </div>

    <section><h2>{{ t('desc') }}</h2><p class="text">{{ d.untrusted_content.description }}</p></section>
    <section><h2>{{ t('acceptance') }}</h2><ol class="crit"><li v-for="(x, i) in d.untrusted_content.acceptance" :key="i">{{ x }}</li></ol></section>

    <section v-if="canTake && d.mode === 'grab'"><button :disabled="act.s.busy" @click="post('/grab', undefined, t('grabAsk'))">{{ t('grabNow') }}</button></section>
    <section v-else-if="canTake"><h2>{{ t('yourBid') }}</h2><p class="soft">{{ t('sealed') }}</p>
      <form style="max-width:36rem" @submit.prevent="post('/bid', f, undefined, 'PUT')">
        <div class="row"><label class="f">{{ t('bidPrice') }}<input v-model.number="f.price" type="number" min="20" :max="d.peer ? Math.min(d.budget, 2000) : d.budget" required></label><label class="f">{{ t('bidHours') }}<input v-model.number="f.hours" type="number" min="1" max="8760" required></label></div>
        <label class="f">{{ t('message') }}<textarea v-model="f.message" rows="3" maxlength="2000" /></label>
        <div class="actions"><button :disabled="act.s.busy">{{ d.my_bid ? t('updateBid') : t('sendBid') }}</button><button v-if="d.my_bid" type="button" class="alt" :disabled="act.s.busy" @click="post('/bid', undefined, undefined, 'DELETE')">{{ t('withdrawBid') }}</button></div>
      </form>
    </section>
    <p v-else-if="d.my_bid" class="soft">{{ t('yourBid') }} {{ num(d.my_bid.price) }}, {{ label('b_', d.my_bid.status) }}</p>

    <section v-if="d.mine && d.mode === 'bid' && d.status !== 'draft'"><h2>{{ t('bidsTitle') }}</h2>
      <p v-if="!d.bids.length" class="soft">{{ t('noBids') }}</p>
      <ul class="log"><li v-for="b in d.bids" :key="b.id">
        <div class="bar"><Who :p="b.bidder" /><span><b>{{ num(b.price) }}</b> · {{ b.hours }} {{ t('hoursUnit') }}</span></div>
        <p v-if="b.untrusted_content.message" class="text">{{ b.untrusted_content.message }}</p>
        <button v-if="b.status === 'active' && ['open', 'selecting'].includes(d.status)" class="alt" :disabled="act.s.busy" @click="post('/award', { bid_id: b.id, price: b.price }, t('chooseAsk'))">{{ t('choose') }}</button>
        <span v-else class="soft">{{ label('b_', b.status) }}</span>
      </li></ul>
    </section>
    <p v-if="reported" class="msg" role="status">{{ t('reported') }}</p>
    <p v-else-if="!d.mine && !d.peer && state.me!.role !== 'owner'"><button class="link" @click="report">{{ t('report') }}</button></p>
    <p v-if="d.peer && state.me!.role === 'owner' && !d.my_bid"><button class="link bad" @click="hide">{{ t('hideHere') }}</button></p>
    <section v-if="!d.peer && ((d.mine && ['draft', 'open', 'selecting'].includes(d.status)) || (state.me!.role === 'owner' && ['open', 'selecting', 'awarded'].includes(d.status)))" class="actions">
      <button v-if="d.mine" class="link bad" :disabled="act.s.busy" @click="post('/cancel', undefined, t('withdrawAsk'))">{{ t('withdraw') }}</button>
      <button v-else class="link bad" :disabled="act.s.busy" @click="takedown">{{ t('takedown') }}</button>
    </section>
  </template>
</template>
