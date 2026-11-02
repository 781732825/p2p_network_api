<script setup lang="ts">
import { computed, ref } from 'vue'
import StatCard from '../../components/StatCard.vue'
import { ok, post, fmtBytes, fmtTime, type AdminGroupsResp, type AdminGroup, ApiError } from '../../lib/api'
import { usePolling } from '../../lib/usePolling'

const q = ref('')
const { data, error, reload } = usePolling<AdminGroupsResp>(
  () => ok('system', `/api/admin/groups${q.value ? `?q=${encodeURIComponent(q.value)}` : ''}`),
  5000,
)

// 新建群组：
//
// 两种模式（互斥）：
//   - 自选密码：用户填管理密码 + 安全密码 + 确认。便于交接与记忆。
//   - 服务器生成：不填密码，由服务器生成 32 位随机串并一次性展示（强度更高）。
//
// 两种都必须过验证码：本端点无需登录，仅靠静态 group_create_key
// 挡不住“密钥泄漏后无限制批量建群”。
const createOpen = ref(false)
const newName = ref('')
const newNote = ref('')
const newKey = ref('')
const useOwnPasswords = ref(true)
const newAdminPass = ref('')
const newSecurityPass = ref('')
const newSecurityPass2 = ref('')
const newCaptchaAnswer = ref('')
const captcha = ref<{ challenge: string; question: string } | null>(null)
const captchaBusy = ref(false)
const created = ref<{ admin: string; security: string; generated: boolean } | null>(null)
const busy = ref(false)
const msg = ref('')
const msgTone = ref<'ok' | 'err'>('ok')

const MIN_PASS = 8
const passMismatch = computed(
  () => useOwnPasswords.value && newSecurityPass2.value !== '' && newSecurityPass.value !== newSecurityPass2.value,
)
const passTooShort = computed(
  () =>
    useOwnPasswords.value &&
    ((newAdminPass.value.length > 0 && newAdminPass.value.length < MIN_PASS) ||
      (newSecurityPass.value.length > 0 && newSecurityPass.value.length < MIN_PASS)),
)
const passSame = computed(
  () => useOwnPasswords.value && newAdminPass.value !== '' && newAdminPass.value === newSecurityPass.value,
)
const canCreate = computed(() => {
  if (busy.value || !newName.value.trim() || !captcha.value) return false
  if (!useOwnPasswords.value) return true
  return (
    newAdminPass.value.length >= MIN_PASS &&
    newSecurityPass.value.length >= MIN_PASS &&
    newSecurityPass.value === newSecurityPass2.value &&
    newAdminPass.value !== newSecurityPass.value
  )
})

// refreshCaptcha 取一道新题。打开表单、创建失败、切换模式时都要重取：
// 验证码是一次性的，用失败也不能再用。
async function refreshCaptcha() {
  captchaBusy.value = true
  newCaptchaAnswer.value = ''
  try {
    captcha.value = await ok<{ challenge: string; question: string }>('system', '/api/group/captcha')
  } catch (e) {
    captcha.value = null
    toast(e instanceof ApiError ? e.message : '获取验证码失败', 'err')
  } finally {
    captchaBusy.value = false
  }
}

function resetCreateForm() {
  newName.value = newNote.value = newKey.value = ''
  newAdminPass.value = newSecurityPass.value = newSecurityPass2.value = ''
  newCaptchaAnswer.value = ''
  captcha.value = null
}

async function openCreate() {
  createOpen.value = !createOpen.value
  if (createOpen.value) {
    resetCreateForm()
    await refreshCaptcha()
  }
}

const groups = computed(() => data.value?.groups ?? [])

function toast(text: string, tone: 'ok' | 'err' = 'ok') {
  msg.value = text
  msgTone.value = tone
  window.setTimeout(() => (msg.value = ''), 4000)
}

async function doCreate() {
  const ans = Number.parseInt(newCaptchaAnswer.value, 10)
  if (!Number.isFinite(ans)) {
    toast('请填写验证码答案', 'err')
    return
  }
  busy.value = true
  try {
    const j = await post<{ admin_password?: string; security_password?: string; generated: boolean }>(
      'system',
      '/api/group/create',
      {
        name: newName.value.trim(),
        note: newNote.value.trim(),
        create_key: newKey.value,
        captcha_id: captcha.value?.challenge ?? '',
        captcha_answer: ans,
        // 自选密码才传；不传 = 服务器生成
        ...(useOwnPasswords.value
          ? { admin_password: newAdminPass.value, security_password: newSecurityPass.value }
          : {}),
      },
    )
    if (j.generated) {
      created.value = { admin: j.admin_password!, security: j.security_password!, generated: true }
    } else {
      // 用户自选密码：不回显明文，只告诉群组已建好
      created.value = null
      toast(`群组「${newName.value.trim()}」已创建，可用你设置的密码登录`)
    }
    createOpen.value = false
    resetCreateForm()
    await reload()
  } catch (e) {
    // 验证码已消耗，必须重取——否则用户原地重试必然再失败
    await refreshCaptcha()
    toast(e instanceof ApiError ? e.message : '创建失败', 'err')
  } finally {
    busy.value = false
  }
}

