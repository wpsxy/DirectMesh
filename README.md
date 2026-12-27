# DirectMesh — 跨平台纯直连虚拟组网工具（Windows / Linux / Android）

> **★ 版权与免费声明：本软件完全免费 可以自由复制传播，版权归原作者所有。**
> **联系邮箱：wpsxy800@gmail.com**

---

## 一、软件简介

**DirectMesh** 是一款类似 Tailscale 的轻量级跨平台点对点虚拟局域网（Mesh VPN）工具，支持 **Windows、Linux（x86_64 / ARM64）、Android** 三端互通。

- **固定虚拟网段**：同一账号下的设备自动分配并持久化固定虚拟 IP（`10.1.16.1` ~ `10.1.16.254`），支持多端互访远程桌面、SSH、文件共享、局域网联机、NAS 与内网服务。
- **端到端加密**：采用 **X25519 密钥协商 + ChaCha20-Poly1305 AEAD** 端到端加密，并具备源 IP 防伪造校验。
- **纯直连、零中继（6 路并发直连竞速）**：
  1. **IPv6 直连**（最高优先级）
  2. **UPnP / NAT-PMP 网关自动端口映射直连**
  3. **UDP P2P 标准打洞**
  4. **对称 NAT 端口预测 + 生日攻击打洞**（穿透手机 4G/5G 等对称 NAT）
  5. **TCP P2P 同时打开打洞（RFC 5382）**（突破禁用/限速 UDP 的公司与校园网）
  6. **WebRTC DataChannel 直连**（严格禁用 TURN 中继）
  - **严格失败宣告**：若 6 种直连方式均无法打通，软件将明确宣告“连接失败”并显示 6 路诊断详情，**绝不中继转发任何用户流量**。
- **账号管理与按应用分流控制**：支持注册/登录/随时切换账号；Windows 与 Android 均内置 **应用分流控制列表**（自动降低虚拟网卡跃点数杜绝抢占默认网络，支持 **智能默认 / 白名单（仅选定应用走 DM）/ 黑名单（选定应用强制直连）** 三模式随时热切换）。

---

## 二、各平台安装与使用说明

### 1. Windows 平台（推荐安装版，支持 Windows 系统服务未登录自动组网）
- **安装版（推荐）**：双击运行 `Windows-Installer/DirectMesh-Setup.exe`
  - 默认勾选 **注册为 Windows 系统服务（`DirectMeshService`，`LocalSystem` 权限）**：电脑或 Windows Server 重启后停在登录界面、**无需登录任何操作系统账户**也会自动在后台拉起虚拟网卡并完成 6 路直连组网，直接可用远程桌面（`mstsc 10.1.16.x`）连入；
  - 配置文件统一保存在 `C:\ProgramData\DirectMesh\config.json`（老版本升级自动迁移原账号与虚拟 IP）；
  - 打开桌面 `DirectMesh` 图形界面会自动对接后台服务，关闭或退出图形界面也不会中断后台组网；
  - 卸载可在 **控制面板 → 卸载程序** 或开始菜单 **卸载 DirectMesh** 中一键完成（自动停止并移除系统服务）。
- **免安装便携版**：直接双击运行 `Windows-Portable/DirectMesh.exe`（单文件独立版；界面右上角可随时一键勾选/取消 **`系统服务自启(未登录可用)`**，也支持命令行 `DirectMesh.exe --install-service` / `--uninstall-service`）。
- **使用方法**：
  1. 首次打开点击 **注册新账号**，填写设备名、账号和密码即可自动分配 `10.1.16.x`。
  2. 点击关闭窗口会最小化到右下角系统托盘，右键托盘图标可快速启停、复制虚拟 IP、关闭界面（服务保持后台组网）或停止服务退出。

### 2. Linux 平台（支持 Ubuntu / Debian / CentOS / Rocky / Arch / ARM64，开机自启）
提供两种安装方式，均会自动配置 `systemd` 服务（`directmesh.service`）实现 **开机自动启动与自动组网**：

