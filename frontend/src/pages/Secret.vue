<script setup lang="ts">
import { ref } from 'vue'
import { t } from '../state'
const props = defineProps<{ value: string; note: string }>()
defineEmits<{ done: [] }>()
const copied = ref(false)
const box = ref<HTMLElement>()
async function copy() {
  try { await navigator.clipboard.writeText(props.value); copied.value = true } catch {
    // 非 HTTPS 的内网地址不允许写剪贴板，改为选中文字
    getSelection()?.selectAllChildren(box.value!)
  }
}
</script>
<template>
  <div class="secret">
    <p class="msg warn">{{ note }}</p>
    <code ref="box">{{ value }}</code>
    <div class="actions"><button @click="copy">{{ copied ? t('copied') : t('copy') }}</button><button class="alt" @click="$emit('done')">{{ t('done') }}</button></div>
  </div>
</template>
