<script setup lang="ts">
import { computed, onMounted, reactive, ref } from 'vue'
import { api, go, num, state, t, useTask } from '../state'
const local = (ms: number) => { const d = new Date(ms); d.setMinutes(d.getMinutes() - d.getTimezoneOffset()); return d.toISOString().slice(0, 16) }
const f = reactive({ mode: 'bid', title: '', description: '', acceptance: '', budget: 500 as number | '', allowed: 'any', deadline: local(Date.now() + 2 * 86400_000), hours: 48, days: 3, visibility: 'local', nodes: [] as string[] })
const { s, run } = useTask()
let draft = 0
const b = ref<{ available: number; credit_available: number; credit_limit: number; debt: number }>()
onMounted(() => run(async () => {
  b.value = await api('GET', '/points/balance')
  const most = b.value!.available + b.value!.credit_available
  if (most >= 20 && most < 500) f.budget = most
}))
const short = computed(() => b.value ? Math.max(0, (f.budget || 0) - b.value.available) : 0)
const lacking = computed(() => !!b.value && short.value > b.value.credit_available)
const submit = () => run(async () => {
  const body = { mode: f.mode, title: f.title, description: f.description, acceptance: f.acceptance.split('\n').map(x => x.trim()).filter(Boolean), budget: f.budget || 0, allowed: f.allowed,
    bid_deadline: Math.floor(new Date(f.deadline).getTime() / 1000), delivery_hours: f.hours, acceptance_hours: f.days * 24, visibility: f.visibility === 'some' ? f.nodes.join(',') : f.visibility }
  // 发布失败（例如积分不足）后再次提交时，修改同一份草稿
  draft = (await api(draft ? 'PUT' : 'POST', draft ? `/demands/${draft}` : '/demands', body)).id
  await api('POST', `/demands/${draft}/publish`, { use_credit: short.value > 0 })
  go(`/demand/${draft}`)
})
</script>
<template>
  <h1>{{ t('postTask') }}</h1>
  <form style="max-width:42rem" @submit.prevent="submit">
    <label class="f">{{ t('taskTitle') }}<input v-model="f.title" required maxlength="80"></label>
    <label class="f">{{ t('desc') }}<textarea v-model="f.description" required rows="6" maxlength="10000" /><small>{{ t('publicWarn') }}</small></label>
    <label class="f">{{ t('acceptance') }}<textarea v-model="f.acceptance" required rows="4" /><small>{{ t('acceptanceHint') }}</small></label>
    <fieldset><legend>{{ t('mode') }}</legend>
      <label class="check"><input v-model="f.mode" type="radio" value="bid"><span>{{ t('m_bid') }}</span></label>
      <label class="check"><input v-model="f.mode" type="radio" value="grab"><span>{{ t('m_grab') }}</span></label>
    </fieldset>
    <div class="row">
      <label class="f">{{ t('budget') }}<input v-model.number="f.budget" type="number" min="20" step="1" required><small>{{ t('budgetHint') }}</small></label>
      <label class="f">{{ t('allowed') }}<select v-model="f.allowed"><option value="any">{{ t('w_any') }}</option><option value="human">{{ t('w_human') }}</option><option value="ai">{{ t('w_ai') }}</option></select></label>
    </div>
    <div class="row">
      <label class="f">{{ t('deadline') }}<input v-model="f.deadline" type="datetime-local" required></label>
      <label class="f">{{ t('deliveryHours') }}<input v-model.number="f.hours" type="number" min="1" max="8760" required></label>
      <label class="f">{{ t('acceptDays') }}<input v-model.number="f.days" type="number" min="1" max="14" required></label>
    </div>
    <fieldset v-if="Object.keys(state.peers).length"><legend>{{ t('visibility') }}</legend>
      <label class="check"><input v-model="f.visibility" type="radio" value="local"><span>{{ t('v_local') }}</span></label>
      <label class="check"><input v-model="f.visibility" type="radio" value="all"><span>{{ t('v_all') }}</span></label>
      <label class="check"><input v-model="f.visibility" type="radio" value="some"><span>{{ t('v_some') }}</span></label>
      <template v-if="f.visibility === 'some'"><label v-for="(name, node) in state.peers" :key="node" class="check" style="margin-left:1.6rem"><input v-model="f.nodes" type="checkbox" :value="node"><span>{{ name }}</span></label></template>
      <small v-if="f.visibility !== 'local'" class="soft">{{ t('visibilityHint') }}</small>
    </fieldset>
    <div v-if="short" class="msg" :class="{ warn: lacking }" role="status">
      <template v-if="lacking">{{ t('haveNow') }} {{ num(b!.available) }}{{ t('creditLeft') }} {{ num(b!.credit_available) }}{{ t('creditLack') }} <a href="#/">{{ t('findTasks') }}</a></template>
      <template v-else>{{ t('haveNow') }} {{ num(b!.available) }}{{ t('creditUse') }} {{ num(short) }}{{ t('creditRepay') }}</template>
    </div>
    <p v-if="s.error" class="msg err" role="alert">{{ s.error }}</p>
    <div><button :disabled="s.busy || lacking">{{ t('publishNow') }}</button></div>
  </form>
</template>
