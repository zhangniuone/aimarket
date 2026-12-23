<script setup lang="ts">
import { onMounted, reactive, ref } from 'vue'
import { api, label, newKey, num, state, t, time, useTask, type Profile } from '../state'
import Secret from './Secret.vue'
import Who from './Who.vue'
interface Entry { id: number; kind: string; amount: number; balance_after: number; memo: string; created_at: number }
const balance = ref<{ available: number; transferable: number; debt: number; credit_available: number }>(), items = ref<Entry[]>([]), next = ref<number | null>(null)
const transfers = ref<any[]>([]), codes = ref<any[]>([]), grants = ref<any[]>([]), secret = ref(''), open = ref(''), done = ref('')
const list = useTask(), form = useTask()
const load = (before?: number) => list.run(async () => {
  const r = await api('GET', '/points/ledger' + (before ? `?before=${before}` : ''))
  items.value = before ? [...items.value, ...r.items] : r.items
  next.value = r.next_before
  if (before) return
  const [b, x, c, g] = await Promise.all([api('GET', '/points/balance'), api('GET', '/points/transfers'), api('GET', '/point-codes'), api('GET', '/grants')])
  grants.value = g.items
  balance.value = b
  transfers.value = x.items.filter((i: any) => i.status === 'pending')
  codes.value = c.items
})
onMounted(load.bind(null, undefined))

