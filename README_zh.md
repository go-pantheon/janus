<div align="center">
  <h1>🔰 Janus 游戏网关服务</h1>
  <p><em>go-pantheon 生态系统的高性能游戏网关服务框架</em></p>
</div>

<p align="center">
<a href="https://github.com/go-pantheon/janus/actions"><img src="https://github.com/go-pantheon/janus/workflows/Go/badge.svg" alt="构建状态"></a>
<a href="https://github.com/go-pantheon/janus/releases"><img src="https://img.shields.io/github/v/release/go-pantheon/janus" alt="最新版本"></a>
<a href="https://github.com/go-kratos/kratos"><img src="https://img.shields.io/badge/Kratos-v3.0.0-blue" alt="Kratos"></a>
<a href="https://pkg.go.dev/github.com/go-pantheon/janus"><img src="https://pkg.go.dev/badge/github.com/go-pantheon/janus" alt="GoDoc"></a>
<a href="https://goreportcard.com/report/github.com/go-pantheon/janus"><img src="https://goreportcard.com/badge/github.com/go-pantheon/janus" alt="Go Report Card"></a>
<a href="https://github.com/go-pantheon/janus/blob/main/LICENSE"><img src="https://img.shields.io/github/license/go-pantheon/janus" alt="许可证"></a>
<a href="https://deepwiki.com/go-pantheon/janus"><img src="https://deepwiki.com/badge.svg" alt="Ask DeepWiki"></a>
</p>

<p align="center">
  <a href="README.md">English</a> | <a href="README_zh.md">中文</a>
</p>

[网关路由、协议生成与验收](docs/routing.md)

## 关于 Janus

