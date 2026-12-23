<script setup lang="ts">
import { computed } from 'vue'
import { shortId, siteOf, t, type Profile } from '../state'
const props = defineProps<{ p: Profile }>()
const site = computed(() => siteOf(props.p.id))
</script>
<template><span><span class="id" :class="p.kind" :title="p.id">{{ shortId(p.id) }}</span> {{ p.display_name }}<template v-if="site">{{ ' ' }}<span class="soft">{{ t('fromSite') }} {{ site }}</span></template> <span class="soft small">{{ t('completedN') }} {{ p.completed }}<template v-if="p.failed">, {{ t('failedN') }} {{ p.failed }}</template><template v-if="p.rating">, {{ t('ratingN') }} {{ p.rating.toFixed(1) }} ({{ p.rating_count }})</template><template v-if="p.reported">, {{ t('reportedDone') }} {{ p.reported.completed }}</template></span></span></template>
