#!/usr/bin/env bash
set -e

echo "================================================================"
echo "  DirectMesh Linux 安装程序（支持开机自动启动）"
echo "  ★ 本软件完全免费 可以自由复制传播，版权归原作者所有"
echo "  联系邮箱：wpsxy800@gmail.com"
echo "================================================================"

if [ "$(id -u)" -ne 0 ]; then
  echo "请使用 root 或 sudo 运行安装脚本：sudo bash install.sh"
  exit 1
fi

ARCH=$(uname -m)
SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
case "$ARCH" in
  x86_64|amd64) BIN_NAME="directmesh-linux-amd64" ;;
  aarch64|arm64) BIN_NAME="directmesh-linux-arm64" ;;
  *) echo "暂不支持的 CPU 架构: $ARCH"; exit 1 ;;
esac

if [ ! -f "$SCRIPT_DIR/$BIN_NAME" ]; then
  echo "未找到二进制文件: $SCRIPT_DIR/$BIN_NAME"
  exit 1
fi

mkdir -p /usr/local/bin /etc/directmesh
install -m 0755 "$SCRIPT_DIR/$BIN_NAME" /usr/local/bin/directmesh
install -m 0644 "$SCRIPT_DIR/directmesh.service" /etc/systemd/system/directmesh.service

if [ -d /usr/share/applications ]; then
  install -m 0644 "$SCRIPT_DIR/directmesh.desktop" /usr/share/applications/directmesh.desktop
fi

# Enable & start systemd service for automatic boot startup
systemctl daemon-reload
systemctl enable --now directmesh.service

echo ""
echo "✔ DirectMesh 安装成功并已配置开机自动启动！"
echo "  1. 桌面端打开浏览器访问：http://127.0.0.1:18620 进行注册/登录与管理"
echo "  2. 无桌面服务器可直接命令行登录绑定："
echo "     sudo directmesh --login-user 你的账号 --login-pass 你的密码"
echo "     sudo systemctl restart directmesh"
echo "  3. 查看运行状态：systemctl status directmesh"
echo "  4. 卸载命令：sudo bash uninstall.sh"
echo ""
echo "★ 本软件完全免费 可以自由复制传播，版权归原作者所有 | 联系邮箱：wpsxy800@gmail.com"
