# AirMon — 大金空气传感器二代低资源监控与主备统计客户端

专为刷入 [`iotcloud-community-firmware`](https://github.com/phicomm-io/iotcloud-community-firmware)（`v1.0.0` MessagePack HTTP API）的**大金空气传感器二代（`BRY88AB151K` / `BRY88AA151K`）**打造。

**100% Go 标准库零外部依赖**静态编译，单文件即可运行（无数据库、无 Python/Node、无外网 CDN 依赖），支持 **Windows 桌面托盘端** 与 **OpenWrt / MIPS 路由器端（如斐讯 K3C）** 协同工作。

---

## 核心特性

- **极低资源占用**：
  - Windows 端常驻工作集约 **15–23 MB**（Go 堆内存 ~1 MB），原生 Win32 托盘，无黑框。
  - OpenWrt MIPS 路由器端 `VmRSS` 约 **3–8 MB**，不写或极低频写盘，保护路由器 NAND Flash。
- **全时 5 秒高精度采集 + 分钟聚合索引**：
  - 默认每 **5 秒**轮询传感器一次，以紧凑的 24 字节 LittleEndian 二进制（`YYYY-MM-DD.rawbin`）全量保存原始采样点（1 年约 148 MB）；
  - 同时自动按 1 分钟聚合出 `均值 / 最大 / 最小`（52 字节/分钟，`YYYY-MM.airbin`），保证查询 7 天 / 30 天 / 全年统计毫秒级响应。
- **电脑 + 路由器主备高可用（Active-Standby）与零 Flash 磨损**：
  - **电脑在线时（`hub_active`）**：由电脑负责每 5 秒轮询传感器并永久落盘，每 10 秒向路由器发一次心跳租约，同时把最新 5 秒点镜像给路由器（`edge_standby`），路由器**无需轮询传感器**。
  - **电脑关机 / 休眠时（`edge_takeover`）**：正常退出发送 `/api/ha/goodbye` 1 秒内无缝交接，意外断电/休眠超过 20 秒租约自动接管；路由器将数据暂存在 `/tmp` 纯内存盘（**0 Flash 写入**）。
  - **电脑重新上线后**：自动从路由器拉取离线期间的未同步 5 秒原始点、`fsync` 落盘并归并分钟索引后发回 ACK，路由器自动将已同步内存镜像裁剪回最近 **24 小时**（~405 KB）。若路由器曾断电重启，电脑也会自动补推近 24 小时数据。
- **零依赖单页 Web 看板（手机/电脑通用）**：
  - 支持 `近 15 分钟` / `近 2 小时 (5秒)` / `24 小时` / `7 天` / `30 天` / `全部` / `自定义日期`。
  - **固定窗口比例尺**、**鼠标左键拖选放大**、**`HH:MM:SS` 悬停准星**、**断电/离线自动断线留白**、整数指标（CO₂ / PM2.5 / PM10 / TVOC）自动整数纵轴刻度。
  - **区间统计与舒适度**：均值 / 最高及发生时刻 / 最低及发生时刻、超标累计时长/占比/连续次数、Magnus-Tetens 露点温度与温湿度舒适度占比、0–23 点分时规律柱状图。
- **原生 Windows 系统托盘**：
  - 动态彩色圆点图标（绿=优/良、黄=注意、红=超标、灰=离线），悬停直显温湿度 / CO₂ / PM2.5 / TVOC；
  - 右键菜单支持打开看板、一键勾选 `开机自启`（写入 `HKCU\...\Run`）、`立即保存数据`、`立即同步`、`退出`。

---

## 主备协同架构

```mermaid
flowchart LR
    S["大金传感器二代<br/>(HTTP MessagePack API)"]
    PC["Windows PC (Hub 主采)<br/>硬盘永久存储 .rawbin + .airbin<br/>桌面托盘 + 全量看板 :8090"]
    R["OpenWrt 路由器 (Edge 备采/镜像)<br/>/tmp 纯内存 24h 镜像 (~405 KB)<br/>24h 局域网看板 :8090"]

    PC -- "1. 在线时 5s 轮询" --> S
    PC -- "2. 每 10s 心跳租约 + 5s 点镜像<br/>(PC 正常退出发 goodbye 1s 交接)" --> R
    R -. "3. PC 离线 >20s 接管 5s 轮询<br/>(暂存 /tmp 内存)" .-> S
    PC -- "4. PC 上线拉取未同步点并 fsync<br/>ACK 后路由器裁回 24h" --> R
```

> 所有控制与同步连接均由 **PC 主动发起 → 路由器**（单向连接固定路由器 IP），天然避开 Windows 防火墙拦截入站或电脑 DHCP 换 IP 的问题。

---

## 快速开始（从 GitHub Releases 下载）

前往本仓库 **[Releases](https://github.com/ReverieBizarre/daikin-airmon/releases)** 下载对应平台的静态单文件：
- Windows 64 位：`airmon-windows-amd64.exe`
- OpenWrt MIPS（软浮点，如斐讯 K3C / GRX350）：`airmon-linux-mips`

### 1. Windows 单机 / 主端运行
1. 将 `airmon-windows-amd64.exe` 放到任意目录（例如 `D:\airmon\`），双击运行（无黑框，会在同目录自动生成 `config.json` 与 `data\`）。
2. 首次运行可在浏览器打开 **http://127.0.0.1:8090/** ，点右上角 **`⚙ 设置`**：
   - 填写你的大金传感器局域网 IP（如 `192.168.1.100`）；
   - 如配合路由器主备，将 `对端地址` 填为路由器地址（如 `http://192.168.1.1:8090`），角色保持 `hub`。
3. 右键右下角托盘图标，可随时勾选 **`开机自启`**。
4. 如需用手机在同一 Wi-Fi 下访问电脑看板 `http://<电脑IP>:8090/`，在管理员 PowerShell 中放行一次端口即可：
   ```powershell
   New-NetFirewallRule -DisplayName "AirMon 8090" -Direction Inbound -Protocol TCP -LocalPort 8090 -Action Allow
   ```

### 2. OpenWrt / K3C 路由器备采端部署
详见 **[deploy/k3c/README.md](deploy/k3c/README.md)**（默认将 `data_dir` 设为 `/tmp/airmon-data` 纯内存目录，完全不磨损路由器 Flash，附带 `procd` 开机自启脚本）。

---

## 从源码编译

需要 **Go 1.24+**（无需 CGO，无需任何第三方 Go 模块）：

```powershell
git clone https://github.com/ReverieBizarre/daikin-airmon.git
cd daikin-airmon
.\scripts\build.ps1
```

或在 Linux / macOS 下手动编译：
```sh
go test -v ./...
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags="-H=windowsgui -s -w" -o dist/airmon-windows-amd64.exe ./cmd/airmon
CGO_ENABLED=0 GOOS=linux GOARCH=mips GOMIPS=softfloat go build -trimpath -ldflags="-s -w" -o dist/airmon-linux-mips ./cmd/airmon
```

---

## 目录结构与技术细节

```text
├── cmd/airmon/main.go             # 程序入口、5s 轮询调度与平滑退出
├── internal/
│   ├── config/config.go           # 线程安全 JSON 配置与原子写入
│   ├── msgpack/                   # 纯 Go MessagePack 编解码器
│   ├── device/                    # 大金 /api/v1/command 客户端与 /24 网段按 device_id 重寻
│   ├── storage/                   # 24B 原始点 (.rawbin) + 52B 分钟聚合 (.airbin) + 同步裁剪
│   ├── syncer/                    # HA 心跳租约、5s 镜像、断网接管与 24h 补传
│   ├── stats/                     # 露点、温湿度舒适度、超标时长与 0-23 分时分析
│   ├── server/                    # HTTP 服务、gzip 中间件与 REST/同步接口
│   ├── web/static/index.html      # 内嵌零依赖响应式中文看板
│   └── tray/                      # 纯 Go Win32 系统托盘 + 非 Windows 信号处理桩
├── deploy/k3c/                    # OpenWrt procd 启动脚本与纯内存模式示例配置
└── scripts/build.ps1              # 单测与双端交叉编译脚本
```

### 存储格式（全平台统一 LittleEndian）
- **原始点文件 `YYYY-MM-DD.rawbin`**（Magic `AM02`，每条 **24 字节**）：存精确时间戳、有效位掩码、RSSI、未同步标记及 7 项传感器的定标整数。
- **分钟聚合文件 `YYYY-MM.airbin`**（Magic `AM01`，每条 **52 字节**）：存每分钟采样数与 7 项指标的 `avg / min / max`。

### 主要 HTTP 接口
| 方法与路径 | 说明 |
| :--- | :--- |
| `GET /` | 响应式空气质量监控网页看板 |
| `GET /api/live` | 最新实时读数、舒适度/露点评价、HA 主备状态、内存/磁盘占用 |
| `GET /api/series?range=15m\|2h\|24h\|7d\|30d\|all` | 曲线序列（`<=3h` 自动返回 5s 原始点并向前拼接分钟归档） |
| `GET /api/stats?range=...` | 区间均值/极值时刻、超标统计与 0–23 点分时画像 |
| `GET/POST /api/config` | 读取或热更新设备 IP、采集间隔、阈值与主备同步参数 |
| `POST /api/ha/heartbeat` / `goodbye` / `backfill` | Hub → Edge 心跳续租镜像、下线即时交接与 24h 补传 |
| `GET /api/sync/export_raw` & `POST /api/sync/ack_raw` | 拉取 Edge 离线未同步 5s 点并在 `fsync` 后裁剪 Edge 缓存 |

---

## License

[MIT](LICENSE)
