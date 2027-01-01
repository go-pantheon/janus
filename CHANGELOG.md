# janus CHANGELOG

本文件归档历史迭代变更记录、演示入口子命令与回退基线。
现行系统结构与契约见 [docs/architecture.md](docs/architecture.md)，关键跨服务决策见 [docs/adr/](docs/adr/)。

## R89.2–R89.3（2027-01-01）

- 公会 v2 带写权下行接收：`app/gate/internal/intra/net/tunnels/base/link.go` 新增 `acceptGuildPush` 仅放行匹配 `b.matches(out)` 写权围栏与单调 `pushIndex` 的 `GuildV2SeqPostMessage` 非分片下行帧（`DataVersion==0`，载荷 `1..4 MiB`），不误扣 `outstanding`。
- 解压复用收敛：同步 `deps/fabrica-util` 至 `ec74a16`，`app/gate/internal/intra/net/service/handler.go` 的 `boundedDecompress` 直接委托 `compress.DecompressLimit`。

## R88（2026-12-31）

- 网关热路径并发验证与基准测试：新增 `app/gate/internal/intra/net/service/hotpath_bench_test.go`（`TestPrincipalLocksConcurrentHotPath` 校验互斥与零槽位泄漏，`BenchmarkPrincipalLocksDisjoint` / `BenchmarkPrincipalLocksContended` / `BenchmarkServiceHandleHeartbeat`）。

## R80.5（2026-12-31）

- 公会 v2 协议透传：推进 `api/client` 至 `9fe4081` 并同步 `gen/api/client`（新增 Mod 8 `seq=201..213` 与 `guild_service.proto`，保持 `data_version=0`）；Janus 对 v2 仅验帧头与 `4 MiB` 长度上限，不深度解析业务载荷；`rejectGuild` 对 v2 输出 Protobuf `SCGuildReply`。
- 滚动开关：新增 `PANTHEON_GUILD_V2`（未设/`1` 启用、`0` 仅放行 v1、其他值拒绝），v1（`101..104`）校验与行为零回归。

## R76.5（2026-12-31）

- 安全加固：`decodePacket` 替换为 `boundedDecompress(4 MiB)`；gRPC 窗口/流收紧至 `1 MiB / 1024` 并前移 `PushService.CheckCaller` 到中间件链（保留 `x-pantheon-rejected=1` trailer）。
- 配置收敛：新增 `internal/pkg/sidcfg` 统一 `PANTHEON_SID`/`PANTHEON_MULTI_SID` 解析；`Service` 新增 `ServiceOptions`/`NewService` 统一入口；移除 `room/client.go` 的 `PANTHEON_SHARDS` 原值回显。
- 依赖与文档：收敛 `deps/fabrica-net` 与 `api/{client,server}`，拆分 `docs/architecture.md`。

## 历史架构变更归档（R30–R76）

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
- 调用方通过单值 gRPC metadata `x-pantheon-color`（`[a-z][a-z0-9-]{0,31}`）与 `x-pantheon-sid`（规范正 `int64`）指定广播范围；会话 SID 由网关启动授权域及票据校验固定。
- Janus 在 TCP、WS、KCP 接入路径统一使用 `afterBroadcastConnect`/`afterBroadcastDisconnect`（先发布网关目录、再登记广播会话，任一阶段失败不得残留，断线按 Worker 引用精确注销），三传输共用同一 `Service` 与会话表（保留原有授权域、WS Origin 白名单、换代 guard 与 R71 有界并发池，不改客户端封包协议）。单连接入队使用既有 `PushGuarded`，锁等待与队列入队共享有界期限，并与 `Connect` 换代串行，重查换代后绝不向旧连接入队，写前 `BeforeWrite` 再次核对会话有效；排空期间拒绝入队，不承诺实收、不补发。
- 正常执行完返回 gRPC `OK`，`PushResponse.pushed` 仅在 `queued>0 && failed==0` 时为 `true`，trailer 以单值非负整数返回 `x-pantheon-queued` 与 `x-pantheon-failed`；入队前显式拒绝以单值 `x-pantheon-rejected=1` 配 `PermissionDenied` 或 `InvalidArgument`。
- 独立包双网关演示入口为 `janus-room --downlink`（纯回环，调用同目录 `roma-broadcast`，所有演示网关均使用 `zone=1`；TCP/WS 端口绑定仅遇 `EADDRINUSE` 在清理成功后重试、含首次最多尝试 3 次，KCP 构造即绑定 `:0` 取实际地址；在 gw1 同 `Service` 下以不同 UID 验证 TCP/WS/KCP 三传输直推、WS 真实断线注销与同协议重连，同时保留 gw2 原 TCP + 16 满队及错色/错服 SID 网关全程零收，顺序输出 `DOWNLINK_SLOW_OK`、`DOWNLINK_TRANSPORT_OK` 与末行 `DOWNLINK_OK`）；跨协议同 UID 换代及非法 Origin、端口争用等反例由源码测试覆盖。回退顺序：先停止上游直发，再关闭 Janus 接收白名单。

