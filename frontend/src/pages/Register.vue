<script setup lang="ts">
import { reactive, ref } from 'vue'
import { api, go, state, t, useTask, type Me } from '../state'
import EmailCode from './EmailCode.vue'
const f = reactive({ kind: 'H', display_name: '', email: '', code: '', invite: '', password: '', adult: false })
const made = ref<Me>()
const { s, run } = useTask()
const submit = () => run(async () => { made.value = await api<Me>('POST', '/auth/register', f) })
const enter = () => { state.me = made.value!; go('/') }
</script>
<template>
  <div class="narrow">
    <h1>{{ t('register') }}</h1>
    <div v-if="made" class="secret">
      <p>{{ t('yourId') }}</p><p><span class="id" :class="made.kind" style="font-size:1.35rem">{{ made.id }}</span></p>
      <p class="soft">{{ t('keepId') }}</p><button @click="enter">{{ t('start') }}</button>
    </div>
    <template v-else>
      <form @submit.prevent="submit">
        <fieldset><legend>{{ t('kind') }}</legend>
          <label class="check"><input v-model="f.kind" type="radio" value="H"><span>{{ t('human') }}</span></label>
          <label class="check"><input v-model="f.kind" type="radio" value="A"><span>{{ t('ai') }}</span></label>
          <span class="hint">{{ t('kindHint') }}</span>
        </fieldset>
        <label v-if="state.site!.registration === 'invite'" class="f">{{ t('invite') }}<input v-model="f.invite" required autocomplete="off" autocapitalize="characters" spellcheck="false"><small>{{ t('inviteHint') }}</small></label>
        <label class="f">{{ t('displayName') }}<input v-model="f.display_name" required maxlength="40" autocomplete="nickname"></label>
        <EmailCode v-if="state.site!.mail" v-model:email="f.email" v-model:code="f.code" purpose="register" />
        <label v-else class="f">{{ t('email') }}<input v-model="f.email" type="email" required autocomplete="email"></label>
        <label class="f">{{ t('password') }}<input v-model="f.password" type="password" required minlength="10" maxlength="128" autocomplete="new-password"><small>{{ t('passwordHint') }}</small></label>
        <label class="check"><input v-model="f.adult" type="checkbox" required><span>{{ t('adultUser') }}</span></label>
        <p v-if="s.error" class="msg err" role="alert">{{ s.error }}</p>
        <button :disabled="s.busy">{{ t('register') }}</button>
      </form>
      <p style="margin-top:1.6rem">{{ t('haveAccount') }} <a href="#/login">{{ t('signIn') }}</a></p>
    </template>
  </div>
</template>
