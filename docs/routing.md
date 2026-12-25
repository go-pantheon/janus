# 网关路由

网关维护 TCP、WS 和会话。业务模块决定目标类型。玩家业务取会话 UID。房间业务从客户端 Packet.route_id 取正 int64，列表固定为 0。创建与重试必须复用同一房间 ID。Obj 不参与客户端选路。内部隧道使用 OID 和 Obj 传递规范化后的目标。

例如两个玩家经不同网关加入 72 号房。两边都发送 route_id=72，UID 由各自会话产生。批准申请时 UserId 是被批准的用户。两个网关使用同一个 PANTHEON_SHARDS，总数为 2 时都定位到分片 0。服务发现先隔离 profile，再按颜色和分片选择唯一实例。失去唯一归属时撤销旧流，客户端重连后读取权威详情。禁止随机回退或使用 UID 替代缺失的房间 ID。

在工作区根目录执行 `python3 -B roma/tools/packet.py --check` 比较两个服务的生成物。协议源为 api/api-client/packet/packet.proto。完整客户端生成使用 `python3 -B roma/tools/packet.py --client janus`，它在临时目录叠加封包定义，保留应用固定的其他协议。需要同一工作区内的 api、janus 和 roma。避免直接使用旧子模块的封包生成。

常规测试使用内存连接跑 gRPC，CI 另跑 TCP。进入 Janus 后执行以下命令。

```sh
go test -race ./app/gate/internal/client/room ./app/gate/internal/intra/net/service
JANUS_TEST_TCP=1 go test -race -count=3 ./app/gate/internal/client/room
```
