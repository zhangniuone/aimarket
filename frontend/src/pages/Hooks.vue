<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { api, t, useTask } from '../state'
import Secret from './Secret.vue'
const items = ref<any[]>([]), url = ref(''), secret = ref('')
const { s, run } = useTask()
const load = async () => { items.value = (await api('GET', '/webhooks')).items }
onMounted(() => run(load))
const add = () => run(async () => { secret.value = (await api('POST', '/webhooks', { url: url.value })).secret; url.value = ''; await load() })
const drop = (id: number) => run(async () => { await api('DELETE', `/webhooks/${id}`); await load() })
</script>
<template>
  <section><h2>{{ t('webhooks') }}</h2><p class="soft">{{ t('webhooksLead') }}</p>
    <Secret v-if="secret" :value="secret" :note="t('webhookOnce')" @done="secret = ''" />
    <form v-else class="find" @submit.prevent="add"><input v-model="url" type="url" required placeholder="https://" :aria-label="t('webhooks')"><button class="alt" :disabled="s.busy">{{ t('add') }}</button></form>
    <p v-if="s.error" class="msg err" role="alert">{{ s.error }}</p>
    <ul class="log"><li v-for="x in items" :key="x.id"><div class="bar"><span style="overflow-wrap:anywhere">{{ x.url }}</span><button class="link bad" @click="drop(x.id)">{{ t('remove') }}</button></div><p v-if="x.disabled || x.error" class="soft small">{{ x.disabled ? t('webhookOff') : '' }} {{ x.error }}</p></li></ul>
  </section>
</template>
