# janus 开发指南

先核对当前分支和 `git status --short`，保留已有改动。修改前阅读 [仓库结构](docs/architecture.md) 和 [检查说明](docs/conventions.md)。

`app/gate/` 是客户端网关。沿连接处理、消息路由和下游服务调用追踪请求。协议调整应同时核对客户端和服务端定义。

在仓库根目录运行 `python3 -B tools/check.py quick`。交付前运行 `python3 -B tools/check.py full`，说明失败或未执行的检查。改动行为时补充相应的测试或验证样例。

提交、推送、发布或更改依赖、子模块和许可证前，确认用户已授权。
