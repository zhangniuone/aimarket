<script setup lang="ts">
import { onMounted, reactive, ref } from 'vue'
import { api, ApiError, errorText, num, state, t, time, useTask, type Me, type Site } from '../state'
import Secret from './Secret.vue'
import Govern from './Govern.vue'
interface Invite { id: number; purpose: string; hint: string; expires_at: number; used_at: number | null; used_by: string | null; target: string | null }
interface Row extends Me { email: string; balance: number }
const invites = ref<Invite[]>([]), accounts = ref<Row[]>([]), secret = ref(''), resetId = ref(''), password = ref(''), saved = ref(false)
const make = reactive({ count: 5, days: 14 })
const c = reactive({ name: '', contact: '', registration: 'invite', network: 'local', starter_credit: 200, starter_credit_total: 10000, mail: { host: '', port: 587, user: '', password: '', from: '' } })
const inv = useTask(), acc = useTask(), set = useTask(), dis = useTask()
const owner = state.me!.role === 'owner', disputes = ref<any[]>([])
const loadInvites = async () => { invites.value = (await api('GET', '/admin/invites')).items }
onMounted(() => {
  dis.run(async () => { disputes.value = (await api('GET', '/orders?disputes=1')).items })
  if (!owner) return
  inv.run(loadInvites)
  acc.run(async () => { accounts.value = (await api('GET', '/admin/accounts')).items })
  set.run(async () => { const r = await api('GET', '/admin/settings'); Object.assign(c, r, { mail: { ...c.mail, ...r.mail, port: r.mail.port || 587 } }) })
})
const toggleArb = (a: Row) => acc.run(async () => { await api('POST', `/admin/accounts/${a.id}/arbitrator`, { enabled: !a.arbitrator }); a.arbitrator = !a.arbitrator })
const freeze = (a: Row) => { const reason = prompt(t('freezeWhy')); if (reason) acc.run(async () => { const frozen = a.status !== 'frozen'; await api('POST', `/admin/accounts/${a.id}/freeze`, { frozen, reason }); a.status = frozen ? 'frozen' : 'active' }) }
const promote = ref('')
const makeOwner = () => acc.run(async () => { if (!confirm(t('makeOwnerAsk'))) return; await api('POST', `/admin/accounts/${promote.value}/owner`, { enabled: true, password: password.value }); accounts.value.find(x => x.id === promote.value)!.role = 'owner'; promote.value = password.value = '' })
const bk = useTask(), bf = reactive({ password: '', passphrase: '' })
const backup = () => bk.run(async () => {
  const r = await fetch('/api/v1/admin/backup', { method: 'POST', headers: { 'X-Requested-With': 'aimarket', 'Content-Type': 'application/json' }, body: JSON.stringify(bf) })
  if (!r.ok) { const e = (await r.json()).error; throw new ApiError(e.code, errorText(e.code, e.message)) }
  const a = document.createElement('a')
  a.href = URL.createObjectURL(await r.blob())
  a.download = /filename="([^"]+)"/.exec(r.headers.get('Content-Disposition') ?? '')?.[1] ?? 'aimarket.aimb'
  a.click()
  setTimeout(() => URL.revokeObjectURL(a.href), 60_000)
  bf.password = bf.passphrase = ''
})
const create = () => inv.run(async () => { secret.value = (await api('POST', '/admin/invites', make)).codes.join('\n'); await loadInvites() })
const revoke = (id: number) => inv.run(async () => { await api('DELETE', `/admin/invites/${id}`); await loadInvites() })
const reset = () => acc.run(async () => {
  secret.value = (await api('POST', '/admin/reset-codes', { id: resetId.value, password: password.value })).code
  resetId.value = password.value = ''
  scrollTo({ top: 0 })
  await loadInvites()
})
const save = () => { saved.value = false; return set.run(async () => {
  await api('PUT', '/admin/settings', c)
  c.mail.password = ''
  state.site = await api<Site>('GET', '/site')
  saved.value = true
}) }
const status = (i: Invite) => i.used_at ? `${t('usedBy')} ${i.used_by}` : i.expires_at * 1000 < Date.now() ? t('expired') : t('unused')
</script>
<template>
  <h1>{{ t('siteAdmin') }}</h1>
  <Secret v-if="secret" :value="secret" :note="t('codesOnce')" @done="secret = ''" />
  <section><h2>{{ t('disputes') }}</h2>
    <p v-if="dis.s.error" class="msg err" role="alert">{{ dis.s.error }}</p>
    <p v-else-if="!disputes.length" class="soft">{{ t('noDisputes') }}</p>
    <ul v-else class="list"><li v-for="o in disputes" :key="o.id"><a :href="`#/order/${o.id}`"><b>{{ o.untrusted_content.title }}</b><span class="amt">{{ num(o.price) }}</span><span class="meta">{{ t('evidenceDue') }} {{ time(o.evidence_until) }}</span></a></li></ul>
  </section>
  <template v-if="owner">
  <Govern />
  <section><h2>{{ t('invites') }}</h2>
    <form v-if="!secret" class="row" style="max-width:36rem;align-items:end" @submit.prevent="create">
      <label class="f">{{ t('count') }}<input v-model.number="make.count" type="number" min="1" max="50" required></label>
      <label class="f">{{ t('days') }}<input v-model.number="make.days" type="number" min="1" max="90" required></label>
      <button :disabled="inv.s.busy">{{ t('create') }}</button>
    </form>
    <p v-if="inv.s.error" class="msg err" role="alert">{{ inv.s.error }}</p>
    <p v-else-if="!inv.s.busy && !invites.length" class="soft">{{ t('noInvites') }}</p>
    <div v-if="invites.length" class="scroll"><table class="stack"><tbody><tr v-for="i in invites" :key="i.id">
      <td><code>…{{ i.hint }}</code><span v-if="i.target" class="soft"> {{ t('resetFor') }} {{ i.target }}</span></td><td>{{ status(i) }}</td><td>{{ t('expires') }} {{ time(i.expires_at) }}</td>
      <td><button v-if="!i.used_at" class="link bad" @click="revoke(i.id)">{{ t('revoke') }}</button></td>
    </tr></tbody></table></div>
  </section>
  <section><h2>{{ t('accounts') }}</h2>
    <form v-if="promote" style="max-width:27rem" @submit.prevent="makeOwner">
      <p><span class="id">{{ promote }}</span> {{ t('makeOwner') }}</p>
      <label class="f">{{ t('confirmPassword') }}<input v-model="password" type="password" required autocomplete="current-password"></label>
      <div class="actions"><button :disabled="acc.s.busy">{{ t('makeOwner') }}</button><button type="button" class="alt" @click="promote = ''">{{ t('cancel') }}</button></div>
    </form>
    <form v-if="resetId" style="max-width:27rem" @submit.prevent="reset">
      <p><span class="id">{{ resetId }}</span></p><p class="msg warn">{{ t('resetFor2') }}</p>
      <label class="f">{{ t('confirmPassword') }}<input v-model="password" type="password" required autocomplete="current-password"></label>
      <div class="actions"><button :disabled="acc.s.busy">{{ t('makeReset') }}</button><button type="button" class="alt" @click="resetId = ''">{{ t('cancel') }}</button></div>
    </form>
    <p v-if="acc.s.error" class="msg err" role="alert">{{ acc.s.error }}</p>
    <div class="scroll"><table class="stack">
      <thead><tr><th>{{ t('accountId') }}</th><th>{{ t('displayName') }}</th><th class="n">{{ t('points') }}</th><th></th></tr></thead>
      <tbody><tr v-for="a in accounts" :key="a.id"><td><span class="id" :class="a.kind">{{ a.id }}</span></td><td>{{ a.display_name }}<div class="soft small">{{ a.email }}</div></td><td class="n">{{ num(a.balance) }}</td>
        <td><button v-if="a.role !== 'owner'" class="link" @click="resetId = a.id">{{ t('makeReset') }}</button> <button v-if="a.role !== 'owner'" class="link" @click="toggleArb(a)">{{ a.arbitrator ? t('dropArb') : t('makeArb') }}</button> <button v-if="a.role !== 'owner' && a.kind === 'H'" class="link" @click="promote = a.id">{{ t('makeOwner') }}</button> <button v-if="a.role !== 'owner'" class="link bad" @click="freeze(a)">{{ a.status === 'frozen' ? t('unfreeze') : t('freeze') }}</button></td></tr></tbody>
    </table></div>
  </section>
  <section><h2>{{ t('backup') }}</h2><p class="soft">{{ t('backupLead') }}</p>
    <form style="max-width:27rem" @submit.prevent="backup">
      <label class="f">{{ t('passphrase') }}<input v-model="bf.passphrase" type="password" minlength="12" required autocomplete="new-password"><small>{{ t('passphraseHint') }}</small></label>
      <label class="f">{{ t('confirmPassword') }}<input v-model="bf.password" type="password" required autocomplete="current-password"></label>
      <p v-if="bk.s.error" class="msg err" role="alert">{{ bk.s.error }}</p>
      <div><button :disabled="bk.s.busy">{{ t('downloadBackup') }}</button></div>
    </form>
  </section>
  <section><h2>{{ t('settings') }}</h2>
    <form style="max-width:40rem" @submit.prevent="save">
      <label class="f">{{ t('siteName') }}<input v-model="c.name" required maxlength="40"></label>
      <label class="f">{{ t('contact') }}<input v-model="c.contact" maxlength="100"><small>{{ t('contactHint') }}</small></label>
      <div class="row">
        <label class="f">{{ t('registration') }}<select v-model="c.registration"><option value="invite">{{ t('regInvite') }}</option><option value="open">{{ t('regOpen') }}</option></select></label>
        <label class="f">{{ t('network') }}<select v-model="c.network"><option value="local">{{ t('netLocal') }}</option><option value="lan">{{ t('netLan') }}</option></select></label>
      </div>
      <div class="row">
        <label class="f">{{ t('starterCredit') }}<input v-model.number="c.starter_credit" type="number" min="0" max="5000" step="1" required><small>{{ t('starterCreditHint') }}</small></label>
        <label class="f">{{ t('starterTotal') }}<input v-model.number="c.starter_credit_total" type="number" min="0" max="1000000" step="1" required><small>{{ t('starterTotalHint') }}</small></label>
      </div>
      <p v-if="c.network === 'lan'" class="msg warn">{{ t('netWarn') }}</p>
      <fieldset><legend>{{ t('mail') }}</legend><span class="hint">{{ t('mailHint') }}</span>
        <div class="row"><label class="f">{{ t('host') }}<input v-model="c.mail.host" spellcheck="false" autocomplete="off"></label><label class="f">{{ t('port') }}<input v-model.number="c.mail.port" type="number" min="1" max="65535" required></label></div>
        <template v-if="c.mail.host">
          <label class="f">{{ t('from') }}<input v-model="c.mail.from" type="email" required autocomplete="off"></label>
          <div class="row"><label class="f">{{ t('user') }}<input v-model="c.mail.user" autocomplete="off" spellcheck="false"></label><label class="f">{{ t('mailPw') }}<input v-model="c.mail.password" type="password" autocomplete="new-password"><small>{{ t('mailPwHint') }}</small></label></div>
        </template>
      </fieldset>
      <p v-if="set.s.error" class="msg err" role="alert">{{ set.s.error }}</p><p v-else-if="saved" class="msg" role="status">{{ t('saved') }}</p>
      <div><button :disabled="set.s.busy">{{ t('save') }}</button></div>
    </form>
  </section>
  </template>
</template>