- **方式 A：Debian / Ubuntu 使用 `.deb` 安装包（最简便）**
  ```bash
  sudo dpkg -i Linux/DirectMesh-Linux-amd64.deb   # x86_64 电脑/服务器
  # ARM64 设备（树莓派/ARM 服务器）使用：
  # sudo dpkg -i Linux/DirectMesh-Linux-arm64.deb
  ```
- **方式 B：全发行版通用压缩包（`.tar.gz`）**
  ```bash
  tar -xzf Linux/DirectMesh-Linux-Universal.tar.gz
  cd DirectMesh-Linux
  sudo bash install.sh
  ```
- **登录与管理**：
  - **带桌面环境**：打开浏览器访问 `http://127.0.0.1:18620`（或点击应用菜单中的 **DirectMesh 虚拟组网**），注册/登录即可自动启动。
  - **纯命令行服务器**：
    ```bash
    # 首次注册并绑定（已有账号去掉 --register）
    sudo directmesh --register --login-user 你的账号 --login-pass 你的密码 --device-name MyLinux
    sudo systemctl restart directmesh
    systemctl status directmesh
    ```
- **卸载**：
  - `.deb` 安装：`sudo dpkg -r directmesh`
  - 脚本安装：`sudo bash uninstall.sh`

### 3. Android 平台
- 安装 `Android/DirectMesh-Android.apk`。
- 打开 App，输入与电脑相同的账号密码登录并绑定（自动分配另一个 `10.1.16.y`）。
- 同意系统弹出的 VPN 权限授权后，即自动与同账号 Windows / Linux 节点进行 6 路直连竞速，连通后可直接访问 `10.1.16.x`。

---

## 三、常见问题与联系方式

- **为什么某个节点提示“连接失败”？**
  本软件坚持纯直连、零中继。若双端同时处于严格随机端口分配的对称型 NAT 或防火墙阻断了一切直连入站，则 6 路均无法握手，按设计会明确宣告连接失败。建议在路由器开启 IPv6 或 UPnP 功能可大幅提升直连率。
- **联系与反馈邮箱**：`wpsxy800@gmail.com`
- **版权声明**：**本软件完全免费 可以自由复制传播，版权归原作者所有。**

---

## 四、仓库结构与自建部署 / 从源码编译

### 目录结构
- `server/` — 信令控制、双端口双栈 STUN 与 TCP 反射服务端（Go）
- `windows/` — Windows / Linux 共用的 6 路并发直连核心引擎与 Web 管理界面（Go）
- `windows-gui/` — Windows 原生 WPF 桌面客户端（.NET）
- `windows-installer/` — Windows 一键安装/卸载程序（支持任务计划开机自启）
- `linux/` — Linux `systemd` 服务与安装/卸载脚本
- `android/` — Android 原生 VPN 客户端（Kotlin + WebRTC）
- `docs/` — 通信协议与架构文档（`docs/PROTOCOL.md`）

### 自建服务端启动示例
```bash
cd server
go build -o directmesh-server .
./directmesh-server \
  -public-ipv4 <你的服务器公网IPv4> \
  -public-ipv6 <你的服务器公网IPv6，可选> \
  -http-port 60100 \
  -stun-port 60101 \
  -stun-port2 60102 \
  -tcp-reflect-port 60103
```
需在服务器防火墙放行：`TCP 60100`、`UDP 60101`、`UDP 60102`、`TCP 60103`。

### 客户端编译期注入默认服务器地址
开源源码中不包含硬编码公网服务器地址，自建部署时可在编译期或运行期指定：
- **Go 核心（Windows / Linux）**：
  ```bash
  cd windows
  go build -ldflags "-X main.DefaultControlServerURL=http://<你的服务器>:60100" -o directmesh .
  ```
  或在运行期设置环境变量 `DIRECTMESH_SERVER_URL=http://<你的服务器>:60100`。
- **Android 客户端**：
  ```bash
  cd android
  ./gradlew assembleRelease -PDIRECTMESH_SERVER_URL=http://<你的服务器>:60100
  ```
- **普通用户直接下载成品**：请前往本仓库右侧 **Releases** 页面下载已打包好的 Windows 安装版/便携版、Linux `.deb`/`.tar.gz` 及 Android `.apk`。
