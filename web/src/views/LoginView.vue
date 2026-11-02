<script setup lang="ts">
import { ref, computed } from 'vue'
import { useRouter, useRoute } from 'vue-router'
import { post, setToken, setGroupName, clearToken, ApiError } from '../lib/api'

const router = useRouter()
const route = useRoute()
const tab = ref<'system' | 'group'>(route.query.need === 'group' ? 'group' : 'system')
const busy = ref(false)
const err = ref('')
// 会话过期回落时给出明确提示，而不是让用户凭直觉重登
const expired = computed(() => route.query.expired === '1')

// 系统管理员
const password = ref('')

// 群组管理员
const group = ref('')
const groupPass = ref('')

// 忘记管理密码：用安全密码重置
const recoverOpen = ref(false)
const recGroup = ref('')
const recSecurity = ref('')
const recBusy = ref(false)
const recErr = ref('')
const recNewPass = ref('')
const recNotice = ref('')
function copyText(v: string) {
  navigator.clipboard?.writeText(v)
}

async function recover() {
  recErr.value = ''
  recBusy.value = true
  try {
    const j = await post<{ admin_password: string; notice: string }>('group', '/api/group/recover', {
      group: recGroup.value.trim(),
      security_password: recSecurity.value,
    })
    recNewPass.value = j.admin_password
    recNotice.value = j.notice
    recSecurity.value = ''
    // 重置后该群组全部会话已失效，回到登录态是唯一正确选择
    clearToken('group')
  } catch (e) {
    recErr.value = e instanceof ApiError ? e.message : '网络错误'
  } finally {
    recBusy.value = false
  }
}

async function loginSystem() {
  err.value = ''
  busy.value = true
  try {
    const j = await post<{ token: string }>('system', '/api/login', { password: password.value })
    setToken('system', j.token)
    router.replace('/admin/overview')
  } catch (e) {
    err.value = e instanceof ApiError ? e.message : '网络错误'
  } finally {
    busy.value = false
  }
}

async function loginGroup() {
  err.value = ''
  busy.value = true
  try {
    const j = await post<{ token: string; group: string }>('group', '/api/group/login', {
      group: group.value.trim(),
      password: groupPass.value,
    })
    setToken('group', j.token)
    setGroupName(j.group)
    router.replace('/group/overview')
  } catch (e) {
    err.value = e instanceof ApiError ? e.message : '网络错误'
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <div class="flex min-h-full items-center justify-center px-4 py-10">
    <div class="w-full max-w-sm">
      <div class="mb-6 text-center">
        <div class="text-2xl font-bold text-brand-600 dark:text-brand-400">P2P 管理台</div>
        <div class="mt-1 text-sm text-slate-500">选择身份登录</div>
        <div v-if="expired" class="mt-3 rounded-lg bg-amber-50 px-3 py-2 text-xs text-amber-800 dark:bg-amber-950/40 dark:text-amber-300">
          会话已失效（过期、密码被重置或服务器重启），请重新登录。
        </div>
      </div>

      <div class="card card-pad">
        <div class="mb-4 grid grid-cols-2 gap-1 rounded-lg bg-slate-100 p-1 dark:bg-slate-800">
          <button
            class="rounded-md py-1.5 text-sm font-medium transition"
            :class="tab === 'system' ? 'bg-white shadow-sm dark:bg-slate-700' : 'text-slate-500'"
            @click="tab = 'system'; err = ''"
          >
            系统管理员
          </button>
          <button
            class="rounded-md py-1.5 text-sm font-medium transition"
            :class="tab === 'group' ? 'bg-white shadow-sm dark:bg-slate-700' : 'text-slate-500'"
            @click="tab = 'group'; err = ''"
          >
            群组管理员
          </button>
        </div>

        <form v-if="tab === 'system'" class="space-y-3" @submit.prevent="loginSystem">
          <div>
            <label class="label">管理密码</label>
            <input v-model="password" type="password" class="input" autocomplete="current-password" />
          </div>
          <button class="btn-primary w-full" :disabled="busy || !password">登录</button>
        </form>

        <form v-else class="space-y-3" @submit.prevent="loginGroup">
          <div>
            <label class="label">群组名</label>
            <input v-model="group" class="input" autocomplete="username" />
          </div>
          <div>
            <label class="label">管理密码</label>
            <input v-model="groupPass" type="password" class="input" autocomplete="current-password" />
          </div>
          <button class="btn-primary w-full" :disabled="busy || !group || !groupPass">登录</button>
          <p class="text-xs text-slate-400">
            安全密码不能登录，它只用于重置管理密码。
          </p>
          <button type="button" class="w-full text-xs text-brand-600 hover:underline dark:text-brand-400" @click="recoverOpen = !recoverOpen; recGroup = group; recErr = ''; recNewPass = ''">
            {{ recoverOpen ? '收起' : '忘记管理密码？' }}
          </button>
        </form>

        <!-- 忘记管理密码：用安全密码重置（无需登录，成功后该群组全部会话失效） -->
        <form v-if="recoverOpen" class="mt-3 space-y-3 rounded-lg bg-slate-50 p-3 dark:bg-slate-800/60" @submit.prevent="recover">
          <p class="text-xs text-slate-500">
            用<strong>安全密码</strong>重置管理密码。重置后该群组所有已登录会话（包括其他设备）立即失效。
          </p>
          <div>
            <label class="label">群组名</label>
            <input v-model="recGroup" class="input" autocomplete="username" />
          </div>
          <div>
            <label class="label">安全密码</label>
            <input v-model="recSecurity" type="password" class="input" autocomplete="off" />
          </div>
          <button class="btn-primary w-full" :disabled="recBusy || !recGroup.trim() || !recSecurity">
            {{ recBusy ? '重置中…' : '重置管理密码' }}
          </button>

          <div v-if="recNewPass" class="space-y-2 rounded-lg border border-amber-300 bg-amber-50 p-2 dark:border-amber-800 dark:bg-amber-950/40">
            <p class="text-xs font-medium text-amber-800 dark:text-amber-300">新管理密码（只显示这一次，请立即保存）</p>
            <div class="flex items-center gap-2">
              <code class="min-w-0 flex-1 truncate font-mono text-sm">{{ recNewPass }}</code>
              <button type="button" class="btn-ghost !py-1 !text-xs" @click="copyText(recNewPass)">复制</button>
            </div>
            <p class="text-[11px] text-amber-700 dark:text-amber-400">{{ recNotice }}</p>
            <button type="button" class="btn-primary w-full !py-1.5 !text-xs" @click="group = recGroup; groupPass = recNewPass; recoverOpen = false; recNewPass = ''">
              用它登录
            </button>
          </div>
          <p v-if="recErr" class="rounded-lg bg-red-50 px-2 py-1.5 text-xs text-red-600 dark:bg-red-950/40 dark:text-red-400">
            {{ recErr }}
          </p>
        </form>

        <p v-if="err" class="mt-3 rounded-lg bg-red-50 px-3 py-2 text-sm text-red-600 dark:bg-red-950/40 dark:text-red-400">
          {{ err }}
        </p>
      </div>

      <p class="mt-4 text-center text-xs text-slate-400">
        群组由作者创建，创建时会一次性返回管理密码与安全密码。
      </p>
    </div>
  </div>
</template>
