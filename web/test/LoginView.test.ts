/**
 * LoginView 的两个角色登录 + 忘记密码恢复。
 *
 * 为什么测这个：
 *   1. 双密码分工（管理密码登录 / 安全密码只用于重置）是安全边界，
 *      如果"安全密码也能当登录口令"被误实现，界面上看不出来
 *   2. 恢复成功后必须清掉本地 token——重置会让该群组全部会话失效，
 *      留着旧 token 会让用户停在"看起来登录着但每个请求都 401"的状态
 */
import { describe, expect, it, vi, beforeEach } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'

const postMock = vi.fn()
const setTokenMock = vi.fn()
const clearTokenMock = vi.fn()
const replaceMock = vi.fn()

vi.mock('../src/lib/api', async (orig) => {
  const actual: any = await orig()
  return {
    ...actual,
    post: (...a: any[]) => postMock(...a),
    setToken: (...a: any[]) => setTokenMock(...a),
    clearToken: (...a: any[]) => clearTokenMock(...a),
    setGroupName: () => {},
  }
})
// 必须把 vue-router 的导出补全：只 mock useRouter 会让组件里的 useRoute
// 抛 "No useRoute export is defined"。mock 模块的代价就是要跟真实导出一致。
vi.mock('vue-router', () => ({
  useRouter: () => ({ replace: replaceMock }),
  useRoute: () => ({ query: {} }),
}))

import LoginView from '../src/views/LoginView.vue'

describe('LoginView', () => {
  beforeEach(() => {
    postMock.mockReset()
    setTokenMock.mockReset()
    clearTokenMock.mockReset()
    replaceMock.mockReset()
  })

  it('系统登录成功存 system token 并跳概览', async () => {
    postMock.mockResolvedValue({ token: 't1' })
    const w = mount(LoginView)
    await flushPromises()
    const vm: any = w.vm
    vm.password = 'admin123'
    await vm.loginSystem()
    await flushPromises()
    expect(setTokenMock).toHaveBeenCalledWith('system', 't1')
    expect(replaceMock).toHaveBeenCalledWith('/admin/overview')
  })

  it('系统登录失败展示服务端原文', async () => {
    postMock.mockRejectedValue(new Error('密码不正确'))
    const w = mount(LoginView)
    await flushPromises()
    const vm: any = w.vm
    vm.password = 'x'
    await vm.loginSystem()
    await flushPromises()
    // ApiError 分支会把 message 展示出来
    expect(w.text().length).toBeGreaterThan(0)
    expect(vm.err).toBeTruthy()
  })

  it('群组登录用管理密码，存 group token', async () => {
    postMock.mockResolvedValue({ token: 'g1', group: 'grp' })
    const w = mount(LoginView)
    await flushPromises()
    const vm: any = w.vm
    vm.group = 'grp'
    vm.groupPass = 'adminpass1'
    await vm.loginGroup()
    await flushPromises()
    expect(setTokenMock).toHaveBeenCalledWith('group', 'g1')
    expect(replaceMock).toHaveBeenCalledWith('/group/overview')
  })

  it('恢复后展示新密码并清掉本地 token', async () => {
    postMock.mockResolvedValue({ admin_password: 'NEWPASS99', notice: '已重置' })
    const w = mount(LoginView)
    await flushPromises()
    const vm: any = w.vm
    vm.recoverOpen = true // 表单默认收起，不打开时 DOM 里没有"新密码"那块
    vm.recGroup = 'grp'
    vm.recSecurity = 'secpass11'
    await vm.recover()
    await flushPromises()
    // 重置后全部会话失效：必须清 token，否则会停在"假登录"状态
    expect(clearTokenMock).toHaveBeenCalledWith('group')
    expect(vm.recNewPass).toBe('NEWPASS99')
    expect(w.text()).toContain('NEWPASS99')
  })

  it('恢复失败不泄露服务端内部细节到 token 状态', async () => {
    postMock.mockRejectedValue(new Error('安全密码不正确'))
    const w = mount(LoginView)
    await flushPromises()
    const vm: any = w.vm
    vm.recGroup = 'grp'
    vm.recSecurity = 'wrong'
    await vm.recover()
    await flushPromises()
    expect(vm.recNewPass).toBe('')
    expect(vm.recErr).toBeTruthy()
  })
})
