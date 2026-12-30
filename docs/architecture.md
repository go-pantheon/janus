# janus 结构

`app/gate/` 是客户端网关。沿连接处理、消息路由和下游服务调用追踪请求。协议调整应同时核对客户端和服务端定义。

协议来源在 `api/`，生成代码在 `gen/`。本地工作区通过 `go.work` 引用 `deps/` 下的三个 Fabrica 模块。请在各自的源仓库维护共享代码。

会话身份、房间路由、分片配置与协议再生成见[网关路由](routing.md)。

## 启动配置错误分类与日志保护

`app/gate/cmd/server` 保留 `-drain-status`、`-drain` 与既有部署/准入逻辑，以 `-conf <目录>` 读取一次性配置快照（保留 `env -> file` 优先级），通过同步一次性 `snapshotConfig` 直接调用各 `Source.Load` 完成解码、深度合并、`${key:default}` 占位符解析与 `Scan`（绝不调用 `Watch`，不启动异步 watcher 协程，也不触发 Kratos 包级日志）。配置加载、解码、关闭、必需字段与部署/健康/密钥校验均在控制监听 `g.Listen()` 之前完成；首次使用 Redis 前一次性安装固定安全摘要 `redis.SetLogger`（不回显原始地址/DSN），Discovery 与注册 etcd 客户端统一使用 `zap.NewNop()`；全流程静默默认 `slog`、标准 `log` 与延迟切换 handler，直至 `Registration.Start` 在原 Redis 准入与真实 `registrar.Register` 成功后、主动取消启动上下文前排除取消/失败/退场竞态再安装 `xlog.Init` 并开启正常业务日志。启动失败及失败清理统一向 `stderr` 输出固定格式 `gate startup failed stage=<stage>` 并以非零退出，不包含配置原值、DSN、路径、原始错误、参数原文或 `profile`/`node` 标签（覆盖 `arguments`、`mode`、`config_load`、`config_scan`、`config_required`、`config_close`、`dependency_init`、`startup_panic`）。

## 发布故障期间的网关准入

启动前仍需 Redis 可用。运行中独立探测租约和发布依赖。仅发布探测失败或过期时，就绪检查返回 503，握手、新建或重建绑定及 HTTP、gRPC 入口暂停。原连接已有有效绑定的请求仍走正式路由、业务计数和排空。注册、Player 或 Room 的健康证据失效仍关闭普通业务。失权、排空和致命错误优先于任何新的健康结果。心跳规则不变。公开发布失败时不承诺消息送达。

## 网关注册

不设置 `PANTHEON_GATE_CLUSTER_ID` 时保留本地单地址、DEV、local、gate-a 到 gate-d 及原六端口的检查。自定义部署设置十进制正集群号和 `PANTHEON_POD_IP`。注册期望值从启动时的 label、server 和 etcd.endpoints 复制。实际六端点和元数据必须与之相符。健康端口可在 IPv4 上监听通配地址，发布时仍使用 Pod IP。

etcd 使用受信且地址稳定的同一集群。自定义部署要求启动时 1–16 个地址均能查询 Status，任何地址与预期集群不符均停止。运行期间不动态更换目标。连接、端点、租约、事务内外的归属检查继续生效。同一集群中节点名必须全局唯一。保留原 `/pantheon-local/slots/` 和 `/pantheon-local/pending/` 键，避免同一节点取得两个槽。正常退出后待清理记录仍交给原控制器，改配置不会清除它。

离线运行 `go run ./app/gate/cmd/registration ../roma/tools/roomdemo/gateway.example.json 192.0.2.8 42 etcd-a:2379 etcd-b:2379` 可验证静态注册参数。运行前应另行确认控制器与下游支持所选配置。

## 全服公开公告直推下行

默认不启用公开公告直推，独立 `PushService.Push` 返回 `Unimplemented`，HTTP `POST /push` 永久返回 501。启用时通过 `PANTHEON_GATE_BROADCAST_CALLERS` 配置逗号分隔的唯一规范直连 IPv4 清单（显式空值、空白、重复或非 IPv4 拒绝启动），仅放行匹配直连 TCP 对端 IPv4 的 gRPC 调用，不信任任何转发头。

