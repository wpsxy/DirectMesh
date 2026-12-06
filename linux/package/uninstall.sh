#!/usr/bin/env bash
set -e

if [ "$(id -u)" -ne 0 ]; then
  echo "请使用 root 或 sudo 运行卸载脚本：sudo bash uninstall.sh"
  exit 1
fi

systemctl disable --now directmesh.service 2>/dev/null || true
rm -f /etc/systemd/system/directmesh.service
rm -f /usr/local/bin/directmesh
rm -f /usr/share/applications/directmesh.desktop
systemctl daemon-reload

echo "✔ DirectMesh 已卸载（配置文件保留在 /etc/directmesh/config.json，如需彻底清理请手动删除）。"
