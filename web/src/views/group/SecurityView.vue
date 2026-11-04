<script setup lang="ts">
import { ref } from 'vue'
import { useRouter } from 'vue-router'
import { post, getGroupName, clearToken, type GroupOverview, ok, ApiError } from '../../lib/api'

const router = useRouter()
const groupName = getGroupName()

// 重置管理密码（会吊销包含自己在内的全部会话）
const resetBusy = ref(false)
const newAdmin = ref('')
const resetErr = ref('')

// 修改安全密码
const oldSec = ref('')
const newSec = ref('')
const secBusy = ref(false)
const secMsg = ref('')
const secErr = ref('')

const info = ref<GroupOverview | null>(null)
const infoErr = ref('')
// 加载失败必须显示：此前是 `.catch(() => {})`，页面照常渲染、字段全空，
// 群组管理员会以为"这个群组没有数据"，而不是"请求失败了"。
ok<GroupOverview>('group', '/api/group/overview')
  .then((v) => (info.value = v))
  .catch((e) => (infoErr.value = e?.message ?? '群组信息加载失败'))

async function resetAdmin() {
  if (!confirm('重置管理密码会立即使该群组所有已登录会话失效（包括你自己）。继续？')) return
  resetErr.value = ''
  resetBusy.value = true
  try {
    const j = await post<{ admin_password: string }>('group', '/api/group/password')
    newAdmin.value = j.admin_password
    // 会话已失效：清凭据并回登录页由用户用新密码重登
    clearToken('group')
  } catch (e) {
    resetErr.value = e instanceof ApiError ? e.message : '重置失败'
  } finally {
    resetBusy.value = false
  }
}

async function changeSecurity() {
  secErr.value = ''
  secMsg.value = ''
  secBusy.value = true
  try {
    await post('group', '/api/group/security', {
      old_security_password: oldSec.value,
      new_security_password: newSec.value,
    })
    secMsg.value = '安全密码已更新。它只用于重置管理密码，不能用于登录。'
    oldSec.value = newSec.value = ''
  } catch (e) {
    secErr.value = e instanceof ApiError ? e.message : '修改失败'
  } finally {
    secBusy.value = false
  }
}

function copy(v: string) {
  navigator.clipboard?.writeText(v)
}

function goLogin() {
  clearToken('group')
  router.replace('/login')
}
</script>

<template>
  <div class="max-w-2xl space-y-4">
    <div class="card card-pad">
      <h3 class="text-sm font-semibold">群组信息</h3>
      <dl class="mt-3 space-y-2 text-sm">
        <div class="flex gap-2">
          <dt class="w-24 shrink-0 text-slate-500">群组名</dt>
          <dd class="font-mono">{{ groupName }}</dd>
        </div>
        <div v-if="info?.note" class="flex gap-2">
          <dt class="w-24 shrink-0 text-slate-500">备注</dt>
          <dd>{{ info.note }}</dd>
        </div>
        <div v-if="info" class="flex gap-2">
          <dt class="w-24 shrink-0 text-slate-500">节点/在线</dt>
          <dd>{{ info.nodes }} / {{ info.online }}</dd>
        </div>
        <div v-if="info" class="flex gap-2">
          <dt class="w-24 shrink-0 text-slate-500">共享文件</dt>
          <dd>{{ info.files }}</dd>
        </div>
      </dl>
      <p v-if="infoErr" class="mt-3 rounded-lg bg-red-50 px-3 py-2 text-sm text-red-600 dark:bg-red-950/40 dark:text-red-400">
        {{ infoErr }}（下面的操作仍可用，但群组统计信息不可信）
      </p>
    </div>

    <!-- 修改安全密码 -->
    <div class="card card-pad">
      <h3 class="text-sm font-semibold">修改安全密码</h3>
      <p class="mt-1 text-xs text-slate-500">
        安全密码只在「忘记管理密码」时使用，不能登录后台。修改它不会踢掉当前登录。
      </p>
      <form class="mt-3 space-y-3" @submit.prevent="changeSecurity">
        <div>
          <label class="label">当前安全密码</label>
          <input v-model="oldSec" type="password" class="input" autocomplete="current-password" />
        </div>
        <div>
          <label class="label">新安全密码（至少 8 位）</label>
          <input v-model="newSec" type="password" class="input" autocomplete="new-password" />
        </div>
        <button class="btn-primary" :disabled="secBusy || !oldSec || newSec.length < 8">保存</button>
      </form>
      <p v-if="secMsg" class="mt-2 rounded-lg bg-emerald-50 px-3 py-2 text-sm text-emerald-700 dark:bg-emerald-950/40 dark:text-emerald-400">
        {{ secMsg }}
      </p>
      <p v-if="secErr" class="mt-2 rounded-lg bg-red-50 px-3 py-2 text-sm text-red-600 dark:bg-red-950/40 dark:text-red-400">
        {{ secErr }}
      </p>
    </div>

    <!-- 重置管理密码 -->
    <div class="card card-pad border-amber-300 dark:border-amber-800">
      <h3 class="text-sm font-semibold text-amber-700 dark:text-amber-400">重置管理密码</h3>
      <p class="mt-1 text-xs text-slate-500">
        生成新的管理密码，并<strong>立即吊销该群组全部已登录会话</strong>（包括当前这个）。
      </p>

      <div v-if="newAdmin" class="mt-3 space-y-2">
        <div class="rounded-lg bg-amber-50 px-3 py-2 text-xs text-amber-800 dark:bg-amber-950/40 dark:text-amber-300">
          新管理密码只显示这一次，请立即保存：
        </div>
        <div class="flex items-center gap-2 rounded-lg border border-amber-300 px-3 py-2 dark:border-amber-800">
          <code class="min-w-0 flex-1 truncate font-mono text-sm">{{ newAdmin }}</code>
          <button class="btn-ghost !py-1 !text-xs" @click="copy(newAdmin)">复制</button>
        </div>
        <button class="btn-primary" @click="goLogin">用新密码重新登录</button>
      </div>

      <button v-else class="btn-danger mt-3" :disabled="resetBusy" @click="resetAdmin">
        重置管理密码
      </button>

      <p v-if="resetErr" class="mt-2 rounded-lg bg-red-50 px-3 py-2 text-sm text-red-600 dark:bg-red-950/40 dark:text-red-400">
        {{ resetErr }}
      </p>
    </div>

    <p class="text-xs text-slate-400">
      若两个密码都丢失，只能由服务器系统管理员强制重置（`/api/admin/group/reset-password`）。
    </p>
  </div>
</template>