- 下行封包号已在顶层 `api/api-client` 正式登记并定向生成（保留 `api/client` gitlink、`Packet` 及 `1..6` 模块不变）：`ModuleID_Announcement=7`、`AnnouncementSeq_PublicNotice=1`、`obj=0`、`data_version=0`，`data` 为 `1..1024` 字节合法 UTF-8 纯文本且不含控制字符。
- 调用方通过单值 gRPC metadata `x-pantheon-color`（`[a-z][a-z0-9-]{0,31}`）与 `x-pantheon-sid`（规范正 `int64`）指定广播范围；Lares 颁发票据 `ServerId=0`，SID 仅作公开公告选服范围。
- Janus 仅在 TCP 接入的 `afterConnect`/`afterDisconnect` 登记与按 Worker 引用注销会话，不改动 WS/KCP。单连接入队使用既有 `PushGuarded`，锁等待与队列入队共享有界期限，并与 `Connect` 换代串行，重查换代后绝不向旧连接入队，写前 `BeforeWrite` 再次核对会话有效；排空期间拒绝入队，不承诺实收、不补发。
- 正常执行完返回 gRPC `OK`，`PushResponse.pushed` 仅在 `queued>0 && failed==0` 时为 `true`，trailer 以单值非负整数返回 `x-pantheon-queued` 与 `x-pantheon-failed`；入队前显式拒绝以单值 `x-pantheon-rejected=1` 配 `PermissionDenied` 或 `InvalidArgument`。
- 独立包双网关演示入口为 `janus-room --downlink`（纯回环，调用同目录 `roma-broadcast`）。回退顺序：先停止上游直发，再关闭 Janus 接收白名单。

## 跨服公会独立域（Room 同宿）

默认不启用公会路由。双侧通过 `PANTHEON_GUILD=1` 显式启用（仅接受未设置、`0` 或 `1`，其他值包括空字符串拒绝启动）。未启用时 Janus 在解压前直接拒绝 `mod=8`，绝不回落至 Player 隧道。

- 协议已在顶层 `api/api-client` 正式登记并定向生成（保留 `api/client` gitlink、`Packet` 及 `1..6` 模块不变）：`ModuleID_Guild=8`，操作号 `GuildSeq_GuildCreate=101` 创建、`GuildSeq_GuildApply=102` 申请、`GuildSeq_GuildApprove=103` 批准、`GuildSeq_GuildDetail=104` 详情；固定正 `route_id` 为公会 ID，`Obj` 仅由 Janus 归一化为 `route_id`，`data_version=0`，禁止压缩与分片，要求已认证会话具备正 `UID` 与正 `SID`（跨服以同色不同正 `SID` 表示，不作权限凭据）。
- 请求 `Data` 首字节固定版本 `1`（`101`/`102`/`104` 严格 1 字节；`103` 后接 8 字节大端正 `int64` 申请人 UID，禁止客户端传入 actor）。回复 `Data` 首字节 `1`、第 2 字节业务码（`0` 成功、`1` 禁止、`2` 冲突、`3` 已满、`4` 不存在、`5` 不可用、`6` 无效），非 0 严格 2 字节；成功接 8 字节大端正 `int64` 版本、1 字节角色（`0` 访客/`1` 会长/`2` 成员/`3` 申请中）、1 字节成员数及 `16` 字节 `(UID, SID)` 大端正 `int64` 对（会长首位，最多 2 人）、1 字节申请数及相同格式申请对（最多 32 人；访客/申请人双空，成员不见申请）。回复禁止压缩与服务端推送。
- Janus 使用独立 `GuildTunnelType` 复用 Room gRPC `Tunnel` 流、`base.Link`、boot 选择/重定向、排空、写前 guard 与空闲回收，与同 ID Room 隧道和路由表完全隔离；握手及双向帧严格校验模组、命令、令牌与载荷，仅当 Roma 返回 `NotFound("guild missing")` 时对非创建请求本地回复 `code=4` 并清理失败绑定，不将未知系统错误伪装为不存在。
- 公会专库独立健康降级期间，仅当新建公会绑定（含创建 `101`）收到 Roma 返回的精确 `FailedPrecondition("guild dependency unavailable")` 时，Janus 不重试、不拆 Worker、不扩大到其他系统错误，驱逐该失败隧道并本地回复 `code=5`；已有绑定流由 Roma 在业务前与 actor 内复查并直接返回 `code=5`，同连接普通 Room 请求不受牵连，全局准入关闭、排空、失权与会话换代仍优先于本地拒绝，已发出命令后的流中断绝不改写为 `code=5`。
- 本地独立包演示入口为 `janus-room --guild setup|approve|restore --addr 127.0.0.1:<port> --boot <boot>`（成功末行输出 `GUILD_OK`，纯回环，`--help` 退出 0）、`janus-room --guild-health --addr 127.0.0.1:<port> --boot <boot>`（同连接验证降级 `code=5`、普通 Room 隔离与恢复，通过 `PROBE_DOWN`/`DEGRADED`/`PROBE_UP`/`RECOVERED` 同步，成功末行输出 `GUILD_GATE_OK`）以及 `janus-room --client-frames`（离线读取 `stdin` 的 `client-frames.json` 权威样例，复用正式公告与公会编解码严格校验正反例，成功时 `stdout` 仅输出前两条有效公告完整 `Packet` 小写 hex 及末行 `CLIENT_FRAMES_OK`）。回退顺序：先关闭 Janus `PANTHEON_GUILD` 并排空对账，再关闭 Roma 公会开关并保留数据库。