## 网关区服授权域（PANTHEON_SID）

网关在启动时通过 `PANTHEON_SID` 与 `label.color`、`label.zone` 固定实例级授权域，运行期间不可变：

- `PANTHEON_SID` 未设置时默认区服为 `1`（非显式兼容模式）；显式设置（含显式 `"1"`）必须为无符号、无空白、无前导零的正十进制 `int64`，非法值在启动 `config_required` 阶段拒绝且不回显原文。
- `label.color` 须符合 `[a-z][a-z0-9-]{0,31}`（模板与本地默认 `local`），`label.zone` 须在 `0..2147483647` 内（保留既有省略 `zone` 默认 `0` 的兼容，模板与正式配置使用 `zone: 1`）。
- 握手认证 `Service.Auth` 在进入准入计数和 `Routes.Authenticated` 之前完成完整校验：票据须成功解密且未过期（`Timeout > 0`），`AccountId > 0`，`Status == ONLINE_STATUS_GATE`，`Color == label.color`，`Location == int32(label.zone)`；正票 `ServerId` 须等于本服 SID 且客户端 `CSHandshake.ServerId` 须为 `0` 或与票一致；旧零票（`ServerId == 0`）仅在 `PANTHEON_SID` 未设置且 `CSHandshake.ServerId` 为 `0` 或 `1` 时放行并映射会话 `SID = 1`，显式 `PANTHEON_SID=1` 或非 `1` 服均拒绝旧零票。校验失败直接返回错误，不登记认证状态、不推进换代计数、不影响同账号既有正常连接。
- 正式服务通过 `service.NewWiredGatewayService` 经 Wire 注入实例域与跨服只读客户端；测试与演示入口可通过统一显式严格接口 `service.NewGatewayServiceForDomain(logger, label, gateRT, playerClient, roomClient, gate, sid, color, zone)`（及扩展跨服只读配置的 `NewGatewayServiceForDomainWithCrossProfile`）注入正 `sid`、合法 `color` 与正 `zone`（显式严格域，拒绝旧零票）；原有 6 参 `NewGatewayServiceFromEnv` 保留为委托 `NewWiredGatewayService`（不含跨服只读客户端）的兼容包装，6 参 `NewGatewayService` 与 5 参 `NewTCPService` 保留兼容包装并在域配置非法时 fail-closed。

## 跨服公会独立域（Room 同宿）

默认不启用公会路由。双侧通过 `PANTHEON_GUILD=1` 显式启用（仅接受未设置、`0` 或 `1`，其他值包括空字符串拒绝启动）。未启用时 Janus 在解压前直接拒绝 `mod=8`，绝不回落至 Player 隧道。