Janus 是基于微服务架构的高性能游戏网关服务，采用 Go 语言开发。作为客户端与后端服务之间的桥梁，提供可扩展、高可靠的连接层，支持多协议接入和智能请求路由。Janus 是 go-pantheon 游戏生态系统的核心网关组件，由 [fabrica-net](https://github.com/go-pantheon/fabrica-net) 网络库提供企业级通信能力。

## 关于 go-pantheon 生态系统

**go-pantheon** 是开箱即用的现代游戏服务器框架，基于微服务架构设计，为游戏开发者提供高性能、高可用的完整解决方案：

- **🔰 Janus** - 游戏网关服务，客户端连接处理和请求转发
- **⚙️ Roma** - 游戏核心逻辑服务，业务逻辑处理中心
- **🔐 Lares** - 用户认证服务，账户管理和身份验证
- **📊 Senate** - 后台管理服务，运营数据和系统管理

## ✨ 核心特性

- 🚀 **高性能**：基于 fabrica-net 的多协议网络服务器，采用工作池架构，支持单服务数万级连接
- 📈 **水平扩展**：无状态设计支持集群部署，可动态扩容应对流量峰值
- 🔒 **安全通信**：Ed25519证书签名的ECDH密钥交换 + AES-GCM加密通信
- ⚡ **智能路由**：基于Redis的三层路由系统和动态负载均衡
- 🛡️ **令牌验证**：与Lares认证服务集成的安全握手机制
- 🔌 **多协议支持**：通过 fabrica-net 统一 API 支持 TCP、KCP (UDP) 和 WebSocket 协议
- 📦 **协议转换**：网络协议与gRPC间的无缝协议转换
- 🔄 **数据压缩**：支持zlib压缩优化网络传输
- 📊 **监控追踪**：集成OpenTelemetry分布式链路追踪和Prometheus指标
- 🎯 **实时推送**：支持消息推送、组播和广播通知

## 🏗️ 系统架构

```mermaid
graph TB
    Client["🎮 游戏客户端"]
    Lares["🔐 Lares<br/>(认证服务)"]
    Janus["🔰 Janus<br/>(网关服务)"]
    Roma["⚙️ Roma<br/>(游戏服务)"]

    Client -->|"1.HTTPS 令牌请求"| Lares
    Lares -->|"返回加密令牌"| Client
    Client -->|"2.TCP 连接 + 令牌握手"| Janus
    Janus -->|"3.握手成功 + 加密参数"| Client
    Client -->|"4.AES 加密的游戏协议"| Janus
    Janus -->|"5.gRPC 隧道通信"| Roma
    Roma -->|"6.业务响应"| Janus
    Janus -->|"7.加密响应数据"| Client
```

## 🚀 快速开始

### 环境要求

- Go 1.27.5+
- etcd 服务 (服务发现)
- Redis 服务 (路由表)

### 安装运行

```bash
# 1. 克隆项目
git clone --recurse-submodules https://github.com/go-pantheon/janus.git
cd janus

# 2. 安装本仓提交钩子
python3 -B tools/quality.py install

# 如需下载和安装代码生成工具，单独运行 make install-generators

go build -o ./bin/gate ./app/gate/cmd/server
```

先按[检查说明](docs/conventions.md)准备工具。安装钩子不会下载依赖。使用 `go-licenses` v2.0.1 运行 `python3 -B tools/quality.py licenses` 检查依赖许可证。如需[手动报告](.hack/LICENSE-CHECK.md)，运行 `make license-report`。

### Linux 本机隔离启动

在独立容器或 Linux 测试机上运行。由管理员为运行 UID 提供独占、可写的真实目录 `/run/pantheon`（0700，不能是符号链接）。进程在其中创建私有 control 子目录和套接字。以下命令只在目录不存在时创建它。

```bash
test -e /run/pantheon || sudo install -d -m 0700 -o "$(id -u)" -g "$(id -g)" /run/pantheon
cfg=$(mktemp -d) && cp app/gate/configs.tmpl/*.yaml "$cfg/"
vi "$cfg/config.yaml" "$cfg/registry.yaml" "$cfg/secret.yaml"
```

配置独立的 Redis、唯一 etcd 端点和本地 OTLP HTTP 收集器。使用测试专用凭据，填入与 Lares 匹配的账号 AES 密钥、服务端私钥和有效客户端证书。不要复用业务配置。保持 `janus.gate.interface`、`DEV/local/v0.0.1` 和加密设置。选择空闲稳定槽位 `gate-a` 至 `gate-d`，将示例 IP 替换成本机网卡上的非回环单播 IPv4。

```bash
export PANTHEON_POD_IP=192.0.2.10 PANTHEON_NODE=gate-a PANTHEON_SCHEMA_MODE=verify
./bin/gate -conf "$cfg"
```

仅健康端口监听 `0.0.0.0:8000`，请限制访问范围。注册的六个端点均使用同一 IP，端口为健康 8000、HTTP 8100、gRPC 9100、TCP 7001、WS 7002（`/ws`）、KCP 7003。Redis 和注册有效且 Roma Player、Room 各有至少一个挑战及业务资格有效的实例后才会就绪。排空失败时保留原进程查询，停止替换。退出后由控制器核对并回收 pending，未完成前禁止复用槽位。

## 🎮 支持的游戏模块

| 模块       | 功能描述             |
| ---------- | -------------------- |
| **System** | 握手、心跳、错误处理 |
| **Player** | 玩家数据同步与管理   |
| **Room**   | 房间创建与管理       |
| **Team**   | 队伍系统             |
| **Fight**  | 战斗系统             |
| **Chat**   | 聊天系统             |
| **Guild**  | 公会系统             |

## 🛡️ 安全机制

### ECDH密钥交换流程

```mermaid
sequenceDiagram
    participant C as 🎮 客户端
    participant J as 🔰 Janus

    C->>J: 握手请求 (ECDH公钥 + Ed25519签名 + 令牌)
    Note right of J: 验证签名和令牌<br/>计算共享密钥<br/>生成AES密钥
    J->>C: 握手响应 (服务端ECDH公钥 + 签名)

    loop 游戏会话
        C->>J: AES加密消息
        J->>C: AES加密响应
    end
```

## 📋 技术栈

| 技术              | 版本    | 用途           |
| ----------------- | ------- | -------------- |
| Go                | 1.27.5+   | 主要开发语言   |
| Kratos            | v3.0.0  | 微服务框架     |
| fabrica-net       | v0.0.35 | 多协议网络库   |
| gRPC              | v1.73.0 | 服务通信       |
| etcd              | v3.6.1  | 服务发现       |
| Redis             | v9.10.0 | 路由表缓存     |
| Prometheus        | v1.22.0 | 监控系统       |
| gorilla/websocket | v1.5.3  | WebSocket 实现 |
| xtaci/kcp-go      | v5.6.22 | KCP 协议支持   |

## 🌐 网络协议

Janus 利用强大的 [fabrica-net](https://github.com/go-pantheon/fabrica-net) 库支持多种网络协议：

### TCP 协议
- **高性能**：工作池架构，采用桶式连接管理
- **安全**：AES-GCM 加密，ECDH 密钥交换
- **可扩展**：支持数万并发连接

### KCP 协议（基于 UDP）
- **低延迟**：针对不可靠网络条件优化
- **可靠**：前向纠错（FEC）和自动重传
- **多路复用**：单个 UDP 连接上的流多路复用

### WebSocket 协议
- **Web 兼容**：直接支持浏览器客户端
- **实时**：双向通信
- **路径路由**：可配置端点路由

### 协议选择指南

| 协议      | 使用场景         | 延迟 | 可靠性 | 防火墙友好 |
| --------- | ---------------- | ---- | ------ | ---------- |
| TCP       | 通用游戏流量     | 中等 | 高     | ✅          |
| KCP (UDP) | 实时动作游戏     | 低   | 中等   | ⚠️          |
| WebSocket | 基于浏览器的游戏 | 中等 | 高     | ✅          |

## 🔧 开发指南

### 集成测试

配合 [Roma 游戏服务](https://github.com/go-pantheon/roma) 进行完整测试：

```bash
# 启动 Mercury 模拟客户端
git clone https://github.com/go-pantheon/roma.git
cd roma && make mercury
```

### 监控调试

```bash
curl http://127.0.0.1:8000/health
curl -i http://127.0.0.1:8000/readyz
./bin/gate -drain-status
```

## 📄 许可证

本项目基于 [MIT LICENSE](LICENSE) 开源协议。

---

<div align="center">
  <p>✨ <strong>高性能游戏网关，为游戏而生</strong> ✨</p>
  <p><em>go-pantheon 生态系统的核心组件</em></p>
</div>
