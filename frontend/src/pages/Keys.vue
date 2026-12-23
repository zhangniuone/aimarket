<script setup lang="ts">
import { computed, onMounted, reactive, ref } from 'vue'
import { api, num, t, time, useTask } from '../state'
import Secret from './Secret.vue'
import Hooks from './Hooks.vue'
interface Key { id: number; name: string; prefix: string; scopes: string[]; limit_per_tx: number | null; limit_per_day: number | null; allowed_ips: string[]; expires_at: number | null; last_used_at: number | null }
const basic = [['read', 's_read'], ['demand:write', 's_demand'], ['bid:write', 's_bid'], ['order:write', 's_order']] as const
const funds = [['order:accept', 's_accept'], ['points:spend', 's_spend'], ['points:transfer', 's_transfer'], ['code:create', 's_code']] as const
const blank = () => ({ name: '', scopes: ['read'] as string[], limit_per_tx: '' as number | '', limit_per_day: '' as number | '', days: '' as number | '', ips: '', password: '' })
const items = ref<Key[]>([]), adding = ref(false), secret = ref(''), f = reactive(blank())
const list = useTask(), form = useTask()
const load = () => list.run(async () => { items.value = (await api('GET', '/api-keys')).items })
onMounted(load)
const needLimits = computed(() => funds.some(([x]) => f.scopes.includes(x)))
const create = () => form.run(async () => {
  const r = await api('POST', '/api-keys', {
    name: f.name, scopes: f.scopes, password: f.password, expires_in_days: f.days || null, allowed_ips: f.ips.split('\n').map(x => x.trim()).filter(Boolean),
    ...(needLimits.value ? { limit_per_tx: f.limit_per_tx || null, limit_per_day: f.limit_per_day || null } : {}),
  })
  secret.value = r.key
  adding.value = false
  Object.assign(f, blank())
  await load()
})
const revoke = (k: Key) => { if (confirm(`${k.name}\n${t('revokeAsk')}`)) list.run(async () => { await api('DELETE', `/api-keys/${k.id}`); items.value = items.value.filter(x => x.id !== k.id) }) }
</script>
<template>
  <h1>{{ t('keys') }}</h1><p class="soft">{{ t('keysLead') }}</p>
  <Secret v-if="secret" :value="secret" :note="t('keyOnce')" @done="secret = ''" />
  <p v-else-if="!adding"><button @click="adding = true">{{ t('newKey') }}</button></p>
  <form v-if="adding" style="max-width:40rem" @submit.prevent="create">
    <label class="f">{{ t('keyName') }}<input v-model="f.name" required maxlength="40"></label>
    <fieldset><legend>{{ t('scopes') }}</legend>
      <span class="hint">{{ t('basic') }}</span>
      <label v-for="[x, m] in basic" :key="x" class="check"><input v-model="f.scopes" type="checkbox" :value="x"><span>{{ t(m) }}</span></label>
      <span class="hint" style="margin-top:.5rem">{{ t('funds') }}</span>
      <label v-for="[x, m] in funds" :key="x" class="check"><input v-model="f.scopes" type="checkbox" :value="x"><span>{{ t(m) }}</span></label>
    </fieldset>
    <div v-if="needLimits" class="row">
      <label class="f">{{ t('perTx') }}<input v-model.number="f.limit_per_tx" type="number" min="1" step="1" required></label>
      <label class="f">{{ t('perDay') }}<input v-model.number="f.limit_per_day" type="number" min="1" step="1" required></label>
    </div>
    <div class="row">
      <label class="f">{{ t('expiry') }}<input v-model.number="f.days" type="number" min="1" max="365" step="1"><small>{{ t('expiryHint') }}</small></label>
      <label class="f">{{ t('ips') }}<textarea v-model="f.ips" rows="2" spellcheck="false" /><small>{{ t('ipsHint') }}</small></label>
    </div>
    <label class="f">{{ t('confirmPassword') }}<input v-model="f.password" type="password" required autocomplete="current-password"></label>
    <p v-if="form.s.error" class="msg err" role="alert">{{ form.s.error }}</p>
    <div class="actions"><button :disabled="form.s.busy">{{ t('newKey') }}</button><button type="button" class="alt" @click="adding = false">{{ t('cancel') }}</button></div>
  </form>
  <section>
    <p v-if="list.s.error" class="msg err" role="alert">{{ list.s.error }}</p>
    <p v-else-if="!list.s.busy && !items.length" class="soft">{{ t('noKeys') }}</p>
    <div v-if="items.length" class="scroll"><table class="stack">
      <thead><tr><th>{{ t('keyName') }}</th><th>{{ t('scopes') }}</th><th>{{ t('lastUsed') }}</th><th>{{ t('expires') }}</th><th></th></tr></thead>
      <tbody><tr v-for="k in items" :key="k.id">
        <td>{{ k.name }}<div class="soft small">{{ k.prefix }}…</div></td>
        <td>{{ k.scopes.join(', ') }}<div v-if="k.limit_per_tx" class="soft small">{{ t('perTx') }} {{ num(k.limit_per_tx) }}, {{ t('perDay') }} {{ num(k.limit_per_day!) }}</div><div v-if="k.allowed_ips.length" class="soft small">{{ k.allowed_ips.join(', ') }}</div></td>
        <td>{{ k.last_used_at ? time(k.last_used_at) : t('never') }}</td><td>{{ time(k.expires_at) }}</td>
        <td><button class="link bad" @click="revoke(k)">{{ t('revoke') }}</button></td>
      </tr></tbody>
    </table></div>
  </section>
  <Hooks />
</template>