- 协议已在顶层 `api/api-client` 正式登记并定向生成（保留 `api/client` gitlink、`Packet` 及 `1..6` 模块不变）：`ModuleID_Guild=8`，操作号 `GuildSeq_GuildCreate=101` 创建、`GuildSeq_GuildApply=102` 申请、`GuildSeq_GuildApprove=103` 批准、`GuildSeq_GuildDetail=104` 详情；固定正 `route_id` 为公会 ID，`Obj` 仅由 Janus 归一化为 `route_id`，`data_version=0`，禁止压缩与分片，要求已认证会话具备正 `UID` 与正 `SID`（跨服以同色不同正 `SID` 表示，不作权限凭据）。
- 请求 `Data` 首字节固定版本 `1`（`101`/`102`/`104` 严格 1 字节；`103` 后接 8 字节大端正 `int64` 申请人 UID，禁止客户端传入 actor）。回复 `Data` 首字节 `1`、第 2 字节业务码（`0` 成功、`1` 禁止、`2` 冲突、`3` 已满、`4` 不存在、`5` 不可用、`6` 无效），非 0 严格 2 字节；成功接 8 字节大端正 `int64` 版本、1 字节角色（`0` 访客/`1` 会长/`2` 成员/`3` 申请中）、1 字节成员数及 `16` 字节 `(UID, SID)` 大端正 `int64` 对（会长首位，最多 2 人）、1 字节申请数及相同格式申请对（最多 32 人；访客/申请人双空，成员不见申请）。回复禁止压缩与服务端推送。
- Janus 使用独立 `GuildTunnelType` 复用 Room gRPC `Tunnel` 流、`base.Link`、boot 选择/重定向、排空、写前 guard 与空闲回收，与同 ID Room 隧道和路由表完全隔离；握手及双向帧严格校验模组、命令、令牌与载荷，仅当 Roma 返回 `NotFound("guild missing")` 时对非创建请求本地回复 `code=4` 并清理失败绑定，不将未知系统错误伪装为不存在。
- 公会专库独立健康降级期间，仅当新建公会绑定（含创建 `101`）收到 Roma 返回的精确 `FailedPrecondition("guild dependency unavailable")` 时，Janus 不重试、不拆 Worker、不扩大到其他系统错误，驱逐该失败隧道并本地回复 `code=5`；已有绑定流由 Roma 在业务前与 actor 内复查并直接返回 `code=5`，同连接普通 Room 请求不受牵连，全局准入关闭、排空、失权与会话换代仍优先于本地拒绝，已发出命令后的流中断绝不改写为 `code=5`。
- 本地独立包演示入口为 `janus-room --guild setup|approve|restore --addr 127.0.0.1:<port> --boot <boot>`（成功末行输出 `GUILD_OK`，纯回环，`--help` 退出 0）、`janus-room --guild-health --addr 127.0.0.1:<port> --boot <boot>`（同连接验证降级 `code=5`、普通 Room 隔离与恢复，通过 `PROBE_DOWN`/`DEGRADED`/`PROBE_UP`/`RECOVERED` 同步，成功末行输出 `GUILD_GATE_OK`）以及 `janus-room --client-frames`（离线读取 `stdin` 的 `client-frames.json` 权威样例，复用正式公告与公会编解码严格校验正反例，成功时 `stdout` 仅输出前两条有效公告完整 `Packet` 小写 hex 及末行 `CLIENT_FRAMES_OK`）。回退顺序：先关闭 Janus `PANTHEON_GUILD` 并排空对账，再关闭 Roma 公会开关并保留数据库。

## 多服目录域、按服探测与广播分服边界（R74）

仅在显式设置 `PANTHEON_MULTI_SID=1` 时启用多服目录与分服隔离；未设置 `PANTHEON_MULTI_SID` 时（包括单服显式设置 `PANTHEON_SID=7`）完全保留既有单服目录键与单服语义。本节范围仅覆盖 R74，不包含 R75–R76。

- **目录域隔离**：仅在显式 `PANTHEON_MULTI_SID=1` 下，Janus、目录模块与 Broadcaster 使用按服目录域 `janus.gate.interface.sid.<N>`（统一覆盖 `Set`、`RenewSelf`、`Get`、`BatchGet`、路由缓存与客户端目录）；单服模式（含显式 `PANTHEON_SID=7`）保持原目录键 `janus.gate.interface` 不变。
- **SID 注册元数据与发现兼容**：
  - `validInstance` 精确校验公共 6 键（`svc`、`ver`、`profile`、`color`、`node`、`pantheon.boot`）：`Player` 增加规范正 `int64` 的 `pantheon.sid`（共 7 键）；`Room` 增加 `pantheon.sid` 与 `pantheon.shard`/`pantheon.shards`（共 9 键）；严格拒绝缺键、替换键、额外键及非规范或非法值。
  - 旧版无 `pantheon.sid` 元数据的服务发现实例默认兼容为 `SID=1`。
  - `Janus` 网关自身注册保持原有 6 键不变（不新增 `pantheon.sid`）。`Broadcaster` 单服模式保持 6 键不变，多服模式按单服进程绑定并在公共 6 键基础上增加 `pantheon.sid`（共 7 键）。
