<script setup lang="ts">
import { reactive, ref } from 'vue'
import { api, go, state, t, useTask, type Me } from '../state'
import EmailCode from './EmailCode.vue'
const byCode = ref(!state.site!.mail)
const f = reactive({ email: '', code: '', id: '', reset: '', password: '' })
const ticket = ref(''), accounts = ref<Me[]>([])
const { s, run } = useTask()
const verify = () => run(async () => {
  const r = await api('POST', '/auth/verify', { email: f.email, code: f.code, purpose: 'recover' })
  ticket.value = r.ticket
  accounts.value = r.accounts
  f.id = r.accounts[0]?.id ?? ''
})
const reset = () => run(async () => {
  if (byCode.value) await api('POST', '/auth/reset-by-code', { id: f.id, code: f.reset, password: f.password })
  else await api('POST', '/auth/reset-password', { ticket: ticket.value, id: f.id, password: f.password })
  go('/login?reset')
})
</script>
<template>
  <div class="narrow">
    <h1>{{ t('recover') }}</h1>
    <div v-if="state.site!.mail && !ticket" class="seg"><button :aria-pressed="!byCode" @click="byCode = false">{{ t('byEmail') }}</button><button :aria-pressed="byCode" @click="byCode = true">{{ t('byResetCode') }}</button></div>
    <form v-if="!byCode && !ticket" @submit.prevent="verify">
      <EmailCode v-model:email="f.email" v-model:code="f.code" purpose="recover" />
      <p v-if="s.error" class="msg err" role="alert">{{ s.error }}</p>
      <button :disabled="s.busy">{{ t('next') }}</button>
    </form>
    <p v-else-if="ticket && !accounts.length">{{ t('noAccounts') }}</p>
    <form v-else @submit.prevent="reset">
      <template v-if="byCode">
        <label class="f">{{ t('accountId') }}<input v-model="f.id" required autocomplete="username" spellcheck="false" placeholder="H-XXXXXXXX-X"></label>
        <label class="f">{{ t('resetCode') }}<input v-model="f.reset" required autocomplete="off" spellcheck="false"><small>{{ t('resetCodeHint') }}</small></label>
      </template>
      <label v-else class="f">{{ t('pickAccount') }}<select v-model="f.id"><option v-for="a in accounts" :key="a.id" :value="a.id">{{ a.id }}　{{ a.display_name }}</option></select></label>
      <label class="f">{{ t('newPassword') }}<input v-model="f.password" type="password" required minlength="10" maxlength="128" autocomplete="new-password"><small>{{ t('passwordHint') }}</small></label>
      <p class="msg warn">{{ t('recoverWarn') }}</p>
      <p v-if="s.error" class="msg err" role="alert">{{ s.error }}</p>
      <button :disabled="s.busy">{{ t('recover') }}</button>
    </form>
    <p style="margin-top:1.6rem"><a href="#/login">{{ t('signIn') }}</a></p>
  </div>
</template>
