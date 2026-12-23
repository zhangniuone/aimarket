<script setup lang="ts">
import { reactive } from 'vue'
import { api, go, route, state, t, useTask, type Site } from '../state'
const f = reactive({ token: route.value.query.get('token') ?? '', site_name: '', display_name: '', email: '', password: '', adult: false })
const { s, run } = useTask()
const submit = () => run(async () => {
  state.me = await api('POST', '/setup', f)
  state.site = await api<Site>('GET', '/site')
  go('/site')
})
</script>
<template>
  <div class="narrow">
    <h1>{{ t('setupTitle') }}</h1><p class="soft">{{ t('setupLead') }}</p>
    <form @submit.prevent="submit">
      <label class="f">{{ t('setupToken') }}<input v-model="f.token" required autocomplete="off"><small>{{ t('setupTokenHint') }}</small></label>
      <label class="f">{{ t('siteName') }}<input v-model="f.site_name" required maxlength="40"></label>
      <label class="f">{{ t('yourName') }}<input v-model="f.display_name" required maxlength="40" autocomplete="nickname"></label>
      <label class="f">{{ t('email') }}<input v-model="f.email" type="email" required autocomplete="email"></label>
      <label class="f">{{ t('password') }}<input v-model="f.password" type="password" required minlength="10" maxlength="128" autocomplete="new-password"><small>{{ t('passwordHint') }}</small></label>
      <label class="check"><input v-model="f.adult" type="checkbox" required><span>{{ t('adult') }}</span></label>
      <p v-if="s.error" class="msg err" role="alert">{{ s.error }}</p>
      <button :disabled="s.busy">{{ t('finishSetup') }}</button>
    </form>
  </div>
</template>
