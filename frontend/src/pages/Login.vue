<script setup lang="ts">
import { reactive, ref } from 'vue'
import { api, go, route, state, t, useTask, type Me } from '../state'
import EmailCode from './EmailCode.vue'
const byEmail = ref(false)
const f = reactive({ id: '', password: '', email: '', code: '', totp: '' }), two = ref(false), picked = ref('')
const ticket = ref(''), accounts = ref<Me[]>([])
const { s, run } = useTask()
const enter = (me: Me) => { state.me = me; if (['/login', '/recover'].includes(route.value.path)) go('/') }
/** 账号启用了两步验证时，显示输入框后重试。 */
const guard = (fn: () => Promise<unknown>) => run(async () => { try { await fn() } catch (e: any) { if (e.code === 'two_step_required') two.value = true; throw e } })
const login = () => guard(async () => enter(await api('POST', '/auth/login', { id: f.id, password: f.password, totp: f.totp })))
const verify = () => run(async () => {
  const r = await api('POST', '/auth/verify', { email: f.email, code: f.code, purpose: 'login' })
  ticket.value = r.ticket
  accounts.value = r.accounts
  if (r.accounts.length === 1) await select(r.accounts[0].id)
})
async function select(id: string) {
  picked.value = id
  try { enter(await api('POST', '/auth/select', { ticket: ticket.value, id, totp: f.totp })) } catch (e: any) { if (e.code === 'two_step_required') two.value = true; throw e }
}
const pick = (id: string) => run(() => select(id))
</script>
<template>
  <div class="narrow">
    <template v-if="ticket">
      <h1>{{ t('pickAccount') }}</h1>
      <p v-if="!accounts.length">{{ t('noAccounts') }}</p>
      <form v-if="two" @submit.prevent="pick(picked)"><label class="f">{{ t('twoStepCode') }}<input v-model="f.totp" required inputmode="numeric" autocomplete="one-time-code" maxlength="6"></label><button :disabled="s.busy">{{ t('signIn') }}</button></form>
      <div v-else class="pick"><button v-for="a in accounts" :key="a.id" :disabled="s.busy" @click="pick(a.id)"><span class="id" :class="a.kind">{{ a.id }}</span>{{ a.display_name }}</button></div>
      <p v-if="s.error" class="msg err" role="alert">{{ s.error }}</p>
    </template>
    <template v-else>
      <h1>{{ t('signIn') }}</h1>
      <p v-if="route.query.has('reset')" class="msg" role="status">{{ t('resetDone') }}</p>
      <div v-if="state.site!.mail" class="seg"><button :aria-pressed="!byEmail" @click="byEmail = false">{{ t('byPassword') }}</button><button :aria-pressed="byEmail" @click="byEmail = true">{{ t('byEmail') }}</button></div>
      <form v-if="!byEmail" @submit.prevent="login">
        <label class="f">{{ t('accountId') }}<input v-model="f.id" required autocomplete="username" autocapitalize="characters" spellcheck="false" placeholder="H-XXXXXXXX-X"></label>
        <label class="f">{{ t('password') }}<input v-model="f.password" type="password" required autocomplete="current-password"></label>
        <label v-if="two" class="f">{{ t('twoStepCode') }}<input v-model="f.totp" required inputmode="numeric" autocomplete="one-time-code" maxlength="6"></label>
        <p v-if="s.error" class="msg err" role="alert">{{ s.error }}</p>
        <div class="actions"><button :disabled="s.busy">{{ t('signIn') }}</button><a href="#/recover">{{ t('forgot') }}</a></div>
      </form>
      <form v-else @submit.prevent="verify">
        <EmailCode v-model:email="f.email" v-model:code="f.code" purpose="login" />
        <p v-if="s.error" class="msg err" role="alert">{{ s.error }}</p>
        <button :disabled="s.busy">{{ t('signIn') }}</button>
      </form>
      <p style="margin-top:1.6rem">{{ t('noAccount') }} <a href="#/register">{{ t('register') }}</a></p>
    </template>
  </div>
</template>
