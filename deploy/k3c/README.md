# AirMon 部署到斐讯 K3C / OpenWrt（MIPS）指南

将 `airmon-linux-mips` 部署到 OpenWrt 路由器上，可作为 **24 小时纯内存镜像 + 电脑离线接管节点**：

- **零 Flash 写入磨损**：示例配置默认 `"data_dir": "/tmp/airmon-data"`（OpenWrt 的 `/tmp` 位于内存 `ramfs`），运行期间**完全不写路由器闪存**。
- **极低内存占用**：配合 `GOMEMLIMIT=24MiB GOGC=50`，实测物理内存 `VmRSS` 仅 **~3–8 MB**。
- **24 小时 5 秒高清镜像（仅 ~405 KB）**：
  - 电脑在线时：路由器处于 `edge_standby`，直接通过电脑每 10 秒发来的心跳同步最新 5 秒点，自己不额外轮询传感器；
  - 电脑关机/休眠超过 20 秒（或正常退出秒级交接）：路由器切换为 `edge_takeover` 接管 5 秒采集，暂存到 `/tmp/airmon-data`；
  - 电脑再次上线：`fsync` 落盘确认后，路由器自动清理离线未同步标记，并将已同步镜像裁回最近 24 小时。

---

## 1. 检查路由器架构与剩余空间

```sh
ssh root@192.168.1.1
uname -m
df -k
free
```
- 确认架构为 `mips`（若为 Big-Endian MIPS 软浮点如 K3C GRX350，可直接使用 Release 中的 `airmon-linux-mips`）。
- 确认 `/overlay` 剩余空间足够写入约 7.3 MB（UBIFS 压缩后实际占 ~4.1 MB）及 `/tmp` 有数 MB 以上空闲内存。

## 2. 上传程序、配置与启动脚本

在电脑终端执行（将 `192.168.1.1` 替换为你的路由器 IP）：

```powershell
ssh root@192.168.1.1 "mkdir -p /root/airmon /tmp/airmon-data"
scp dist/airmon-linux-mips root@192.168.1.1:/root/airmon/airmon
scp deploy/k3c/config.k3c.example.json root@192.168.1.1:/root/airmon/config.json
scp deploy/k3c/airmon.init root@192.168.1.1:/etc/init.d/airmon
```

编辑路由器上的 `/root/airmon/config.json`，把 `"device_host"` 改为你大金传感器的局域网 IP（例如 `"192.168.1.100"`），保存即可；其余 `sync` 参数保持默认 `role: "edge"` 即可。

*(提示：如果电脑端已打开看板 `⚙ 设置`，把电脑端的 `对端地址` 设为 `http://<路由器IP>:8090`，即可由电脑自动向路由器发心跳和拉取离线数据，路由器无需知道电脑 IP。)*

## 3. 赋权并启用开机自启

```sh
ssh root@192.168.1.1 "chmod +x /root/airmon/airmon /etc/init.d/airmon && sed -i 's/\r$//' /etc/init.d/airmon && /etc/init.d/airmon enable && /etc/init.d/airmon start"
```

## 4. 验证运行

```sh
ssh root@192.168.1.1 "ps | grep airmon; free"
```
在局域网手机或电脑浏览器打开 **`http://<路由器IP>:8090/`**，顶部状态徽章会显示 `K3C 待机镜像 · 同步电脑 5s`（或电脑离线时显示 `K3C 接管采集中(5s)`）。
