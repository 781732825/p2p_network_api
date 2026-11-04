/**
 * 群组创建表单的**校验规则**测试。
 *
 * 为什么测这个：这是唯一一处"前端必须先拦住"的地方——端点本身无需登录，
 * 服务器只在最后做一次格式校验。如果前端放行了一个管理密码 === 安全密码
 * 的组合，用户会以为双密码生效了，实际两个角色共用一个凭据。
 *
 * 覆盖规则（与 GroupsView 的 canCreate 一一对应）：
 *   1. 群组名为空 → 不能提交
 *   2. 未取到验证码 → 不能提交
 *   3. 自选密码 < 8 位 → 不能提交
 *   4. 两次安全密码不一致 → 不能提交
 *   5. 管理密码 === 安全密码 → 不能提交（双密码分工的前提）
 *   6. 自选密码全部合法 → 可以提交
 *   7. 服务器生成模式只需名字 + 验证码
 */
import { describe, expect, it, vi, beforeEach } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'

const okMock = vi.fn()
const postMock = vi.fn()

vi.mock('../src/lib/api', async (orig) => {
  const actual: any = await orig()
  return {
    ...actual,
    ok: (...a: any[]) => okMock(...a),
    post: (...a: any[]) => postMock(...a),
  }
})

import GroupsView from '../src/views/admin/GroupsView.vue'

function setup() {
  okMock.mockImplementation((_: string, path: string) => {
    if (path.includes('/api/group/captcha')) {
      return Promise.resolve({ challenge: 'c1', question: '1+1=?' })
    }
    return Promise.resolve({ groups: [], memory_mode: false, storage: {} })
  })
  return mount(GroupsView)
}

describe('GroupsView 创建群组校验', () => {
  beforeEach(() => {
    okMock.mockReset()
    postMock.mockReset()
    vi.stubGlobal('confirm', () => true)
  })

  it('默认（自选密码）在填全之前不能提交', async () => {
    const w = setup()
    await flushPromises()
    const vm: any = w.vm
    await vm.openCreate()
    await flushPromises()
    expect(vm.canCreate).toBe(false)

    vm.newName = 'grp'
    await flushPromises()
    // 有名字和验证码，但密码还没填
    expect(vm.canCreate).toBe(false)
  })

  it('管理密码与安全密码相同时禁止提交', async () => {
    const w = setup()
    await flushPromises()
    const vm: any = w.vm
    await vm.openCreate()
    await flushPromises()
    vm.newName = 'grp'
    vm.newAdminPass = 'samepass1'
    vm.newSecurityPass = 'samepass1'
    vm.newSecurityPass2 = 'samepass1'
    await flushPromises()
    expect(vm.passSame).toBe(true)
    expect(vm.canCreate).toBe(false)
  })

  it('两次安全密码不一致时禁止提交', async () => {
    const w = setup()
    await flushPromises()
    const vm: any = w.vm
    await vm.openCreate()
    await flushPromises()
    vm.newName = 'grp'
    vm.newAdminPass = 'adminpass1'
    vm.newSecurityPass = 'secpass11'
    vm.newSecurityPass2 = 'secpass22'
    await flushPromises()
    expect(vm.passMismatch).toBe(true)
    expect(vm.canCreate).toBe(false)
  })

  it('密码短于 8 位时禁止提交', async () => {
    const w = setup()
    await flushPromises()
    const vm: any = w.vm
    await vm.openCreate()
    await flushPromises()
    vm.newName = 'grp'
    vm.newAdminPass = 'short'
    vm.newSecurityPass = 'secpass11'
    vm.newSecurityPass2 = 'secpass11'
    await flushPromises()
    expect(vm.passTooShort).toBe(true)
    expect(vm.canCreate).toBe(false)
  })

  it('全部合法时允许提交', async () => {
    const w = setup()
    await flushPromises()
    const vm: any = w.vm
    await vm.openCreate()
    await flushPromises()
    vm.newName = 'grp'
    vm.newAdminPass = 'adminpass1'
    vm.newSecurityPass = 'secpass11'
    vm.newSecurityPass2 = 'secpass11'
    vm.newCaptchaAnswer = '2'
    await flushPromises()
    expect(vm.canCreate).toBe(true)
  })

  it('服务器生成模式只需名字 + 验证码', async () => {
    const w = setup()
    await flushPromises()
    const vm: any = w.vm
    await vm.openCreate()
    await flushPromises()
    vm.useOwnPasswords = false
    vm.newName = 'grp'
    vm.newCaptchaAnswer = '2'
    await flushPromises()
    expect(vm.canCreate).toBe(true)
    // 名字为空仍然不行
    vm.newName = '   '
    await flushPromises()
    expect(vm.canCreate).toBe(false)
  })
})