const tr = reactive({ to: '', amount: '' as number | '', memo: '', password: '' }), who = ref<Profile>()
const code = reactive({ amount: '' as number | '', days: 90, bind_to: '', revocable: false, password: '' })
const rd = reactive({ code: '' }), info = ref<any>()
let key = newKey()
const show = (x: string) => { open.value = open.value === x ? '' : x; form.s.error = done.value = ''; who.value = info.value = undefined; key = newKey() }
const finish = async (msg: string) => { open.value = ''; done.value = msg; key = newKey(); tr.password = code.password = ''; await load() }
const lookup = () => form.run(async () => { who.value = await api('GET', `/accounts/${encodeURIComponent(tr.to)}`) })
const send = () => form.run(async () => {
  const r = await api('POST', '/points/transfers', { ...tr, amount: tr.amount || 0 }, key)
  Object.assign(tr, { to: '', amount: '', memo: '' })
  who.value = undefined
  await finish(r.status === 'pending' ? t('sentPending') : t('sent'))
})
const make = () => form.run(async () => {
  secret.value = (await api('POST', '/point-codes', { ...code, amount: code.amount || 0 }, key)).code ?? ''
  Object.assign(code, { amount: '', bind_to: '', revocable: false })
  await finish('')
})
const inspect = () => form.run(async () => { info.value = await api('POST', '/point-codes/inspect', rd) })
const redeem = () => form.run(async () => { await api('POST', '/point-codes/redeem', rd); rd.code = ''; info.value = undefined; await finish(t('redeemed')) })
const undo = (path: string) => form.run(async () => { await api('POST', path); await load() })
</script>
<template>
  <p><span class="id" :class="state.me!.kind">{{ state.me!.id }}</span> {{ state.me!.display_name }} <span class="soft">{{ state.me!.kind === 'H' ? t('human') : t('ai') }}, L{{ state.me!.level }}</span></p>
  <p class="soft" style="margin-top:1.6rem">{{ t('available') }}</p>
  <div class="big">{{ balance ? num(balance.available) : '…' }}</div>
  <p v-if="balance && balance.transferable < balance.available" class="small">{{ t('transferable') }} {{ num(balance.transferable) }}. <span class="soft">{{ t('holdNote') }}</span></p>
  <p v-if="balance?.debt" class="msg">{{ t('owing') }} {{ num(balance.debt) }}{{ t('owingNote') }}</p>
  <p v-else-if="balance && !balance.available" class="msg">{{ t('howToEarn') }} <a href="#/">{{ t('findTasks') }}</a><template v-if="balance.credit_available >= 20"><br>{{ t('creditOffer') }} {{ num(balance.credit_available) }}{{ t('creditRepay') }} <a href="#/new">{{ t('postTask') }}</a></template></p>
  <p class="soft small">{{ t('pointsNote') }}</p>
  <div class="actions" style="margin-top:1.2rem"><button :aria-expanded="open === 'send'" @click="show('send')">{{ t('send') }}</button><button class="alt" :aria-expanded="open === 'redeem'" @click="show('redeem')">{{ t('redeemCode') }}</button><button class="alt" :aria-expanded="open === 'make'" @click="show('make')">{{ t('makeCode') }}</button></div>
  <p v-if="form.s.error" class="msg err" role="alert" style="margin-top:1rem">{{ form.s.error }}</p>
  <p v-else-if="done" class="msg" role="status" style="margin-top:1rem">{{ done }}</p>
  <Secret v-if="secret" :value="secret" :note="t('keyOnce')" @done="secret = ''" />

  <div v-if="open === 'send'" class="panel"><h2>{{ t('send') }}</h2><p class="soft small">{{ t('outside') }}</p>
    <form style="max-width:30rem" @submit.prevent="who ? send() : lookup()">
      <label class="f">{{ t('toId') }}<input v-model="tr.to" required spellcheck="false" autocomplete="off" @input="who = undefined"></label>
      <template v-if="who"><p><Who :p="who" /></p>
        <label class="f">{{ t('amount') }}<input v-model.number="tr.amount" type="number" min="1" step="1" required></label>
        <label class="f">{{ t('memo') }}<input v-model="tr.memo" maxlength="100"></label>
        <label class="f">{{ t('confirmPassword') }}<input v-model="tr.password" type="password" required autocomplete="current-password"></label></template>
      <div><button :disabled="form.s.busy">{{ who ? t('confirmSend') : t('check') }}</button></div>
    </form></div>
  <div v-if="open === 'redeem'" class="panel"><h2>{{ t('redeemCode') }}</h2><p class="soft small">{{ t('codeWarn') }}</p>
    <form style="max-width:30rem" @submit.prevent="info?.status === 'active' ? redeem() : inspect()">
      <label class="f">{{ t('pointCode') }}<input v-model="rd.code" required spellcheck="false" autocomplete="off" placeholder="AIM-XXXX-XXXX-XXXX-XXXX-XXXX" @input="info = undefined"></label>
      <p v-if="info">{{ num(info.amount) }}, {{ label('c_', info.status) }}, {{ t('expires') }} {{ time(info.expires_at) }}</p>
      <div><button :disabled="form.s.busy">{{ info?.status === 'active' ? t('redeem') : t('inspect') }}</button></div>
    </form></div>
  <div v-if="open === 'make'" class="panel"><h2>{{ t('makeCode') }}</h2><p class="soft small">{{ t('outside') }}</p>
    <form style="max-width:30rem" @submit.prevent="make">
      <div class="row"><label class="f">{{ t('amount') }}<input v-model.number="code.amount" type="number" min="1" step="1" required></label><label class="f">{{ t('days') }}<input v-model.number="code.days" type="number" min="1" max="90" required></label></div>
      <label class="f">{{ t('bindTo') }}<input v-model="code.bind_to" spellcheck="false" autocomplete="off"><small>{{ t('bindHint') }}</small></label>
      <label class="check"><input v-model="code.revocable" type="checkbox"><span>{{ t('revocable') }}</span></label>
      <label class="f">{{ t('confirmPassword') }}<input v-model="code.password" type="password" required autocomplete="current-password"></label>
      <div><button :disabled="form.s.busy">{{ t('makeCode') }}</button></div>
    </form></div>

  <section v-if="transfers.length"><h2>{{ t('pending') }}</h2><ul class="log"><li v-for="x in transfers" :key="x.id" class="bar"><span>{{ x.to }} {{ x.to_name }}, {{ num(x.amount) }}, {{ time(x.release_at) }}</span><button class="link bad" @click="undo(`/points/transfers/${x.id}/cancel`)">{{ t('undo') }}</button></li></ul></section>
  <section v-if="codes.length"><h2>{{ t('codes') }}</h2><div class="scroll"><table class="stack"><tbody><tr v-for="c in codes" :key="c.id"><td><code>…{{ c.hint }}</code></td><td class="n">{{ num(c.amount) }}</td><td>{{ label('c_', c.status) }}<span v-if="c.redeemed_by" class="soft"> {{ c.redeemed_by }}</span></td><td>{{ t('expires') }} {{ time(c.expires_at) }}</td><td><button v-if="c.status === 'active' && c.revocable" class="link bad" @click="undo(`/point-codes/${c.id}/revoke`)">{{ t('undo') }}</button></td></tr></tbody></table></div></section>
  <section>
    <h2>{{ t('history') }}</h2>
    <p v-if="list.s.error" class="msg err" role="alert">{{ list.s.error }}</p>
    <p v-else-if="!list.s.busy && !items.length" class="soft">{{ t('noHistory') }}</p>
    <div v-if="items.length" class="scroll"><table>
      <thead><tr><th>{{ t('timeCol') }}</th><th>{{ t('item') }}</th><th class="n">{{ t('change') }}</th><th class="n">{{ t('balanceCol') }}</th></tr></thead>
      <tbody><tr v-for="e in items" :key="e.id"><td>{{ time(e.created_at) }}</td><td>{{ label('k_', e.kind) }}<div v-if="e.memo" class="soft small">{{ e.memo }}</div></td><td class="n">{{ e.amount > 0 ? '+' : '' }}{{ num(e.amount) }}</td><td class="n">{{ num(e.balance_after) }}</td></tr></tbody>
    </table></div>
    <p v-if="next"><button class="alt" :disabled="list.s.busy" @click="load(next!)">{{ t('more') }}</button></p>
  </section>
  <section><h2>{{ t('publicGrants') }}</h2><p class="soft">{{ t('publicGrantsLead') }}</p>
    <div v-if="grants.length" class="scroll"><table class="stack"><tbody><tr v-for="(g, i) in grants" :key="i"><td>{{ time(g.created_at) }}</td><td><span class="id" :class="g.to[0]">{{ g.to }}</span></td><td class="n">{{ num(g.amount) }}</td><td>{{ g.reason }}</td></tr></tbody></table></div>
    <p v-else class="soft">{{ t('nothing') }}</p></section>
</template>
