# DirectMesh 协议与架构规范 (v1)

## 1. 概述
DirectMesh 是一款跨平台（Windows / Linux / Android）点对点虚拟组网工具（类 Tailscale），使用 `10.1.16.0/24`（`10.1.16.1` ~ `10.1.16.254`）虚拟私网网段。

**核心原则：纯直连，零中继。**
控制服务器（`<your-server-host>`）仅负责账号鉴权、设备绑定、IP 分配、STUN 公网地址反射与打洞/WebRTC 信令交换，**绝不转发任何业务数据包**。

节点间采用 **6 路并发直连探测竞速**，按优先级选用：
1. **IPv6 直连**（最高优先级）
2. **UPnP / NAT-PMP 网关端口映射直连**
3. **UDP P2P 标准打洞直连**
4. **对称 NAT 端口预测 + 生日攻击打洞**
5. **TCP P2P 同时打开打洞（RFC 5382）**
6. **WebRTC DataChannel 直连**（仅 STUN，严格禁用 TURN/relay 候选）

若 6 种直连方式在超时内均无法建立，则明确宣告 **`连接失败`**。

## 2. 服务端端口规划 (`<your-server-host>`)
- **TCP `60100`**：HTTP REST API + WebSocket 信令服务 + 内置 Web 管理后台
- **UDP `60101` / `60102`**（IPv4 + IPv6 双栈）：双端口 RFC 5389 STUN 服务（`XOR-MAPPED-ADDRESS` + `MAPPED-ADDRESS`），供 UDP P2P 打洞、对称 NAT 端口增量检测与 WebRTC ICE 使用
- **TCP `60103`**：TCP P2P 公网端口反射服务

## 3. REST & WebSocket 信令接口
- `GET /api/health` — 服务健康状态与 STUN/子网配置
- `POST /api/register` — 注册账号（`username`, `password`）
- `POST /api/login` — 登录获取 Bearer Token
- `POST /api/device/bind` — 绑定设备（`device_id`, `device_name`, `platform`, `public_key`），自动分配并持久化 `10.1.16.1~254`
- `GET /api/devices` — 查询当前账号下的绑定设备列表
- `DELETE /api/devices/{device_id}` — 解绑设备并回收虚拟 IP
- `GET /ws?token=<token>&device_id=<device_id>` — WebSocket 实时信令通道

## 4. 加密与 UDP 线协议（IPv6 直连 & UDP P2P 共用）
- 密钥协商：设备启动生成持久化 **X25519** 密钥对（32 字节），公钥 Base64 上报服务端。
- 方向密钥派生（发送方 `A` -> 接收方 `B`）：
  `txKey = SHA256("directmesh-v1-key" || X25519(privA, pubB) || rawID(A) || rawID(B))`
- 报文格式（MTU = `1280`）：
  - Header (29 bytes, 作为 AEAD AAD)：
    - `[0]` Type: `0x01` PROBE_PING, `0x02` PROBE_PONG, `0x03` DATA(IPv4), `0x04` KEEPALIVE, `0x05` KEEPALIVE_ACK
    - `[1..16]` Sender Device ID (16 raw bytes)
    - `[17..28]` Nonce (12 bytes: 4-byte random prefix + 8-byte big-endian counter)
  - Ciphertext (`[29..]`): `ChaCha20-Poly1305(key=txKey, nonce, plaintext, aad=header)`

## 5. WebRTC DataChannel 线协议
- 发起角色确定：字典序较小的 `device_id` 作为 Offerer，较大者作为 Answerer。
- DataChannel：`label = "directmesh-tun"`, `ordered = false`, `maxRetransmits = 0`（无序不可靠模式，避免 TCP-over-TCP 队头阻塞）。
- 直连约束：仅配置服务端下发的 `stun:<your-server-host>:60101` / `:60102`，发送与接收侧均过滤并丢弃任何包含 `typ relay` 的 ICE Candidate。
- 载荷格式：`[0]` Type (`0x03` DATA, `0x04` KEEPALIVE, `0x05` KEEPALIVE_ACK) + `[1..]` Payload。
