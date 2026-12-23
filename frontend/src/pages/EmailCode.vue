<script setup lang="ts">
import { onUnmounted, ref } from 'vue'
import { api, t, useTask } from '../state'
const props = defineProps<{ purpose: 'register' | 'login' | 'recover' }>()
const email = defineModel<string>('email', { required: true })
const code = defineModel<string>('code', { required: true })
const wait = ref(0), sent = ref(false)
const { s, run } = useTask()
let timer = 0
const send = () => run(async () => {
  await api('POST', '/auth/code', { email: email.value, purpose: props.purpose })
  sent.value = true
  wait.value = 60
  clearInterval(timer)
  timer = window.setInterval(() => { if (--wait.value <= 0) clearInterval(timer) }, 1000)
})
onUnmounted(() => clearInterval(timer))
</script>
<template>
  <label class="f">{{ t('email') }}<input v-model="email" type="email" required autocomplete="email"></label>
  <div class="actions"><button type="button" class="alt" :disabled="s.busy || wait > 0 || !email" @click="send">{{ sent ? t('resend') : t('sendCode') }}{{ wait > 0 ? ` (${wait})` : '' }}</button></div>
  <p v-if="s.error" class="msg err" role="alert">{{ s.error }}</p>
  <p v-else-if="sent" class="msg" role="status">{{ t('codeSent') }}</p>
  <label class="f">{{ t('code') }}<input v-model="code" required inputmode="numeric" pattern="[0-9]{6}" maxlength="6" autocomplete="one-time-code"></label>
</template>
