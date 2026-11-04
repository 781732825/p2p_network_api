<script setup lang="ts">
import { computed, ref } from 'vue'
import { ok, post } from '../../lib/api'

// 配置项较多，用宽松类型：后端 /api/config 的字段随版本演进，
// 前端强类型只会导致每加一个配置就要改两处。
type Cfg = Record<string, any>

const cfg = ref<Cfg>({})
const loading = ref(false)
const err = ref('')
const msg = ref('')
const swarmKeys = ref('')

const dangerous = ref(false)

/**
 * 上一次保存的应用效果（服务端返回）。
 *
 * 为什么需要：服务端 `conf()` 每次读都取最新原子指针，所以大部分字段
 * **保存即生效**（min_api_version / sig_replay / swarm_group_keys …），
 * 只有端口、TLS、库路径这类启动时读一次的才要重启。
 * 此前界面一律说"需要重启"，改 min_api_version 的人会以为没生效。
 */
type ApplyReport = {
  applied?: string[]
  need_restart?: string[]
  groups?: { label: string; fields: string[] }[]
}
const apply = ref<ApplyReport | null>(null)

const boolFields = [
  ['tcp_observe', 'TCP 观测'],
  ['web_enabled', 'Web 管理台'],
  ['metrics_enabled', '指标采样'],
  ['credit_same_ip', '同 IP 计入上传'],
  ['sig_secure', '信令防篡改'],
  ['sig_replay', '信令防重放'],
  ['memory_cleanup_enabled', '定时清理内存'],
  ['enforce_group_exist', '强制群组存在'],
] as const

const numFields = [
  ['port', '主 UDP 端口'],
  ['web_port', 'Web 端口'],
  ['event_max', '事件保留条数'],
  ['max_devices', '设备数上限（0=不限）'],
  ['metrics_interval_min', '采样间隔（分钟）'],
  ['metrics_max', '采样保留条数'],
  ['min_api_version', '最低 API 版本'],
  ['upload_reset_days', '上传清零周期（天）'],
  ['sig_replay_min', '防重放窗口（分钟）'],
  ['memory_cleanup_hours', '清理间隔（小时）'],
  // swarm 容量上限：开放模式下可无鉴权登记，必须设上限防内存耗尽；
  // 但合理规模随部署而变（几台机器的内网 vs 上千节点公网）。
  // 此前只能手改 config.json（文档声称"已可配置"，UI 却没有入口）。
  ['swarm_max_files', 'swarm 文件清单上限（0=默认 5000）'],
  ['swarm_max_chunks', '单清单块数上限（0=默认 100000）'],
] as const

const strFields = [
  ['ip2', '第二公网 IP'],
  ['group_db', '群组数据库路径'],
  ['group_create_key', '群组创建密钥'],
  ['tls_cert', 'TLS 证书路径'],
  ['tls_key', 'TLS 私钥路径'],
  ['min_ver_msg', '低版本拒绝信息'],
] as const

// trusted_proxies 是字符串数组，输入框只能编辑字符串：
// 载入时 join，保存时按逗号拆回数组。
const trustedProxiesText = ref('')

async function load() {
  loading.value = true
  try {
    const j = await ok<Cfg>('system', '/api/config')
    trustedProxiesText.value = Array.isArray(j.trusted_proxies) ? j.trusted_proxies.join(', ') : ''
    // admin_password 后端脱敏返回空串；不回填以免误覆盖
    j.admin_password = ''
    cfg.value = j
    swarmKeys.value = (j.swarm_group_keys ?? []).join(', ')
    err.value = ''
  } catch (e: any) {
    err.value = e?.message ?? '加载失败'
  } finally {
    loading.value = false
  }
}
load()

const tlsState = computed(() => {
  const c = !!cfg.value.tls_cert
  const k = !!cfg.value.tls_key
  if (c && k) return { text: '已启用 HTTPS', tone: 'text-emerald-600' }
  if (c || k) return { text: '⚠️ 只配置了一项，服务器将拒绝启动', tone: 'text-red-600' }
  return { text: '当前为 HTTP', tone: 'text-slate-500' }
})

async function save() {
  if (!confirm('保存配置？\n\n部分字段立即生效，部分需要重启——保存后会告诉你具体哪些。')) return
  try {
    const body = { ...cfg.value }
    body.swarm_group_keys = swarmKeys.value
      .split(',')
      .map((s) => s.trim())
      .filter(Boolean)
    body.trusted_proxies = trustedProxiesText.value
      .split(',')
      .map((s) => s.trim())
      .filter(Boolean)
    const r = await post<{ ok: boolean; apply?: ApplyReport }>('system', '/api/config/save', body)
    apply.value = r?.apply ?? null
    const nr = apply.value?.need_restart ?? []
    msg.value = nr.length === 0
      ? '已保存，全部字段立即生效。'
      : `已保存。${nr.length} 项需重启后生效：${nr.join('、')}`
    // 有需重启项时不自动清空，让用户看清是哪几项
    if (nr.length === 0) window.setTimeout(() => (msg.value = ''), 5000)
  } catch (e: any) {
    err.value = e?.message ?? '保存失败'
  }
}