async function act(g: AdminGroup, action: 'disable' | 'enable' | 'delete' | 'reset-password') {
  const label = { disable: '禁用', enable: '启用', delete: '删除', 'reset-password': '重置密码' }[action]
  if (action === 'delete' && !confirm(`确认删除群组「${g.name}」？该操作不可逆，会同时清除其文件登记。`)) return
  if (action === 'reset-password' && !confirm(`强制重置「${g.name}」的管理密码？该群组所有已登录会话将立即失效。`)) return
  busy.value = true
  try {
    const j = await post<any>('system', `/api/admin/group/${action}`, { group: g.name })
    if (action === 'reset-password') {
      created.value = { admin: j.admin_password, security: '（未变更）', generated: true }
    } else {
      toast(`已${label}：${g.name}`)
    }
    await reload()
  } catch (e) {
    toast(e instanceof ApiError ? e.message : `${label}失败`, 'err')
  } finally {
    busy.value = false
  }
}

function copy(v: string) {
  navigator.clipboard?.writeText(v)
  toast('已复制')
}
</script>

<template>
  <div class="space-y-4">
    <!-- 内存降级告警（必须显眼）：库打不开时群组数据不持久，且准入 fail-open。
         只写日志等于没告知：日志会被淡化，而管理员会把"建了群组"当持久事实。 -->
    <div v-if="data?.memory_mode" class="rounded-lg border border-amber-300 bg-amber-50 px-3 py-2 text-sm text-amber-800 dark:border-amber-800 dark:bg-amber-950/40 dark:text-amber-300">
      <p class="font-medium">群组库不可用：当前运行在内存模式</p>
      <p class="mt-1 text-xs">
        磁盘上的 <code class="font-mono">groups.db</code> 打不开（损坏/无权限/磁盘满），群组与管理员凭据
        <strong>重启后全部丢失</strong>。同时因为库是空的，准入判定已临时改为一律放行
        （fail-open，避免把存储故障放大成全员被拒）。
        修复库文件并重启后恢复正常。
      </p>
    </div>

    <div class="grid grid-cols-2 gap-3 lg:grid-cols-4">
      <StatCard label="群组总数" :value="data?.storage.groups_total ?? 0" />
      <StatCard label="已禁用" :value="data?.storage.groups_disabled ?? 0" :tone="(data?.storage.groups_disabled ?? 0) > 0 ? 'amber' : undefined" />
      <StatCard label="节点总数" :value="data?.storage.nodes ?? 0" />
      <StatCard label="在线节点" :value="data?.storage.online ?? 0" tone="green" />
    </div>

    <div v-if="msg" class="rounded-lg px-3 py-2 text-sm"
         :class="msgTone === 'ok' ? 'bg-emerald-50 text-emerald-700 dark:bg-emerald-950/40 dark:text-emerald-400'
                                  : 'bg-red-50 text-red-600 dark:bg-red-950/40 dark:text-red-400'">
      {{ msg }}
    </div>
    <div v-if="error" class="rounded-lg bg-red-50 px-3 py-2 text-sm text-red-600 dark:bg-red-950/40 dark:text-red-400">{{ error }}</div>

    <!-- 一次性密码展示 -->
    <div v-if="created" class="card card-pad border-amber-300 bg-amber-50 dark:border-amber-800 dark:bg-amber-950/30">
      <div class="mb-2 flex items-start justify-between gap-3">
        <div>
          <h3 class="text-sm font-semibold text-amber-800 dark:text-amber-300">请立即保存，此信息只显示一次</h3>
          <p class="mt-0.5 text-xs text-amber-700 dark:text-amber-400">
            管理密码用于登录群组后台；安全密码仅用于重置管理密码，不能登录。
          </p>
        </div>
        <button class="btn-ghost !px-2" @click="created = null">关闭</button>
      </div>
      <div class="space-y-2">
        <div class="flex items-center gap-2 rounded-lg bg-white px-3 py-2 dark:bg-slate-900">
          <span class="w-20 shrink-0 text-xs text-slate-500">管理密码</span>
          <code class="min-w-0 flex-1 truncate font-mono text-sm">{{ created.admin }}</code>
          <button class="btn-ghost !py-1 !text-xs" @click="copy(created.admin)">复制</button>
        </div>
        <div class="flex items-center gap-2 rounded-lg bg-white px-3 py-2 dark:bg-slate-900">
          <span class="w-20 shrink-0 text-xs text-slate-500">安全密码</span>
          <code class="min-w-0 flex-1 truncate font-mono text-sm">{{ created.security }}</code>
          <button class="btn-ghost !py-1 !text-xs" @click="copy(created.security)">复制</button>
        </div>
      </div>
    </div>

    <div class="card">
      <div class="flex flex-wrap items-center gap-2 border-b border-slate-200 p-3 dark:border-slate-800">
        <input v-model="q" class="input max-w-xs" placeholder="搜索群组名 / 备注…" />
        <button class="btn-ghost" @click="reload">刷新</button>
        <button class="btn-primary ml-auto" @click="openCreate">＋ 新建群组</button>
      </div>

      <!-- 新建表单：群组名 / 双密码 / 验证码 -->
      <div v-if="createOpen" class="border-b border-slate-200 p-3 dark:border-slate-800">
        <div class="grid gap-3 sm:grid-cols-2">
          <div>
            <label class="label">群组名 <span class="text-red-500">*</span></label>
            <input v-model="newName" class="input" placeholder="1~128 字符，先到先得" maxlength="128" />
          </div>
          <div>
            <label class="label">备注（可选）</label>
            <input v-model="newNote" class="input" placeholder="用途 / 归属人" />
          </div>
        </div>

        <!-- 密码模式选择 -->
        <div class="mt-3 flex flex-wrap gap-4 text-sm">
          <label class="flex cursor-pointer items-center gap-2">
            <input v-model="useOwnPasswords" type="radio" :value="true" />
            <span>自己设置密码</span>
          </label>
          <label class="flex cursor-pointer items-center gap-2">
            <input v-model="useOwnPasswords" type="radio" :value="false" />
            <span>由服务器生成（更安全，创建后一次性展示）</span>
          </label>
        </div>

        <div v-if="useOwnPasswords" class="mt-3 grid gap-3 sm:grid-cols-3">
          <div>
            <label class="label">管理密码 <span class="text-red-500">*</span></label>
            <input v-model="newAdminPass" type="password" class="input" autocomplete="new-password"
                   :placeholder="`至少 ${MIN_PASS} 位`" />
            <p class="mt-1 text-[11px] text-slate-400">用于登录群组后台</p>
          </div>
          <div>
            <label class="label">安全密码 <span class="text-red-500">*</span></label>
            <input v-model="newSecurityPass" type="password" class="input" autocomplete="new-password"
                   :placeholder="`至少 ${MIN_PASS} 位`" />
            <p class="mt-1 text-[11px] text-slate-400">仅用于重置管理密码，不能登录</p>
          </div>
          <div>
            <label class="label">确认安全密码 <span class="text-red-500">*</span></label>
            <input v-model="newSecurityPass2" type="password" class="input" autocomplete="new-password"
                   placeholder="再输一次" />
            <p v-if="passMismatch" class="mt-1 text-[11px] text-red-500">两次输入不一致</p>
          </div>
        </div>

        <!-- 校验提示：分开显示，便于定位是哪个约束没过 -->
        <div v-if="useOwnPasswords && (passTooShort || passSame)"
             class="mt-2 rounded-lg bg-amber-50 px-3 py-2 text-xs text-amber-800 dark:bg-amber-950/40 dark:text-amber-300">
          <p v-if="passTooShort">两个密码都至少 {{ MIN_PASS }} 位。</p>
          <p v-if="passSame">管理密码与安全密码不得相同（否则“安全密码仅用于恢复”就没有意义）。</p>
        </div>

        <div class="mt-3 grid gap-3 sm:grid-cols-2">
          <div>
            <label class="label">创建密钥（服务器要求时必填）</label>
            <input v-model="newKey" class="input" placeholder="留空 = 服务器未限制创建" />
          </div>
          <div>
            <label class="label">验证码 <span class="text-red-500">*</span></label>
            <div class="flex items-center gap-2">
              <code class="min-w-24 rounded-lg bg-slate-100 px-3 py-2 text-sm font-mono dark:bg-slate-800">
                {{ captcha?.question ?? (captchaBusy ? '加载中…' : '—') }}
              </code>
              <input v-model="newCaptchaAnswer" type="text" inputmode="numeric" class="input max-w-24" placeholder="答案" />
              <button type="button" class="btn-ghost !px-2 !py-1 !text-xs" :disabled="captchaBusy" @click="refreshCaptcha">
                换一题
              </button>
            </div>
          </div>
        </div>

        <div class="mt-3 flex gap-2">
          <button class="btn-primary" :disabled="!canCreate" @click="doCreate">
            {{ busy ? '创建中…' : '创建' }}
          </button>
          <button class="btn-ghost" @click="createOpen = false; resetCreateForm()">取消</button>
        </div>
      </div>

      <!-- 桌面表格 -->
      <div class="hidden overflow-x-auto md:block">
        <table class="tbl">
          <thead>
            <tr>
              <th>群组</th><th>备注</th><th>节点</th><th>文件</th><th>占用</th>
              <th>P2P ↑/↓</th><th>创建</th><th>状态</th><th class="text-right">操作</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="g in groups" :key="g.name">
              <td class="font-medium">{{ g.name }}</td>
              <td class="text-slate-500">{{ g.note || '-' }}</td>
              <td class="tabular-nums">{{ g.online }}/{{ g.nodes }}</td>
              <td class="tabular-nums">{{ g.files }}</td>
              <td class="tabular-nums">{{ fmtBytes(g.files_size) }}</td>
              <td class="tabular-nums text-xs">{{ fmtBytes(g.p2p_upload) }} / {{ fmtBytes(g.p2p_download) }}</td>
              <td class="text-xs text-slate-500">{{ fmtTime(g.created_at) }}</td>
              <td>
                <span class="badge" :class="g.disabled ? 'bg-slate-200 text-slate-600 dark:bg-slate-700 dark:text-slate-300'
                                                     : 'bg-emerald-100 text-emerald-700 dark:bg-emerald-900/50 dark:text-emerald-400'">
                  {{ g.disabled ? '已禁用' : '正常' }}
                </span>
              </td>
              <td>
                <div class="flex justify-end gap-1">
                  <button v-if="!g.disabled" class="btn-ghost !px-2 !py-1 !text-xs" @click="act(g, 'disable')">禁用</button>
                  <button v-else class="btn-ghost !px-2 !py-1 !text-xs" @click="act(g, 'enable')">启用</button>
                  <button class="btn-ghost !px-2 !py-1 !text-xs" @click="act(g, 'reset-password')">重置</button>
                  <button class="btn-danger !px-2 !py-1 !text-xs" @click="act(g, 'delete')">删除</button>
                </div>
              </td>
            </tr>
          </tbody>
        </table>
        <p v-if="!groups.length" class="py-10 text-center text-sm text-slate-400">暂无群组</p>
      </div>

      <!-- 移动端卡片列表 -->
      <div class="divide-y divide-slate-100 md:hidden dark:divide-slate-800">
        <div v-for="g in groups" :key="g.name" class="p-3">
          <div class="flex items-start justify-between gap-2">
            <div class="min-w-0">
              <div class="truncate font-medium">{{ g.name }}</div>
              <div class="truncate text-xs text-slate-500">{{ g.note || '无备注' }}</div>
            </div>
            <span class="badge shrink-0" :class="g.disabled ? 'bg-slate-200 text-slate-600 dark:bg-slate-700' : 'bg-emerald-100 text-emerald-700 dark:bg-emerald-900/50'">
              {{ g.disabled ? '禁用' : '正常' }}
            </span>
          </div>
          <div class="mt-2 grid grid-cols-3 gap-1 text-xs text-slate-500">
            <div>节点 {{ g.online }}/{{ g.nodes }}</div>
            <div>文件 {{ g.files }}</div>
            <div>{{ fmtBytes(g.files_size) }}</div>
          </div>
          <div class="mt-2 flex gap-1">
            <button v-if="!g.disabled" class="btn-ghost flex-1 !py-1 !text-xs" @click="act(g, 'disable')">禁用</button>
            <button v-else class="btn-ghost flex-1 !py-1 !text-xs" @click="act(g, 'enable')">启用</button>
            <button class="btn-ghost flex-1 !py-1 !text-xs" @click="act(g, 'reset-password')">重置</button>
            <button class="btn-danger flex-1 !py-1 !text-xs" @click="act(g, 'delete')">删除</button>
          </div>
        </div>
        <p v-if="!groups.length" class="py-10 text-center text-sm text-slate-400">暂无群组</p>
      </div>
    </div>
  </div>
</template>
