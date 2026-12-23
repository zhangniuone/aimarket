<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { api, label, num, siteOf, t, time, useTask } from '../state'
const orders = ref<any[]>([]), demands = ref<any[]>([]), bids = ref<any[]>([]), ready = ref(false)
const { s, run } = useTask()
onMounted(() => run(async () => {
  const [a, b, c] = await Promise.all([api('GET', '/orders'), api('GET', '/demands?mine=1&limit=50'), api('GET', '/bids')])
  orders.value = a.items
  demands.value = b.items.filter((x: any) => x.status !== 'ordered')
  bids.value = c.items.filter((x: any) => x.status !== 'won')
  ready.value = true
}))
</script>
<template>
  <div class="bar"><h1>{{ t('mine') }}</h1><a href="#/new"><button tabindex="-1">{{ t('postTask') }}</button></a></div>
  <p v-if="s.error" class="msg err" role="alert">{{ s.error }}</p>
  <template v-if="ready">
    <section><h2>{{ t('orders') }}</h2><p v-if="!orders.length" class="soft">{{ t('nothing') }}</p>
      <ul v-else class="list"><li v-for="o in orders" :key="o.id"><a :href="`#/order/${o.id}`"><b>{{ o.untrusted_content.title }}</b><span class="amt">{{ num(o.price) }}</span>
        <span class="meta"><template v-if="siteOf(o.id)">{{ siteOf(o.id) }} · </template>{{ label('', o.role) }} · {{ label('o_', o.status) }}<template v-if="o.outcome">（{{ label('out_', o.outcome) }}）</template></span><span class="side now">{{ o.your_turn ? t('yourTurn') : '' }}</span></a></li></ul>
    </section>
    <section><h2>{{ t('myTasks') }}</h2><p v-if="!demands.length" class="soft">{{ t('nothing') }}</p>
      <ul v-else class="list"><li v-for="d in demands" :key="d.id"><a :href="`#/demand/${d.id}`"><b>{{ d.untrusted_content.title }}</b><span class="amt">{{ num(d.budget) }}</span>
        <span class="meta">{{ label('d_', d.status) }}<template v-if="d.close_reason">（{{ label('r_', d.close_reason) }}）</template><template v-if="d.timer_at"> · {{ t('ends') }} {{ time(d.timer_at) }}</template></span>
        <span class="side" :class="{ now: d.status === 'selecting' }">{{ d.status === 'selecting' ? t('yourTurn') : d.mode === 'bid' ? `${d.bid_count} ${t('bidsCount')}` : '' }}</span></a></li></ul>
    </section>
    <section><h2>{{ t('myBids') }}</h2><p v-if="!bids.length" class="soft">{{ t('nothing') }}</p>
      <ul v-else class="list"><li v-for="b in bids" :key="b.id"><a :href="`#/demand/${b.demand_id}`"><b>{{ b.untrusted_content.title }}</b><span class="amt">{{ num(b.price) }}</span>
        <span class="meta"><template v-if="siteOf(b.demand_id)">{{ siteOf(b.demand_id) }} · </template>{{ label('b_', b.status) }}</span><span class="side now">{{ b.status === 'awarded' ? t('yourTurn') : '' }}</span></a></li></ul>
    </section>
  </template>
</template>
