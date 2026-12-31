# ADR-0074：多服目录域、按服探测与 Broadcaster 分服边界

- **状态**：已采纳
- **范围**：`janus`、`roma`（Broadcaster）

## 决策
- 仅在显式 `PANTHEON_MULTI_SID=1` 下启用按服目录域 `janus.gate.interface.sid.<N>`。
- 未设置 `PANTHEON_MULTI_SID` 时保留原目录键 `janus.gate.interface` 不变（含显式 `PANTHEON_SID=7`）。
- 探测 `target` 保留所属 `SID`，`reportBatch` 按 `SID` 独立选择健康 witness。
- 多服模式下 Broadcaster 禁用 HTTP 业务入口，gRPC 使用独立单值头 `pantheon-broadcaster-sid`。
- 信任边界限定于受信隔离内网，由上游完成业务鉴权。
