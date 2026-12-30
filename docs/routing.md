# 网关路由

Janus 维护 TCP、WS、KCP 连接和认证会话。客户端只提供业务目标，不提供写权、boot 或命令身份。握手阶段按启动固定的实例授权域（`PANTHEON_SID`、`label.color`、`label.zone`）在 `Routes.Authenticated` 之前严格校验票据正 UID、`ONLINE_STATUS_GATE` 状态、颜色、区号与区服（`CSHandshake.ServerId` 为 `0` 或与票一致；旧零票仅在 `PANTHEON_SID` 未设置且 `CS=0/1` 时映射 `SID=1`），错票或错域拒绝不影响已有正常连接，下游隧道元数据始终携带规范正 `SID`。

| 请求 | 客户端目标 | 内部 OID 和 Obj |
| --- | --- | --- |
| Player | 忽略客户端 Obj 和 route_id | 会话 UID |
| Room 列表 | route_id 必须为 0 | 1，回包还原为 0 |
| Room 创建和其他操作 | 正 int64 的 route_id，创建重试沿用同一 ID | route_id |
| Guild（`mod=8`，`PANTHEON_GUILD=1`） | 正 int64 的 route_id，禁压缩分片且会话 SID 必须为正 | route_id（独立 `GuildTunnelType`，与同 ID Room 隔离） |

例如玩家 17 和 82 经两个网关访问 72 号房，都传 route_id=72。申请和审批各用自己的会话 UID。审批体内的 UserId 指被审批者。带 room_id 的完整请求体若给出非零值，必须与目标一致。分片由 Roma 校验每片后合并并核对业务体。

## WebSocket 来源

部署前在每个网关的 `server.ws.allow_origins` 中登记受信页面的来源。保留原有监听地址和路径，修改后重启网关。模板在 `server.ws` 下只允许以下本地来源。

```yaml
allow_origins:
  - "http://localhost:7002"
```

每项由 `http://` 或 `https://`、主机和可选端口组成。`/ws` 是连接路径，不能附在来源后面。空字符串、空白、通配符、`null`、用户信息、路径、查询或片段会使启动失败。错误只标明配置项位置。省略 `allow_origins` 或配置为 `[]` 会拒绝全部 WS 升级，TCP 配置保持不变。

客户端升级时发送单个 `Origin` 请求头，值须与清单逐字匹配。上述配置下，缺头、空值、旧客户端发送的字面量 `*`、`null` 或不同协议、主机、端口均应返回 403。合法升级请求获准后返回 101，随后仍须通过网关票据和会话握手验证。

在 Janus 根目录运行第一条命令，离线核对配置加载、来源校验和实例隔离。允许监听本机测试端口时，再运行第二条命令。该测试用独立配置在 `127.0.0.1` 临时端口验证 `/ws` 的 101 和 403，升级后直接断开，不进行账号登录。

```sh
go test -race -count=1 ./app/gate/internal/conf ./app/gate/internal/server
go test -race -count=1 -tags=janus_loopback -run '^TestWebSocketOriginsLoopback$' ./app/gate/internal/server
```

## 选路与恢复

服务发现先按服务名、profile 和颜色隔离，实例必须提供唯一的 `pantheon.boot` 和 gRPC 地址。相同地址换 boot 时旧流失效。发现快照为空或观察失败时停止使用旧节点。发现结果只用于定位，写权由 Roma 裁决。

同一网关对同域同键串行绑定。优先尝试上次绑定的 boot。冷启动按业务 ID 轮转排序后的候选，Room 优先匹配 `route_id % PANTHEON_SHARDS` 的分片。分片总数默认为 1，显式配置必须为正整数。分片缺失或不匹配时仍可尝试同域其他实例。