- **按服健康探测与 witness 选择**：探测 `target` 保留所属 `SID`，`reportBatch` 按 `SID` 分别选择健康 witness。当 1 服全部探测失败而 7 服健康时，1 服独立获得零健康/有效 witness 并执行故障隔离，7 服正常签发报告与放行；同时保留既有跨服探测、本服准入与已关闭节点 witness 语义。
- **Broadcaster 分服配置与信任边界**：
  - 明确区分 Broadcaster 选路/分服归属 `SID`（进程所属服，用于多服实例发现与按服目录域 `janus.gate.interface.sid.<N>`）与旧静态公开广播目标 `SID`（`Broadcast` 请求作用域 `x-pantheon-sid`）。
  - 严格区分单服（无分服路由 `SID`）与多服（带分服路由 `SID`）、目录命名及双端准入；未认证或缺失/非法 `SID` 的多服调用绝不回落至单服路径。
  - 多服模式（`PANTHEON_MULTI_SID=1`）禁用 Broadcaster HTTP 业务入口；受信内部 gRPC 调用使用独立单值元数据头 `pantheon-broadcaster-sid`，仅由官方仓内客户端负责附带受信 `SID` 并按同 `color` + `SID` 发现目标 Broadcaster，服务端严格校验单值规范正 `int64` 与本服 `SID` 一致。
  - 旧静态公开广播直连（`PANTHEON_BROADCAST_GATES` / `PANTHEON_GATE_BROADCAST_CALLERS`）保持既有直连 IPv4 白名单、作用域匹配（`x-pantheon-color`/`x-pantheon-sid`）、单服语义与按网关回执约束不变。
  - 信任边界限定于受信隔离内网，由上游完成业务鉴权，不宣称可防御已沦陷内网中的伪造调用。

## 动态发现公开公告直推（R76）

动态发现公开公告直推默认关闭，仅在上游显式设置 `PANTHEON_BROADCAST_DISCOVERY=1` 时启用；非法值、显式空值或与静态 `PANTHEON_BROADCAST_GATES` 并存均在依赖初始化前拒绝；两者均未设置时沿用既有 Redis 路径。

- **网关注册与协议契约不变**：Janus 保留原有 6 键注册元数据（`svc`、`ver`、`node`、`profile`、`color`、`pantheon.boot`）、6 个注册端点、部署配置以及客户端/服务端协议不变；发现层不承诺按 `SID` 过滤。
- **每批一致快照与投递边界**：上游每次正式 `Broadcast` 经既有 etcd 客户端以有界 `clientv3.Get` 完整读取 `janus.gate.interface` 快照，严格校验身份与唯一规范 IPv4 gRPC 地址，对目标坏行、重复/冲突、超过 16 项、空集或超时均拒绝且无有效 trailer、不回退 Redis，按 `pantheon.boot` 稳定排序；动态模式仅接受本进程 `profile` 与本色合法正公告 `SID`（多服同时强制路由头及公告 `SID` 等于自身），保留既有 HTTP 与排空准入约束。批内并发每网关 3s 无代理无重试单推一次并在批末关闭连接，单网关失联（`unknown`）不拖垮健康网关，下一批重新读取快照。
- **同域信任与异服隔离边界**：必须部署在受信同域内网，同色网关共享调用方直连 IPv4 白名单（`PANTHEON_GATE_BROADCAST_CALLERS`）；动态发现下同色异服网关可能收到公开公告 `Push` RPC，因本地无匹配 `(color, sid)` 会话而返回 `empty`（`pushed=false`、`x-pantheon-queued=0`、`x-pantheon-failed=0`），绝不向异服会话发包。
- **独立演示入口与回退**：独立回环演示入口为 `janus-room --downlink-discovery`（保留 `janus-room --downlink` 静态三标记行为不变，两项均仅接受规范单一参数）；复用 R75 回环网关与 TCP/WS/KCP 三传输拓扑，单次调用同目录存活兄弟进程 `roma-broadcast --downlink-discovery <A_grpc> <B_grpc> <D_addr>`（宿主不拼投递清单、不代发、不造回执），在单进程内经真实 Publisher → Broadcaster → Dispatcher 与内存快照源顺序覆盖 7 批（`A` → `A+B` → `B` → 空集 → `A′` 同址换 boot + 失联 `D` → 发现失败 → `A′`），验证网关 A 三传输顺序实收 `发现1`/`发现2`/`发现5`/`发现7`、网关 B 仅收 `发现2`/`发现3` 且注销后不再收、错色与错服网关全程零收，仅在全部清理成功后输出唯一 `DOWNLINK_DISCOVERY_OK`。回退至 R75（关闭 `PANTHEON_BROADCAST_DISCOVERY`，恢复静态网关清单或 Redis 路径），不涉及 P10。
