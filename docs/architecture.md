# janus 结构

`app/gate/` 是客户端网关，统一承载 TCP、WS、KCP 三传输会话接入、鉴权、路由与直连公告下行。
历史迭代记录与回退基线见 [CHANGELOG.md](../CHANGELOG.md)，跨服务决策见 [docs/adr/](adr/)。
会话身份、房间路由与分片规则见 [网关路由](routing.md)。

## 1. 请求链路与安全边界

- **传输统一**：TCP、WS、KCP 共用同一 `Service` 与 `afterBroadcastConnect`/`afterBroadcastDisconnect` 登记。
- **鉴权前置**：票据解密与 `UID`/`SID`/`Color`/`Zone` 校验发生在准入计数与 `Routes.Authenticated` 之前。
- **解压有界**：`decodePacket` 使用 `boundedDecompress`（上限 `4 MiB`），拦截单帧 zlib 压缩炸弹。
- **gRPC 收敛**：`PushService` gRPC 窗口 `1 MiB`、流上限 `1024`；白名单校验在中间件层提前拦截并保留 `x-pantheon-rejected=1`。
- **协议来源**：`api/` 与 `gen/` 经 `go.work` 映射 `deps/` 三个 Fabrica 子模块；`room/client.go` 错误不回显原始配置值。

## 2. 启动配置、准入与日志保护

- `app/gate/cmd/server` 使用同步一次性 `snapshotConfig`（禁用 `Watch`），控制监听前完成必填校验。
- 注册前静默默认 `slog`/标准 `log`/Redis/etcd 日志，注册成功且无取消竞态后才放开运行日志。
- 启动失败统一向 `stderr` 输出 `gate startup failed stage=<stage>`，零配置原值与路径泄露。
- 仅发布探测失败时就绪返回 503，已有有效绑定的房间流继续服务；失权与排空优先拒绝。

## 3. 多传输公开公告直推

- 默认 `PushService.Push` 返回 `Unimplemented`，HTTP `POST /push` 永久返回 501。
- 配置 `PANTHEON_GATE_BROADCAST_CALLERS` 后仅放行直连 TCP 对端 IPv4，忽略转发头。
- 冻结 `mod=7, seq=1` 纯文本公告，按 `(color, sid)` 匹配会话并有界并发入队（`PushGuarded`）。
- 正常返回 `x-pantheon-queued`/`x-pantheon-failed` trailer；入队前拒绝返回 `x-pantheon-rejected=1`。
- 动态发现边界见 [ADR-0076](adr/0076-dynamic-broadcast-discovery.md)。

## 4. 区服授权域、公会与配置收敛

- `internal/pkg/sidcfg` 为 `PANTHEON_SID` 与 `PANTHEON_MULTI_SID` 的唯一解析实现。
- `Service` 提供统一 `ServiceOptions` / `NewService` 主构造函数，遗留包装仅保留兼容。
- 隐式默认 `SID=1` 兼容旧零票（`CS=0/1`）；显式 `PANTHEON_SID`（含 `"1"`）均严拒旧零票。
- 公会域 `mod=8` 默认关闭，经 `PANTHEON_GUILD=1` 显式启用，复用独立 `GuildTunnelType`；v2（`seq=201..213`，`data_version=0`）仅验帧头与大小并透传，`PANTHEON_GUILD_V2=0` 可独立回退至 v1。
- 多服目录域与按服 witness 探测见 [ADR-0074](adr/0074-multi-sid-directory-and-witness.md)。

## 5. 核心环境变量

| 变量 | 默认 / 规则 |
| --- | --- |
| `PANTHEON_SID` | 未设默认 `1`（非显式）；显式须为规范正 `int64` |
| `PANTHEON_MULTI_SID` | 未设单服目录；仅接受 `"1"` 启用按服目录域 |
| `PANTHEON_PROFILE_TARGETS` | 仅多服模式下允许的跨服自查目标 `SID` 白名单 |
| `PANTHEON_GUILD` | 未设/`0` 关闭；`"1"` 启用 `mod=8` 公会路由 |
| `PANTHEON_GUILD_V2` | 未设/`1` 启用公会 v2 透传；`"0"` 仅放行 v1 |
| `PANTHEON_GATE_CLUSTER_ID` | 未设仅单地址 etcd；设置后 1–16 去重规范地址 |
| `PANTHEON_GATE_BROADCAST_CALLERS` | 逗号分隔去重规范 IPv4 白名单 |
| `PANTHEON_SHARDS` | 房间冷路由分片总数 |
