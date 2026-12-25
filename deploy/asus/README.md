# AirMon 部署到华硕路由器（ASUSWRT / 梅林 ARMv7）指南

将 `airmon-linux-armv7` 部署到华硕 ARM 系列路由器（如 **TUF-AX5400、RT-AX86U、RT-AC86U、RT-AX58U、RT-AX82U、RT-AC68U** 等），作为 **24 小时纯内存镜像 + 电脑离线接管节点**：

- **零 Flash 写入磨损**：示例配置默认 `"data_dir": "/tmp/airmon-data"`（ASUSWRT 的 `/tmp` 位于内存 `tmpfs`），程序本体与配置放在 `/jffs/airmon/`，日常采集**完全不写路由器闪存**。
- **极低内存占用**：配合 `GOMEMLIMIT=32MiB GOGC=50`，实测物理内存 `VmRSS` 通常在 **5–12 MB**。
- **原生 `cru` 进程保活 + 梅林/原厂双适配**：附带 `/jffs/airmon/airmon.sh` 统一管理脚本，内建每分钟 `cru` 守护，兼容 **Asuswrt-Merlin（梅林）** 的 `/jffs/scripts/services-start` 以及 **官方原厂固件（Stock ASUSWRT）** 的 USB `.asusrouter` 钩子。

---

## 1. 在路由器后台开启 SSH 并检查架构

1. 登录华硕路由器后台 → **系统管理** → **系统设置**：
   - **Enable SSH**：选 `LAN only`（若使用自定义 SSH 端口或非 `root` 管理员用户名，请以实际账号为准，华硕固件通常用后台管理员用户名登录）。
   - 如果使用 **梅林（Asuswrt-Merlin）** 固件，顺便打开 **Enable JFFS custom scripts and configs = Yes** 并应用。
2. SSH 连入路由器检查架构与空间：

```sh
ssh <管理员用户名>@192.168.50.1
uname -m
df -k /jffs /tmp
```

- 确认 `uname -m` 为 `armv7l`（或支持 32-bit `armv7l` 用户态的 Broadcom HND 平台），且 `/jffs` 至少有 **10 MB** 空闲空间。

---

## 2. 上传程序、配置与管理脚本

在电脑终端执行（将 `<USER>` 和 `192.168.50.1` 替换为你的 SSH 用户名和路由器 IP）：

```powershell
ssh <USER>@192.168.50.1 "mkdir -p /jffs/airmon /jffs/scripts /tmp/airmon-data"
scp dist/airmon-linux-armv7 <USER>@192.168.50.1:/jffs/airmon/airmon
scp deploy/asus/config.asus.example.json <USER>@192.168.50.1:/jffs/airmon/config.json
scp deploy/asus/airmon.sh <USER>@192.168.50.1:/jffs/airmon/airmon.sh
scp deploy/asus/services-start <USER>@192.168.50.1:/jffs/scripts/services-start
```

1. 登录路由器修改 `/jffs/airmon/config.json`，把 `"device_host"` 改为大金传感器在华硕下的局域网 IP（建议在 **LAN → DHCP 服务器** 给传感器绑定静态 IP，例如 `192.168.50.100`）。
2. 清理 CRLF 换行（如从 Windows 上传）并赋权启动：

```sh
ssh <USER>@192.168.50.1 "sed -i 's/\r$//' /jffs/airmon/airmon.sh /jffs/scripts/services-start && chmod +x /jffs/airmon/airmon /jffs/airmon/airmon.sh /jffs/scripts/services-start && /jffs/airmon/airmon.sh start"
```

---

## 3. 开机自启说明（梅林 vs 华硕官方原厂固件）

华硕路由器分为两种固件底座，行为不同：

| 固件类型 | 重启后开机自启方式 | 说明 |
| :--- | :--- | :--- |
| **Asuswrt-Merlin / 改版梅林** | **免 U 盘原生自启** | 已通过 `/jffs/scripts/services-start` 配置，确认 Web 后台已打开 **Enable JFFS custom scripts and configs**（或执行 `nvram set jffs2_scripts=1 && nvram commit`）。 |
| **华硕官方原厂固件（如 386/388 官方版）** | **方法 A（推荐）：USB `.asusrouter`**<br>**方法 B：手动/SSH 拉起** | 官方原厂固件处于安全策略**不执行** `/jffs/scripts/services-start`；但`/jffs/airmon` 里的文件与二进制**重启不丢失**。<br>若需要断电重启后也全自动启动：插一个任意 U 盘到路由器 USB 口，把 `deploy/asus/asusrouter` 重命名为 `.asusrouter` 放到 U 盘根目录（官方 `/sbin/rc` 原生会在挂载 USB 时自动执行）；或不插 U 盘直接常驻运行 + `cru` 每分钟保活，仅路由器整机重启后执行一次 `ssh <USER>@192.168.50.1 "/jffs/airmon/airmon.sh start"`。 |

---

## 4. 联动电脑端 Hub 与状态验证

1. 在路由器上检查运行状态与内存：
   ```sh
   ssh <USER>@192.168.50.1 "/jffs/airmon/airmon.sh status"
   ```
   正常会输出类似：`running pid=12345 VmRSS=6840 kB tmp_data=0KB`。
2. 在电脑打开 AirMon 看板 **`http://127.0.0.1:8090/`** → 右上角 **`⚙ 设置`**：
   - **设备 IP** 设为大金传感器新 IP；
   - **角色** 设为 **`hub`**；
   - **对端地址** 设为 **`http://192.168.50.1:8090`**（你的华硕路由器 LAN IP）并保存。
3. 等待约 15 秒后，打开路由器看板 **`http://192.168.50.1:8090/`**，顶部会显示 **`路由器待机镜像 · 同步电脑 5s`**（电脑关机超过 20 秒自动切为 **`路由器接管采集中(5s)`**）。
