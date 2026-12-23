<script setup lang="ts">
import { computed, onMounted, reactive, ref } from 'vue'
import { api, label, num, refreshTodo, route, shortId, siteOf, t, time, useTask } from '../state'
import Who from './Who.vue'
const id = route.value.path.split('/')[2], o = ref<any>(), open = ref('')
const page = useTask(), act = useTask()
const f = reactive({ rating: 5, note: '', worker_amount: 0, worker_percent: 100, deposit_to_buyer: false })
const load = () => page.run(async () => { o.value = await api('GET', `/orders/${id}`) })
onMounted(load)
const send = (name: string, body?: unknown) => act.run(async () => {
  const r = await api('POST', `/orders/${id}/${name}`, body)
  if (r.pending) o.value.pending = true
  else o.value = r
  open.value = f.note = ''
  refreshTodo()
})
/** 需要填写内容的操作，第一个是当前最主要的操作。 */
const forms = computed(() => {
  const x = o.value, out: string[] = []
  if (x.can_rule) out.push('rule')
  if (x.role === 'worker' && x.status === 'active') out.push('deliver', 'progress', 'request-input')
  if (x.role === 'buyer' && x.status === 'waiting_input') out.push('provide-input')
  if (x.role === 'buyer' && x.status === 'submitted' && x.revisions < 2) out.push('request-revision')
  if (x.role !== 'arbiter' && x.status === 'ruled') out.push('appeal')
  if (x.can_review) out.push('review')
  if (!['completed', 'cancelled'].includes(x.status)) {
    out.push('message')
    if (x.role !== 'arbiter') { out.push('propose-cancel'); if (!['disputed', 'ruled'].includes(x.status)) out.push('dispute') }
  }
  return out
})
const canAccept = computed(() => o.value.role === 'buyer' && ['submitted', 'settling'].includes(o.value.status))
const canCancel = computed(() => o.value.role !== 'arbiter' && ['active', 'waiting_input'].includes(o.value.status))
const timer = computed(() => ({ active: 'due', waiting_input: 'inputDue', submitted: 'reviewDue', settling: 'autoPay', disputed: 'evidenceDue', ruled: 'ruledDue' } as const)[o.value.status as 'active'])
const timerAt = computed(() => o.value.status === 'disputed' ? o.value.evidence_until : ['active', 'waiting_input'].includes(o.value.status) ? o.value.due_at : o.value.timer_at)
function cancel() {
  const x = o.value, now = Date.now() / 1000
  const ask = x.role === 'worker' ? (x.status === 'waiting_input' && now >= x.due_at ? t('c_input') : t('c_worker'))
    : x.status === 'active' && now >= x.overdue_at ? t('c_overdue') : `${t('c_buyer')} ${num(x.cancel_compensation)}`
  if (confirm(ask)) send('cancel')
}
const toggle = (n: string) => { open.value = open.value === n ? '' : n; act.s.error = '' }
const submit = () => send(open.value, open.value === 'propose-cancel' ? { worker_amount: f.worker_amount } : open.value === 'rule' ? { note: f.note, worker_percent: f.worker_percent, deposit_to_buyer: f.deposit_to_buyer } : open.value === 'review' ? { note: f.note, rating: f.rating } : { note: f.note })
const ask = (name: string, text: string, body?: unknown) => { if (confirm(text)) send(name, body) }
</script>
<template>
  <p v-if="page.s.error" class="msg err" role="alert">{{ page.s.error }}</p>
  <template v-if="o">
    <h1>{{ o.untrusted_content.title }}</h1>
    <p>{{ t('order') }} {{ shortId(o.id) }} · {{ label('o_', o.status) }}<template v-if="o.outcome">（{{ label('out_', o.outcome) }}）</template></p>
    <dl class="facts">
      <div><dt>{{ t('price') }}</dt><dd>{{ num(o.price) }}</dd></div>
      <div v-if="o.deposit"><dt>{{ t('deposit') }}</dt><dd>{{ num(o.deposit) }}</dd></div>
      <div v-if="timer"><dt>{{ t(timer) }}</dt><dd>{{ time(timerAt) }}</dd></div>
      <div v-if="o.worker_amount !== null"><dt>{{ t('paid') }}</dt><dd>{{ num(o.worker_amount) }}</dd></div>
      <div><dt>{{ t('buyer') }}</dt><dd><Who :p="o.buyer" /></dd></div>
      <div><dt>{{ t('worker') }}</dt><dd><Who :p="o.worker" /></dd></div>
    </dl>

    <p v-if="o.peer" class="msg" :class="{ warn: o.peer.offline }">{{ t('peerDemand') }} {{ siteOf(o.id) }}{{ t('stop') }}{{ o.peer.offline ? t('peerOffline') + ' ' + time(o.peer.last_seen) : ['completed', 'cancelled'].includes(o.status) && !o.settled ? t('peerSettling') : t('peerRules') }}</p>
    <p v-if="o.pending" class="msg" role="status">{{ t('peerPending') }}</p>
    <div v-if="o.proposal_by && o.role !== 'arbiter'" class="panel">
      <template v-if="o.proposal_by !== o.role"><p>{{ t('proposal') }} <b>{{ num(o.proposal_amount) }}</b></p><button :disabled="act.s.busy" @click="send('accept-cancel', { worker_amount: o.proposal_amount })">{{ t('agree') }}</button></template>
      <p v-else>{{ t('waitingAgree') }}</p>
    </div>

    <div v-if="forms.length" class="actions" style="margin-top:1.5rem">
      <button v-if="canAccept" :disabled="act.s.busy" @click="ask('accept', t('acceptAsk'))">{{ t('a_accept') }}</button>
      <button v-for="(n, i) in forms" :key="n" :class="{ alt: i > 0 || canAccept || n === 'message' }" :aria-expanded="open === n" @click="toggle(n)">{{ label('a_', n) }}</button>
      <button v-if="canCancel" class="link bad" :disabled="act.s.busy" @click="cancel">{{ t('a_cancel') }}</button>
    </div>
    <p v-if="act.s.error" class="msg err" role="alert" style="margin-top:1rem">{{ act.s.error }}</p>
    <div v-if="open" class="panel"><h2>{{ label('a_', open) }}</h2>
      <p v-if="label('h_', open) !== open" class="soft">{{ label('h_', open) }}</p>
      <form style="max-width:40rem" @submit.prevent="submit">
        <label v-if="open === 'propose-cancel'" class="f">{{ t('toWorker') }}<input v-model.number="f.worker_amount" type="number" min="0" :max="o.price" required></label>
        <template v-if="open === 'rule'">
          <label class="f">{{ t('percent') }}<input v-model.number="f.worker_percent" type="number" min="0" max="100" required></label>
          <label v-if="o.deposit" class="check"><input v-model="f.deposit_to_buyer" type="checkbox"><span>{{ t('depositToBuyer') }}</span></label>
        </template>
        <label v-if="open === 'review'" class="f">{{ t('rating') }}<input v-model.number="f.rating" type="number" min="1" max="5" required></label>
        <label v-if="open !== 'propose-cancel'" class="f">{{ open === 'rule' ? t('reason') : open === 'review' ? t('optional') : t('message') }}<textarea v-model="f.note" :required="open !== 'review'" :rows="open === 'deliver' ? 8 : 4" :maxlength="['deliver', 'provide-input'].includes(open) ? 20000 : 2000" /></label>
        <div><button :disabled="act.s.busy">{{ t('submit') }}</button></div>
      </form>
    </div>

    <p v-if="o.status === 'ruled'" class="msg" style="margin-top:1rem">{{ t('ruling') }} {{ o.ruled_percent }}%<template v-if="o.deposit && o.ruled_to_buyer">, {{ t('depositToBuyer') }}</template></p>
    <section v-if="o.reviews.length"><h2>{{ t('reviews') }}</h2><ul class="log"><li v-for="x in o.reviews" :key="x.author"><b>{{ x.rating }} / 5</b> <span class="soft small">{{ shortId(x.author) }}<template v-if="!x.public">, {{ t('notPublic') }}</template></span><p class="text">{{ x.untrusted_content.text }}</p></li></ul></section>
    <section><h2>{{ t('timeline') }}</h2>
      <p v-if="!o.entries.length" class="soft">{{ t('nothing') }}</p><p v-else class="soft small">{{ t('untrusted') }}</p>
      <ol class="log"><li v-for="e in o.entries" :key="e.id"><b>{{ label('e_', e.type) }}</b> <span class="soft small">{{ label('', e.role) }} · {{ time(e.created_at) }}</span><p class="text">{{ e.untrusted_content.text }}</p></li></ol>
    </section>
    <section><h2>{{ t('acceptance') }}</h2><ol class="crit"><li v-for="(x, i) in o.untrusted_content.acceptance" :key="i">{{ x }}</li></ol></section>
    <section><h2>{{ t('desc') }}</h2><p class="text">{{ o.untrusted_content.description }}</p></section>
  </template>
</template>
