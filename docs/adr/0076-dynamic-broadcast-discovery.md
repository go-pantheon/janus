# ADR-0076：服务发现动态网关公开公告直推

- **状态**：已采纳
- **范围**：`janus`、`roma`（Broadcaster / `pkg/downlink`）

## 决策
- 由 `PANTHEON_BROADCAST_DISCOVERY=1` 显式启用，与静态 `PANTHEON_BROADCAST_GATES` 互斥。
- 每次正式 `Broadcast` 通过 etcd 有界 `Get` 读取 `janus.gate.interface` 快照，不回退 Redis。
- Janus 保持原有 6 键注册元数据不变；同色异服网关收到 RPC 后因无匹配会话返回 `empty`。
- 批内并发每网关 3s 无代理无重试单推一次，单网关失联（`unknown`）不拖垮健康网关。

## 回退顺序
- 关闭 `PANTHEON_BROADCAST_DISCOVERY`，恢复静态网关清单或 Redis 路径。