Player 客户端按服务发现结果拨号，网关不再构造 Player 的 Redis 路由表。旧配置中的 `data.app_route_table_alive_duration` 仍可加载，运行时已不使用。网关仍用 Redis 登记和续期[公开发布目录](#公开发布目录暂时不可用)，有效期由 `data.gateway_route_table_alive_duration` 控制。

1. Player 建立隧道时立即发 Bind。Room 到第一包才发 Bind，并带上首包的 Mod 和 Seq。握手只传目标和身份，不含业务数据。列表使用零写权，列表与 1 号房互切时等旧回复处理完毕，再建新流绑定。
2. 每条流使用独立的随机 Session。绑定回复必须匹配 UID、Session 和 Obj。实体写权 T 包含 epoch、bootID 和 activationID，bootID 必须匹配所选实例。绑定最多三轮，每轮握手最多两秒，调用方的截止时间更早时以它为准。握手成功后，两秒计时器停止。RedirectBoot 只能指向同域内未尝试的候选，禁止循环。
   - Player 在发送 Bind 前打开流失败时仍可回退。一旦调用 `SendMsg(hello)`，Roma 就可能已经切换会话。发送失败、接收出错或握手超时都会结束本次绑定，Janus 不再自动发 Bind。只有收到通过校验、带 RedirectBoot 且不含写权的回复，才会向指定实例重新绑定。
   - Room 在业务发送前仍可因临时握手错误重选实例。
3. Janus 在异步入队前签发 CommandId 和 15 秒期限。普通房间详情使用下述有序 ID，其余每包、每片各用独立的随机 ID。Digest 是清空 Digest 后将内部请求按确定性 protobuf 格式编码所得字节的 SHA-256，覆盖 ID 和期限。原命令只发给签发时的绑定。
4. 回包核对 T、UID、Session、Obj、命令 ID、请求序号和连接标识。分片用首片身份关联回复。独立推送只允许已知推送类型，命令 ID 为空。同一键同一 UID 重新绑定会取消旧流，换代会取消该键全部旧代流。迟到的关闭事件只能清理自己的绑定。

发送后断流或回复丢失时，结果可能未知。网关不自动重发或给旧命令更换绑定。后续请求重新选路，客户端重连后应先读取详情，再决定是否重新发起操作。切换版本前应在隔离域内排空旧流，旧版无信封请求不能混用。

## 房间详情的命令顺序

只有非列表的 Room 隧道在收到 Room 模块的 RoomDetail 时才可能签发 `rd1:<Session>:<ordinal>`。请求须位于完整消息的起点，FragId、FragCount、FragIndex 必须全为 0。Player、列表、创建、成员操作和分片沿用随机 ID，不消耗读序号。已带信封的内部帧不能重新签发。

每个绑定从 1 开始计数。序号是无前导零的十进制正 uint64，与客户端 Index 和 ConnId 无关。到达上限后再次签发有序读会失败并取消隧道。重新绑定时生成新 Session，读序号重新从 1 开始。列表与 1 号房共用 OID，互切仍须排空并换绑。

同一 Worker 串行读包，`Handle` 在返回前完成签发和入队。`Link.prepare` 保护绑定选择和序号分配。每条隧道通过一个 FIFO 队列和一个发送循环调用 `SendMsg`。并发调用签发接口的返回顺序不能代替入队顺序。Roma 在同一激活内按 UID 和 Session 记录最高读序号，允许跳号，拒绝重复和迟到的读。网关不会把被拒的读改用随机 ID 重发。

升级先部署 Roma，再部署 Janus。旧网关的详情仍占用通用命令窗口。回退先排空新版 Janus 的流，再回退 Roma，避免旧 Room 将有序读逐条计入通用窗口。

## 换连接时仍在路上的消息

同一 Janus 的 TCP、WS、KCP 共用一张会话表，按颜色和 UID 隔离。认证时保留连接顺序，握手回复写完才生效。倒序完成的旧握手不能夺回连接。切换会取消旧隧道，包括正在绑定的请求。网关在出队、加密之前复核当时入队的绑定对象。已经交给传输层的字节无法撤回。不同网关之间不共享会话计数器，不能用这个机制实现全局单点登录或支付撤权。

同一条隧道内，主动推送使用空命令 ID，内部 Index 从 1 连续递增。新绑定另行计数。Janus 核对会话、完整写权、推送类型和序号，拒绝跳号、重复和过期消息。对外推送的 Index 仍为 0，普通回复沿用请求 Index。原 Redis 订阅消息缺少写权与会话凭据，Janus 已移除这个入口。Player 走已绑定的隧道推送。Room 的现有业务通过命令响应和重读详情同步，尚未提供通用的跨网关房间广播。全服公开公告使用顶层权威登记的下行封包号（`ModuleID_Announcement=7`、`AnnouncementSeq_PublicNotice=1`、`obj=0`、`data_version=0`，`1..1024` 字节无控制符 UTF-8 纯文本），仅在启用 `PANTHEON_GATE_BROADCAST_CALLERS` 时经直连 gRPC `PushService.Push` 向匹配 `(color, sid)` 的存活 TCP/WS/KCP 会话限时 `PushGuarded` 入队（三传输统一经 `afterBroadcastConnect`/`afterBroadcastDisconnect` 先发布再登记、失败无残留、按 Worker 精确注销），不走私信通道，也不改变 Player 隧道、授权域与 WS Origin 校验。单个网关 `Service` 限制最多 2 批并发广播、每批最多 8 个固定 worker（总上限 16），批满时以 `ErrBroadcastBusy` 快速返回 gRPC `Unavailable` 且不附带 trailer；单批总期限取调用方期限与 5 秒较小者，预留汇总回执与每轮调度余量并按轮数摊分单连接锁等待+入队预算（上限 200ms），全程保留 `principalLocks`、`BeforeWrite` 与锁内就绪复查，返回前等待全部 worker 退出。排空发生在首次入队尝试前返回 `Unavailable`（无 trailer），发生在扇出过程中则将剩余存活目标计入 `failed`；内部单连接/轮次预算到期计为准确失败并附带回执 trailer，真实调用期限到期或取消必须返回 `DeadlineExceeded`/`Canceled`（unknown，无 trailer，上游不重试）。

查询不存在或已关闭的房间时，网关按该操作原有错误码回复并清理失败的绑定。同一条连接可以继续访问其他房间。业务拒绝不会触发换主。

启用 `PANTHEON_GUILD=1` 后，公会新建绑定在 recv 阶段仅精确匹配 Roma 返回的 `NotFound("guild missing")`（非创建操作本地回复 `code=4`）或 `FailedPrecondition("guild dependency unavailable")` / `FailedPrecondition("guild disabled")`（含创建操作在内本地回复 `code=5`），均不重试、驱逐失败的公会隧道且不拆毁当前连接，同连接上既有 Room 操作与 Player 心跳继续可用；近似文案、其他状态码、非公会隧道及非绑定 recv 阶段错误均不归类为本地 `code=5`。`janus-room --player-journey` 接入双下游时会在首次 owner 连接关闭前验证该 `code=5` 与同连接 Room/Player 存活，并通过单独一行 `GUILD_DISABLED_ISOLATION_OK` 确认。

## 公开发布目录暂时不可用

网关启动、新连接和新绑定仍需 Redis 健康检查。仅运行中发布探测失败时，[原有绑定可以继续处理请求](architecture.md#发布故障期间的网关准入)。会话获准后，TCP、WS、KCP 在握手结束时为公开发布登记一次网关地址，以后按 TTL 的一半检查并续期。发布目录不提供玩家写权。

登记或续期遇到网络暂断或两秒子期限到期，网关记录 `public gateway publication limited`，仍有效的会话可继续操作。登记可能已经生效，不补写。续期只在地址相同时原子延长有效期。记录已消失时等待下一次正常登录登记，期间公开发布可能查不到用户。明确地址冲突、会话失效、父请求取消或未识别错误仍中止处理。不能从登记结果推断消息送达，也不能跨网关撤回已经发出的写入。

Redis 账号需允许单键 EVAL 及脚本内的 GET、PEXPIRE。路由写使用固定版本 go-redis 的单次请求选项，集群仍允许明确未执行的 MOVED 和 ASK。客户端升级时同时检查失回执和重定向行为。在本机具备 redis-server 的情况下，可运行 `go test -race -count=1 -tags 'janus_loopback janus_redis' ./app/gate/internal/router`。测试只使用临时回环端口和独立 Unix 套接字。

## 故障探测

给每个独立网关配置稳定且互异的 NODE。未设置时使用主机名。同一来源重启不能增加票数。服务间链路必须限制为可信服务访问，服务端用实际 Player 和 Room 的 Tunnel 方法处理短时挑战，不激活业务对象。负面报告必须有同域健康参照。单个网关失败、全域无健康参照或观测中断均不能授权换主。

部署时按环境、服务和颜色划分 etcd 权限。Janus 需读取发现信息、/pantheon/boots/ 和 /pantheon/challenges/，只允许写入自身的 /pantheon/observers/ 登记及对应 /pantheon/probes/ 反馈。Roma 管理自身的 boot 和挑战。反馈路径以挑战和来源区分，使用共享注册表时应由部署层确保各 Janus 仅代表自己的身份，客户端不能直接访问。

## 验证

在 Janus 根目录运行以下命令。第一条使用内存连接，第二条使用本机回环 TCP。最后一条测量已绑定 Player 的签发和回包校验，不含真实网络。

```sh
go test -race ./app/gate/internal/client/room ./app/gate/internal/client/routing ./app/gate/internal/intra/net/...
JANUS_TEST_TCP=1 go test -race -count=3 ./app/gate/internal/client/room
go test -run '^$' -bench BenchmarkBoundPlayerCommand -benchmem ./app/gate/internal/intra/net/tunnels/player
```

在工作区根目录运行 `python3 -B verification/ownership/pair/run.py`，通过本机 TCP 和 WS 网关验证重定向、延迟回包、重放和换代。默认使用内存后端，不能证明真实存储故障恢复。

在 Janus 根目录用 Bash 或 Zsh 运行以下测试。Go overlay 将本仓依赖中的 Fabrica 隧道源码映射到测试包，在内存中阻塞首个发送，核对积压的读写顺序及列表切回 1 号房后的新绑定。测试不监听端口。

```sh
q=./app/gate/internal/intra/net/tunnels/base/testdata/queue
go test -race -count=1 -overlay=<(printf '{"Replace":{"%s/tunnel.go":"deps/fabrica-net/internal/tunnel.go"}}' "$q") "$q"
```

客户端封包源为 `api/api-client/packet/packet.proto`，公告与公会枚举源为 `api/api-client/{module/modules.proto,sequence/announcement.proto,sequence/guild.proto}`（定向生成到 `gen/api/client/` 对应 9 个文件，保留 `api/client` gitlink、`Packet` 与 `1..6` 旧生成物零漂移）。在工作区根目录执行 `python3 -B roma/tools/packet.py --check` 比较两端。使用 `python3 -B roma/tools/packet.py --client janus` 生成客户端协议时，工具在临时目录叠加封包与权威增量定义，保留应用固定的其他协议。需要同一工作区内的 api、janus 和 roma。避免直接使用旧子模块的封包生成。

## 在线跨房与回收

房间隧道连续空闲 15 秒后释放流。签发、发送、回复和写队列等待期间不解绑。未完成的分片过期后丢弃，后续业务重新绑定。切换列表和 1 号房间时先完成排空，再在同一把锁内移除旧流。普通同房请求复用流，不因每条命令重新建立连接。

每个 Worker 每创建 32 条隧道清理一次已经解绑的外层对象。只在串行读循环的请求间隙进行，清理时保留仍在处理的对象。最后一次清理到断线之间仍可保留缓存。Roma 在所有引用释放后另有 30 秒空闲期，单实例最多激活 4096 个房间。该上限约束并发驻留量，短时间内大量访问新房仍需容量规划和分流。
