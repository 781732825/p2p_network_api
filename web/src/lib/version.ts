/**
 * 协议版本（前端侧声明）。
 *
 * **必须与 pkg/wire/wire.go 的 ProtocolVersion 保持一致**——
 * 该常量是 Go 侧唯一真源，这里是它在浏览器里的副本
 * （前端不是 Go 程序，无法直接引用）。
 *
 * scripts/check-docs.py 会静态断言两处一致：改了 Go 侧忘了改这里会失败。
 *
 * 为什么只发版本不校验版本：管理台与服务器同包发布，proto 天然一致；
 * 真正的门槛在服务器端（信令注册 / P2P 握手 / swarm 写端点）。
 * 前端发这个头是为了让服务器能说明"谁是旧版本"，
 * 而不是为了让前端自己拦截自己。
 */
export const PROTOCOL_VERSION = 1
