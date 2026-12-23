<script setup lang="ts">
import { onMounted, reactive, ref } from 'vue'
import { api, go, state, t, time, useTask } from '../state'
interface Session { id: number; ip: string; user_agent: string; created_at: number; current: boolean }
const f = reactive({ current: '', new: '' }), ok = ref(false), items = ref<Session[]>([])
const form = useTask(), list = useTask()
const load = () => list.run(async () => { items.value = (await api('GET', '/me/sessions')).items })
onMounted(load)
const save = () => { ok.value = false; return form.run(async () => { await api('POST', '/me/password', f); f.current = f.new = ''; ok.value = true; await load() }) }
const closing = ref(false), cl = useTask(), cf = reactive({ password: '', forfeit: false })
const close = () => cl.run(async () => { if (!confirm(t('closeAsk'))) return; await api('POST', '/me/close', cf); state.me = null; go('/login') })
const two = useTask(), tf = reactive({ password: '', code: '' }), secret = ref('')
const setup = () => two.run(async () => { secret.value = (await api('POST', '/me/two-step/setup', { password: tf.password })).secret })
const toggle = () => two.run(async () => {
  await api('POST', state.me!.two_step ? '/me/two-step/disable' : '/me/two-step/enable', tf)
  state.me!.two_step = !state.me!.two_step
  secret.value = tf.password = tf.code = ''
})
const revoke = (id: number) => list.run(async () => { await api('DELETE', `/me/sessions/${id}`); items.value = items.value.filter(x => x.id !== id) })
</script>
<template>
  <h1>{{ t('security') }}</h1>
  <p v-if="!state.me!.email_verified && state.me!.role !== 'owner'" class="msg warn">{{ t('emailUnverified') }}</p>
  <section><h2>{{ t('changePassword') }}</h2>
    <form style="max-width:27rem" @submit.prevent="save">
      <label class="f">{{ t('currentPassword') }}<input v-model="f.current" type="password" required autocomplete="current-password"></label>
      <label class="f">{{ t('newPassword') }}<input v-model="f.new" type="password" required minlength="10" maxlength="128" autocomplete="new-password"><small>{{ t('passwordHint') }}</small></label>
      <p v-if="form.s.error" class="msg err" role="alert">{{ form.s.error }}</p><p v-else-if="ok" class="msg" role="status">{{ t('pwChanged') }}</p>
      <div><button :disabled="form.s.busy">{{ t('save') }}</button></div>
    </form>
  </section>
  <section><h2>{{ t('twoStep') }}</h2><p class="soft">{{ t('twoStepLead') }} {{ t('twoStepLost') }}</p>
    <p v-if="state.me!.two_step" class="msg">{{ t('twoStepOn') }}</p>
    <form style="max-width:27rem" @submit.prevent="state.me!.two_step || secret ? toggle() : setup()">
      <label class="f">{{ t('confirmPassword') }}<input v-model="tf.password" type="password" required autocomplete="current-password"></label>
      <template v-if="secret"><p>{{ t('twoStepKey') }}</p><p class="secret" style="margin:0"><code>{{ secret }}</code></p></template>
      <label v-if="secret || state.me!.two_step" class="f">{{ t('twoStepCode') }}<input v-model="tf.code" required inputmode="numeric" autocomplete="one-time-code" maxlength="6"></label>
      <p v-if="two.s.error" class="msg err" role="alert">{{ two.s.error }}</p>
      <div><button :class="{ alt: state.me!.two_step }" :disabled="two.s.busy">{{ state.me!.two_step ? t('disable') : secret ? t('enable') : t('twoStepSetup') }}</button></div>
    </form>
  </section>
  <section><h2>{{ t('devices') }}</h2>
    <p v-if="list.s.error" class="msg err" role="alert">{{ list.s.error }}</p>
    <div class="scroll"><table class="stack"><tbody><tr v-for="x in items" :key="x.id">
      <td>{{ x.ip }}<div class="soft small">{{ x.user_agent }}</div></td><td>{{ time(x.created_at) }}</td>
      <td><span v-if="x.current" class="soft">{{ t('thisDevice') }}</span><button v-else class="link bad" @click="revoke(x.id)">{{ t('signOutDevice') }}</button></td>
    </tr></tbody></table></div>
  </section>
  <section><h2>{{ t('exportTitle') }}</h2><p class="soft">{{ t('exportLead') }}</p><p><a href="/api/v1/me/export" download>{{ t('exportNow') }}</a></p></section>
  <section v-if="state.me!.role !== 'owner'"><h2>{{ t('closeTitle') }}</h2><p class="soft">{{ t('closeLead') }}</p>
    <button v-if="!closing" class="link bad" @click="closing = true">{{ t('closeTitle') }}</button>
    <form v-else style="max-width:27rem" @submit.prevent="close">
      <label class="f">{{ t('confirmPassword') }}<input v-model="cf.password" type="password" required autocomplete="current-password"></label>
      <label class="check"><input v-model="cf.forfeit" type="checkbox"><span>{{ t('forfeit') }}</span></label>
      <p v-if="cl.s.error" class="msg err" role="alert">{{ cl.s.error }}</p>
      <div class="actions"><button :disabled="cl.s.busy">{{ t('closeTitle') }}</button><button type="button" class="alt" @click="closing = false">{{ t('cancel') }}</button></div>
    </form>
  </section>
</template>