/**
 * 立即触发一次内存清理（POST /api/cleanup，F-42）。
 *
 * 与「定时清理内存」的关系：那个开关让服务器按 hours 周期自动清；
 * 这个按钮是"现在立刻清一次"，用于排查内存增长时手动观察效果。
 */
async function cleanupNow() {
  try {
    await post('system', '/api/cleanup')
    msg.value = '已触发一次内存清理（结果可在事件日志里看到）'
    window.setTimeout(() => (msg.value = ''), 5000)
  } catch (e: any) {
    err.value = e?.message ?? '清理失败'
  }
}

async function restart() {
  if (!confirm('确认重启服务器？当前所有连接会中断。')) return
  try {
    await post('system', '/api/restart')
    msg.value = '重启指令已发送，页面稍后需重新登录。'
  } catch (e: any) {
    err.value = e?.message ?? '重启失败'
  }
}
</script>

<template>
  <div class="max-w-3xl space-y-4">
    <div v-if="err" class="rounded-lg bg-red-50 px-3 py-2 text-sm text-red-600 dark:bg-red-950/40 dark:text-red-400">{{ err }}</div>
    <div v-if="msg" class="rounded-lg bg-emerald-50 px-3 py-2 text-sm text-emerald-700 dark:bg-emerald-950/40 dark:text-emerald-400">{{ msg }}</div>

    <!-- 上次保存的应用效果：哪些已生效、哪些要重启。
         放在这里而不是塞进 msg，是因为需要分组展示字段清单。 -->
    <div v-if="apply" class="card card-pad text-sm">
      <div class="mb-2 flex items-center justify-between">
        <h3 class="font-medium">上次保存的应用效果</h3>
        <button class="btn-ghost !px-2 !py-1 !text-xs" @click="apply = null">关闭</button>
      </div>
      <div v-if="(apply.applied?.length ?? 0) > 0" class="mb-2">
        <div class="text-emerald-600 dark:text-emerald-400">✓ 已立即生效（{{ apply.applied!.length }} 项）</div>
        <div class="mt-1 flex flex-wrap gap-1">
          <code v-for="f in apply.applied" :key="f"
                class="rounded bg-emerald-50 px-1.5 py-0.5 text-xs dark:bg-emerald-950/40">{{ f }}</code>
        </div>
      </div>
      <div v-if="(apply.need_restart?.length ?? 0) > 0">
        <div class="text-amber-600 dark:text-amber-400">⏳ 需重启后生效（{{ apply.need_restart!.length }} 项）</div>
        <div class="mt-1 flex flex-wrap gap-1">
          <code v-for="f in apply.need_restart" :key="f"
                class="rounded bg-amber-50 px-1.5 py-0.5 text-xs dark:bg-amber-950/40">{{ f }}</code>
        </div>
      </div>
      <div v-if="!apply.applied?.length && !apply.need_restart?.length"
           class="text-slate-500">配置没有变化。</div>
      <p v-if="apply.groups?.length" class="mt-3 border-t border-slate-100 pt-2 text-xs text-slate-500 dark:border-slate-800">
        判定依据：服务端运行期是否每次读取该配置。
        <span v-for="g in apply.groups" :key="g.label">
          「{{ g.label }}」共 {{ g.fields.length }} 项。
        </span>
      </p>
    </div>

    <div class="card card-pad">
      <div class="flex items-center justify-between">
        <h3 class="text-sm font-semibold">TLS / HTTPS</h3>
        <span class="text-xs" :class="tlsState.tone">{{ tlsState.text }}</span>
      </div>
      <p class="mt-1 text-xs text-slate-500">
        证书与私钥必须<strong>同时</strong>填写才启用 HTTPS；只填一项会拒绝启动（防止静默降级为明文）。
      </p>
      <div class="mt-3 grid gap-2 sm:grid-cols-2">
        <div v-for="[k, label] in [['tls_cert', 'TLS 证书路径'], ['tls_key', 'TLS 私钥路径']] as const" :key="k">
          <label class="label">{{ label }}</label>
          <input v-model="cfg[k]" class="input" placeholder="/path/to/file.pem" />
        </div>
      </div>
    </div>

    <div class="card card-pad">
      <h3 class="text-sm font-semibold">群组</h3>
      <div class="mt-3 space-y-3">
        <div>
          <label class="label">群组数据库路径（留空 = config.json 同目录 groups.db）</label>
          <input v-model="cfg.group_db" class="input" placeholder="groups.db" />
        </div>
        <div>
          <label class="label">群组创建密钥（留空 = 任何人可创建群组）</label>
          <input v-model="cfg.group_create_key" class="input" placeholder="留空则开放创建" />
        </div>
        <label class="flex items-center gap-2 text-sm">
          <input v-model="cfg.enforce_group_exist" type="checkbox" class="h-4 w-4" />
          <span>强制群组必须已创建才能加入</span>
        </label>
        <div>
          <label class="label">群组密钥白名单（逗号分隔；此表中的群组视为已登记）</label>
          <input v-model="swarmKeys" class="input" placeholder="group-a, group-b" />
        </div>
      </div>
    </div>

    <div class="card card-pad">
      <h3 class="text-sm font-semibold">网络</h3>
      <div class="mt-3 grid gap-2 sm:grid-cols-2">
        <div v-for="[k, label] in numFields.filter(([k]) => k === 'port' || k === 'web_port')" :key="k">
          <label class="label">{{ label }}</label>
          <input v-model.number="cfg[k]" type="number" class="input" />
        </div>
        <div>
          <label class="label">第二公网 IP</label>
          <input v-model="cfg.ip2" class="input" placeholder="可选" />
        </div>
      </div>
      <label class="mt-3 flex items-center gap-2 text-sm">
        <input v-model="cfg.tcp_observe" type="checkbox" class="h-4 w-4" />
        <span>启用 TCP 观测（TCP 打洞候选）</span>
      </label>
    </div>

    <div class="card card-pad">
      <h3 class="text-sm font-semibold">其他</h3>
      <div class="mt-3 grid gap-2 sm:grid-cols-2">
        <div v-for="[k, label] in numFields.filter(([k]) => k !== 'port' && k !== 'web_port')" :key="k">
          <label class="label">{{ label }}</label>
          <input v-model.number="cfg[k]" type="number" class="input" />
        </div>
        <div v-for="[k, label] in strFields.filter(([k]) => k !== 'ip2' && k !== 'group_db' && k !== 'group_create_key' && !k.startsWith('tls_'))" :key="k">
          <label class="label">{{ label }}</label>
          <input v-model="cfg[k]" class="input" />
        </div>
      </div>

      <!-- 反向代理信任来源（数组）。用逗号分隔编辑，保存时拆成数组。 -->
      <div class="mt-3">
        <label class="label">信任的反向代理（IP 或 CIDR，逗号分隔）</label>
        <input v-model="trustedProxiesText" class="input font-mono text-sm"
               placeholder="留空 = 不信任 X-Forwarded-For；例：127.0.0.1/32, 10.0.0.0/8" />
        <p class="mt-1 text-xs text-slate-400">
          只在来源 IP 命中本列表时才采信 <code class="font-mono">X-Forwarded-For</code>。
          填 <code class="font-mono">0.0.0.0/0</code> 等于让任何人伪造 IP 绕过限流与封禁。
          不配置时反代部署下所有客户端共用一个限流桶（登录锁定会误伤全员）。
        </p>
      </div>
      <div class="mt-3 grid gap-1 sm:grid-cols-2">
        <label v-for="[k, label] in boolFields" :key="k" class="flex items-center gap-2 text-sm">
          <input v-model="cfg[k]" type="checkbox" class="h-4 w-4" />
          <span>{{ label }}</span>
        </label>
      </div>
    </div>

    <div class="card card-pad border-red-300 dark:border-red-900">
      <h3 class="text-sm font-semibold text-red-600 dark:text-red-400">危险操作</h3>
      <label class="mt-2 flex items-center gap-2 text-sm">
        <input v-model="dangerous" type="checkbox" class="h-4 w-4" />
        <span>我了解这些操作会中断服务</span>
      </label>
      <div class="mt-3 flex flex-wrap gap-2">
        <button class="btn-primary" @click="save">保存配置</button>
        <button class="btn-ghost" @click="cleanupNow">立即清理内存</button>
        <button class="btn-danger" :disabled="!dangerous" @click="restart">重启服务器</button>
      </div>
      <p class="mt-2 text-xs text-slate-400">
        重启会断开全部连接与已登录会话；配置变更在重启后生效。
        「立即清理内存」只触发一次手动清理，不影响上面的定时清理开关。
      </p>
    </div>
  </div>
</template>
