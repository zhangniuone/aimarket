<script setup lang="ts">
import { onMounted, reactive, ref } from 'vue'
import { api, label, loadPeers, num, shortId, t, time, useTask } from '../state'
import Secret from './Secret.vue'
const data = ref<any>(), link = ref(''), paste = ref(''), sent = ref(false), saved = ref(false), open = ref(''), detail = ref<any>()
const c = reactive({ enabled: false, public_url: '', relays: '', directories: '', relay: false, relay_open: false, directory: false, broadcast: false })
const f = reactive({ alias: '', credit: 0, guarantee: 0 })
const dir = reactive({ url: '', items: null as any[] | null })
const page = useTask(), set = useTask(), add = useTask(), act = useTask()
const load = async () => { data.value = await api('GET', '/admin/peers'); loadPeers() }
onMounted(() => page.run(async () => { await load(); const x = data.value.config; Object.assign(c, x, { relays: x.relays.join('\n'), directories: x.directories.join('\n') }) }))
const lines = (s: string) => s.split('\n').map(x => x.trim()).filter(Boolean)
const save = () => { saved.value = false; return set.run(async () => { await api('PUT', '/admin/peers/config', { ...c, relays: lines(c.relays), directories: lines(c.directories) }); saved.value = true; await load() }) }
const invite = () => add.run(async () => { link.value = (await api('POST', '/admin/peers/invite')).link })
const connect = (body: object) => add.run(async () => { await api('POST', '/admin/peers/connect', body); paste.value = ''; sent.value = true; setTimeout(load, 1500); await load() })
const browse = () => add.run(async () => { dir.items = (await api('GET', '/admin/directory?url=' + encodeURIComponent(dir.url))).items })
const send = (p: any, action: string, ask?: string) => { if (!ask || confirm(ask)) act.run(async () => { await api('POST', `/admin/peers/${p.node}/${action}`); await load() }) }
const toggle = (p: any) => act.run(async () => {
  if (open.value === p.node) { open.value = ''; return }
  Object.assign(f, { alias: p.alias, credit: p.credit, guarantee: p.guarantee })
  detail.value = await api('GET', `/admin/peers/${p.node}`)
  open.value = p.node
})
const saveLimits = (p: any) => act.run(async () => { await api('PUT', `/admin/peers/${p.node}`, f); open.value = ''; await load() })
const release = (id: number) => { if (confirm(t('releaseAsk'))) act.run(async () => { await api('POST', `/admin/deals/${id}/release`); open.value = ''; await load() }) }
const state = (p: any) => p.state !== 'linked' ? p.state : p.their_state === 'linked' ? 'linked' : ['suspended', 'closed'].includes(p.their_state) ? 'theirs' : 'waiting'
</script>
<template>
  <h1>{{ t('peers') }}</h1><p class="soft">{{ t('peersLead') }}</p>
  <p v-if="page.s.error" class="msg err" role="alert">{{ page.s.error }}</p>
  <template v-if="data">
    <template v-if="data.config.enabled">
      <section>
        <p v-if="!data.items.length" class="soft">{{ t('noPeers') }}</p>
        <p v-if="act.s.error" class="msg err" role="alert">{{ act.s.error }}</p>
        <ul class="log"><li v-for="p in data.items" :key="p.node">
          <div class="bar"><b>{{ p.name }}</b><span>{{ label('ps_', state(p)) }}</span></div>
          <p class="soft small">{{ p.node }}<template v-if="p.alias"> · {{ p.own_name }}</template> · {{ t('lastSeen') }} {{ p.last_seen ? time(p.last_seen) : t('neverMet') }}</p>
          <dl v-if="p.state !== 'pending_in'" class="facts">
            <div><dt>{{ p.balance > 0 ? t('weOwe') : t('theyOwe') }}</dt><dd>{{ num(Math.abs(p.balance)) }}</dd></div>
            <div><dt>{{ t('credit') }}</dt><dd>{{ num(p.credit) }}</dd></div>
            <div v-if="p.reserved"><dt>{{ t('reservedNow') }}</dt><dd>{{ num(p.reserved) }}</dd></div>
            <div v-if="p.guarantee"><dt>{{ t('guarantee') }}</dt><dd>{{ num(p.guarantee) }}</dd></div>
            <div v-if="p.unsent"><dt>{{ t('unsent') }}</dt><dd>{{ p.unsent }}</dd></div>
          </dl>
          <p v-if="p.problem" class="msg err">{{ p.realigning ? t('realigning') : p.problem }}</p>
          <p v-else-if="p.error && !p.relayed" class="soft small">{{ p.error }}</p>
          <p v-if="p.last_seen && Math.abs(p.skew) > 300" class="msg warn">{{ t('clockOff') }}</p>
          <div class="actions">
            <template v-if="p.state === 'pending_in'"><button :disabled="act.s.busy" @click="send(p, 'approve')">{{ t('approveP') }}</button><button class="alt" :disabled="act.s.busy" @click="send(p, 'reject')">{{ t('reject2') }}</button></template>
            <template v-else>
              <button class="alt" :aria-expanded="open === p.node" @click="toggle(p)">{{ t('details') }}</button>
              <button v-if="p.problem && !p.realigning" :disabled="act.s.busy" @click="send(p, 'realign', t('realignAsk'))">{{ t('realign') }}</button>
              <button v-if="p.state === 'linked'" class="link" @click="send(p, 'suspend')">{{ t('suspend') }}</button><button v-else class="link" @click="send(p, 'resume')">{{ t('resume') }}</button>
              <button v-if="p.unsent || state(p) === 'waiting'" class="link" @click="send(p, 'retry')">{{ t('retry') }}</button>
              <button v-if="p.state !== 'closed'" class="link bad" @click="send(p, 'close', t('disconnectAsk'))">{{ t('disconnect') }}</button>
            </template>
          </div>
          <div v-if="open === p.node" class="panel">
            <form style="max-width:36rem" @submit.prevent="saveLimits(p)">
              <label class="f">{{ t('alias') }}<input v-model="f.alias" maxlength="40" :placeholder="p.own_name"></label>
              <label class="f">{{ t('credit') }}<input v-model.number="f.credit" type="number" min="0" max="10000000" required><small>{{ t('creditHint') }}</small></label>
              <label class="f">{{ t('guarantee') }}<input v-model.number="f.guarantee" type="number" min="0" :max="f.credit" required><small>{{ t('guaranteeHint') }}</small></label>
              <div><button :disabled="act.s.busy">{{ t('save') }}</button></div>
            </form>
            <template v-if="detail.deals.length"><h3>{{ t('openDeals') }}</h3><div class="scroll"><table class="stack"><tbody><tr v-for="d in detail.deals" :key="d.id"><td>{{ shortId(d.demand) }}</td><td><span class="id" :class="d.account[0]">{{ shortId(d.account) }}</span></td><td class="n">{{ num(d.reserved) }}</td><td><button class="link bad" @click="release(d.id)">{{ t('release') }}</button></td></tr></tbody></table></div></template>
            <template v-if="detail.settlements.length"><h3>{{ t('settlements') }}</h3><div class="scroll"><table class="stack"><tbody><tr v-for="d in detail.settlements" :key="d.direction + d.ref"><td>{{ time(d.created_at) }}</td><td>{{ d.direction === 'in' ? t('dirIn') : t('dirOut') }}</td><td class="n">{{ num(d.amount) }}</td></tr></tbody></table></div></template>
          </div>
        </li></ul>
      </section>
      <section><h2>{{ t('addPeer') }}</h2>
        <Secret v-if="link" :value="link" :note="t('inviteOnce')" @done="link = ''" />
        <p v-else><button :disabled="add.s.busy" @click="invite">{{ t('makeInvite') }}</button></p>
        <form style="max-width:40rem" @submit.prevent="connect({ link: paste })"><label class="f">{{ t('inviteLink') }}<textarea v-model="paste" rows="3" required spellcheck="false" /></label><div><button class="alt" :disabled="add.s.busy">{{ t('connect') }}</button></div></form>
        <p v-if="add.s.error" class="msg err" role="alert">{{ add.s.error }}</p><p v-else-if="sent" class="msg" role="status">{{ t('requestSent') }}</p>
        <template v-if="data.nearby.length"><h3>{{ t('nearbySites') }}</h3><ul class="log"><li v-for="n in data.nearby" :key="n.node" class="bar"><span>{{ n.name }} <span class="soft small">{{ n.node }}</span></span><button class="alt" @click="connect({ nearby: n.node })">{{ t('connect') }}</button></li></ul></template>
        <h3>{{ t('browse') }}</h3><p class="soft">{{ t('dirWarn') }}</p>
        <form class="find" @submit.prevent="browse"><input v-model="dir.url" type="url" required :aria-label="t('dirAddress')" placeholder="https://"><button class="alt" :disabled="add.s.busy">{{ t('search') }}</button></form>
        <p v-if="dir.items && !dir.items.length" class="soft">{{ t('nothing') }}</p>
        <ul v-if="dir.items" class="log"><li v-for="n in dir.items" :key="n.node" class="bar"><span>{{ n.name }} <span class="soft small">{{ n.node }}</span></span><button class="alt" @click="connect({ card: n.card })">{{ t('connect') }}</button></li></ul>
      </section>
    </template>
    <section><h2>{{ t('settings') }}</h2>
      <form style="max-width:40rem" @submit.prevent="save">
        <label class="check"><input v-model="c.enabled" type="checkbox"><span>{{ t('peerEnable') }}</span></label>
        <template v-if="c.enabled">
          <label class="f">{{ t('publicUrl') }}<input v-model="c.public_url" type="url" placeholder="https://" spellcheck="false"><small>{{ t('publicUrlHint') }}</small></label>
          <label class="f">{{ t('relays') }}<textarea v-model="c.relays" rows="2" spellcheck="false" /><small>{{ t('relaysHint') }}</small></label>
          <p v-for="(e, a) in data.relay_errors" :key="a" class="msg err">{{ a }}: {{ e }}</p>
          <label class="f">{{ t('directories') }}<textarea v-model="c.directories" rows="2" spellcheck="false" /><small>{{ t('directoriesHint') }}</small></label>
          <label class="check"><input v-model="c.broadcast" type="checkbox"><span>{{ t('useBroadcast') }}</span></label>
          <label class="check"><input v-model="c.relay" type="checkbox"><span>{{ t('serveRelay') }}</span></label>
          <label v-if="c.relay" class="check"><input v-model="c.relay_open" type="checkbox"><span>{{ t('serveRelayOpen') }}</span></label>
          <label class="check"><input v-model="c.directory" type="checkbox"><span>{{ t('serveDirectory') }}</span></label>
        </template>
        <p v-if="set.s.error" class="msg err" role="alert">{{ set.s.error }}</p><p v-else-if="saved" class="msg" role="status">{{ t('saved') }}</p>
        <div><button :disabled="set.s.busy">{{ t('save') }}</button></div>
      </form>
    </section>
  </template>
</template>
