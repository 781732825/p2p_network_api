/**
 * ConfigView 的行为测试（不是渲染快照）。
 *
 * 为什么这个视图值得测：它承内「保存后到底生不生效」这个**此前会主动误导
 * 操作者**的语义。服务端现在返回 apply{applied,need_restart}，前端必须：
 *   1. 有需重启项时明确说出是哪几项
 *   2. 没有需重启项时不要画蛇添足说"需重启"
 *
 * 这两条错了的表现是"页面显示成功但实际没说清"，用户看不出问题。
 */
import { describe, expect, it, vi, beforeEach } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'

const postMock = vi.fn()
const okMock = vi.fn()

vi.mock('../src/lib/api', () => ({
  post: (...a: any[]) => postMock(...a),
  ok: (...a: any[]) => okMock(...a),
}))

import ConfigView from '../src/views/admin/ConfigView.vue'

const baseCfg = {
  port: 9000,
  web_port: 9100,
  min_api_version: 0,
  swarm_group_keys: ['g1'],
  trusted_proxies: ['127.0.0.1'],
  admin_password: '',
}

describe('ConfigView', () => {
  beforeEach(() => {
    postMock.mockReset()
    okMock.mockReset()
    okMock.mockResolvedValue({ ...baseCfg })
    vi.stubGlobal('confirm', () => true)
  })

  it('全部立即生效时说"全部字段立即生效"，不说需要重启', async () => {
    postMock.mockResolvedValue({ ok: true, apply: { applied: ['min_api_version'], need_restart: [] } })
    const w = mount(ConfigView)
    await flushPromises()
    await (w.vm as any).save?.()
    await flushPromises()

    const text = w.text()
    expect(text).toContain('全部字段立即生效')
    expect(text).not.toContain('需重启后生效')
  })

  it('有需重启项时列出具体字段名', async () => {
    postMock.mockResolvedValue({
      ok: true,
      apply: { applied: ['min_api_version'], need_restart: ['port', 'web_port'] },
    })
    const w = mount(ConfigView)
    await flushPromises()
    await (w.vm as any).save?.()
    await flushPromises()

    const text = w.text()
    expect(text).toContain('2 项需重启后生效')
    expect(text).toContain('port')
    expect(text).toContain('web_port')
  })

  it('保存失败时展示错误原文，不静默', async () => {
    postMock.mockRejectedValue(new Error('boom-500'))
    const w = mount(ConfigView)
    await flushPromises()
    await (w.vm as any).save?.()
    await flushPromises()
    expect(w.text()).toContain('boom-500')
  })

  it('cancel 确认框后不发请求', async () => {
    vi.stubGlobal('confirm', () => false)
    const w = mount(ConfigView)
    await flushPromises()
    await (w.vm as any).save?.()
    await flushPromises()
    expect(postMock).not.toHaveBeenCalled()
  })
})
