# janus 结构

`app/gate/` 是客户端网关。沿连接处理、消息路由和下游服务调用追踪请求。协议调整应同时核对客户端和服务端定义。

协议来源在 `api/`，生成代码在 `gen/`。本地工作区通过 `go.work` 引用 `deps/` 下的三个 Fabrica 模块。请在各自的源仓库维护共享代码。

会话身份、房间路由、分片配置与协议再生成见[网关路由](routing.md)。

## 发布故障期间的网关准入

启动前仍需 Redis 可用。运行中独立探测租约和发布依赖。仅发布探测失败或过期时，就绪检查返回 503，握手、新建或重建绑定及 HTTP、gRPC 入口暂停。原连接已有有效绑定的请求仍走正式路由、业务计数和排空。注册、Player 或 Room 的健康证据失效仍关闭普通业务。失权、排空和致命错误优先于任何新的健康结果。心跳规则不变。公开发布失败时不承诺消息送达。

## 网关注册

不设置 `PANTHEON_GATE_CLUSTER_ID` 时保留本地单地址、DEV、local、gate-a 到 gate-d 及原六端口的检查。自定义部署设置十进制正集群号和 `PANTHEON_POD_IP`。注册期望值从启动时的 label、server 和 etcd.endpoints 复制。实际六端点和元数据必须与之相符。健康端口可在 IPv4 上监听通配地址，发布时仍使用 Pod IP。

etcd 使用受信且地址稳定的同一集群。自定义部署要求启动时 1–16 个地址均能查询 Status，任何地址与预期集群不符均停止。运行期间不动态更换目标。连接、端点、租约、事务内外的归属检查继续生效。同一集群中节点名必须全局唯一。保留原 `/pantheon-local/slots/` 和 `/pantheon-local/pending/` 键，避免同一节点取得两个槽。正常退出后待清理记录仍交给原控制器，改配置不会清除它。

离线运行 `go run ./app/gate/cmd/registration ../roma/tools/roomdemo/gateway.example.json 192.0.2.8 42 etcd-a:2379 etcd-b:2379` 可验证静态注册参数。运行前应另行确认控制器与下游支持所选配置。

## 全服公开公告直推下行

默认不启用公开公告直推，独立 `PushService.Push` 返回 `Unimplemented`，HTTP `POST /push` 永久返回 501。启用时通过 `PANTHEON_GATE_BROADCAST_CALLERS` 配置逗号分隔的唯一规范直连 IPv4 清单（显式空值、空白、重复或非 IPv4 拒绝启动），仅放行匹配直连 TCP 对端 IPv4 的 gRPC 调用，不信任任何转发头。

- 下行封包号在文档中冻结，不修改 proto：`mod=7`、`seq=1`、`obj=0`、`data_version=0`，`data` 为 `1..1024` 字节合法 UTF-8 纯文本且不含控制字符。
- 调用方通过单值 gRPC metadata `x-pantheon-color`（`[a-z][a-z0-9-]{0,31}`）与 `x-pantheon-sid`（规范正 `int64`）指定广播范围；Lares 颁发票据 `ServerId=0`，SID 仅作公开公告选服范围。
- Janus 仅在 TCP 接入的 `afterConnect`/`afterDisconnect` 登记与按 Worker 引用注销会话，不改动 WS/KCP。单连接入队使用既有 `PushGuarded`，锁等待与队列入队共享有界期限，并与 `Connect` 换代串行，重查换代后绝不向旧连接入队，写前 `BeforeWrite` 再次核对会话有效；排空期间拒绝入队，不承诺实收、不补发。
- 正常执行完返回 gRPC `OK`，`PushResponse.pushed` 仅在 `queued>0 && failed==0` 时为 `true`，trailer 以单值非负整数返回 `x-pantheon-queued` 与 `x-pantheon-failed`；入队前显式拒绝以单值 `x-pantheon-rejected=1` 配 `PermissionDenied` 或 `InvalidArgument`。
- 独立包双网关演示入口为 `janus-room --downlink`（纯回环，调用同目录 `roma-broadcast`）。回退顺序：先停止上游直发，再关闭 Janus 接收白名单。
