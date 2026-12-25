# AirMon — 大金空气传感器二代低资源监控与主备统计客户端

专为**大金空气传感器二代（`BRY88AB151K` / `BRY88AA151K`）**打造的全链路本地化方案：从**免拆机无线刷入开源固件**，到 **5 秒高精度采集、桌面托盘监控与 OpenWrt 路由器主备协同**一条龙搞定，无需大金中央空调或官方网关，全部数据本地可控。

- **100% Go 标准库零外部依赖**：静态单文件运行（无数据库、无 Python/Node、无外网 CDN），Windows 端常驻内存约 **15–23 MB**，路由器端（OpenWrt MIPS / 华硕 ARMv7）`VmRSS` 约 **3–12 MB**。
- **全时 5 秒高精度 + 分钟聚合**：每 5 秒轮询一次，24 字节紧凑原始点（`YYYY-MM-DD.rawbin`，1 年约 148 MB）+ 52 字节/分钟聚合索引（`YYYY-MM.airbin`）。
- **电脑 + 路由器主备协同（零 Flash 磨损）**：电脑在线主采并每 10 秒同步给路由器 `/tmp` 纯内存 24h 镜像；电脑关机超过 20 秒路由器自动接管；电脑上线自动拉取离线点 `fsync` 落盘并通知路由器裁回 24 小时。

---

## 目录

1. [第一部分：大金二代免拆机无线刷机与配网（一条龙）](#第一部分大金二代免拆机无线刷机与配网一条龙)
2. [第二部分：主备协同架构与网页看板特性](#第二部分主备协同架构与网页看板特性)
3. [第三部分：运行 AirMon 客户端（Windows + 路由器）](#第三部分运行-airmon-客户端windows--路由器)
4. [从源码编译 & 技术细节](#从源码编译--技术细节)

---

## 第一部分：大金二代免拆机无线刷机与配网（一条龙）

如果你的传感器还是原厂「金制空气」固件，只需一台带 Wi-Fi 的电脑，**不用拆外壳、不用买 USB-TTL 烧录器、不用焊线**，通过大金原厂自带的本地 TCP OTA 通道（`192.168.4.1:8555`）即可无线刷入 [`phicomm-io/iotcloud-community-firmware`](https://github.com/phicomm-io/iotcloud-community-firmware) 社区固件。

> **动手前必读**：
> - 免拆机无法提前备份原厂 4MB Flash；进入原厂 OTA 模式即会擦除备用槽，**传输和校验完成前切勿断电**。
> - 本方法适用于仍运行原厂固件的 **BRY88AA151K / BRY88AB151K**（大金二代，内部自动识别 `PM2005` / `PM2105` 与可选甲醛模块）。

### 第 1 步：联网下载刷机工具与固件镜像

在电脑还能正常上网时（需要 Python 3，纯标准库即可，无需装第三方包），新建一个目录并下载这 3 个文件：

1. 发送脚本：[`daikin_stock_ota.py`](https://raw.githubusercontent.com/phicomm-io/iotcloud-community-firmware/main/docs/public/assets/tools/daikin-stock-ota/daikin_stock_ota.py)
2. 社区原生 OTA 镜像 & 校验清单：前往 [`iotcloud-community-firmware` Releases](https://github.com/phicomm-io/iotcloud-community-firmware/releases) 下载对应版本的：
   - **`daikin_BRY88AX151K.ota.bin.raw`**（注意：原厂槽位限制 **1.5 MiB**，首次无线迁移**必须用 `.ota.bin.raw`**，不要下载 `.all.bin`、`.ota.bin.signed` 或 `-hub` 变体）
   - 同版本的 **`SHA256SUMS-daikin-full`**

先在终端校验镜像完整性（将 `<SHA256>` 替换为 `SHA256SUMS-daikin-full` 中 `daikin_BRY88AX151K.ota.bin.raw` 对应的 64 位哈希）：

```sh
python3 daikin_stock_ota.py daikin_BRY88AX151K.ota.bin.raw --sha256 <SHA256> --check-only
```

### 第 2 步：捅背面 RESET 孔触发原厂 OTA 热点

1. 给传感器正常插电开机，等待几秒启动完成。
2. 用回形针 / 取卡针轻按机身背面的 **`RESET`** 小孔内按钮，连续执行 **3 次**：
   - 按住约 **3 秒**（2～5 秒之间）→ 松开约 **0.5 秒**
   - 再按住约 **3 秒** → 松开约 **0.5 秒**
   - 再按住约 **3 秒** → 松开
   *(注意：每次按压不要超过 5 秒，松开间隔不要超过 2 秒，不要 3 次合成一次长按。)*

### 第 3 步：电脑连接大金原厂热点并探测版本标签

1. 在电脑 Wi-Fi 列表连接以 **`daikin!`** 开头的热点（例如 `daikin!xxxxxxxx`），默认密码 **`12345678`**。*(此时电脑暂时断网属于正常现象，保持连接不要自动切回家里 Wi-Fi。)*
2. 原厂只接受**高于当前版本**的准入标签，先执行 0 字节安全握手探测（不会写入数据）：

```sh
python3 daikin_stock_ota.py --probe-versions SV.02.00.01.16 SV.02.00.01.32
```

输出会类似下面这样，记住 **`首个接受标签`**（例如 `SV.02.00.01.21`）：
```text
观察结果：
  最高明确拒绝标签：SV.02.00.01.20
  首个接受标签：SV.02.00.01.21
```

### 第 4 步：无线刷入社区固件

把命令中的 `SV.02.00.01.21` 替换成你实测得到的 **首个接受标签**，运行推送：

```sh
python3 daikin_stock_ota.py daikin_BRY88AX151K.ota.bin.raw --sha256 <SHA256> --version SV.02.00.01.21
```

等待进度走到 `100%` 并看到 **`Final response: b'OK'`** 后，传感器会自动重启（保持通电，不要拔电源）。

### 第 5 步：连接新热点配网并接入家里 Wi-Fi

1. 等待约 5～10 秒重启完成，手机或电脑搜索并连接开放热点 **`BRY88AX151K-AP-<MAC末六位大写>`**（无密码）。
2. 浏览器打开 **`http://192.168.0.1/`**，在网络设置中选择你家的 **2.4GHz Wi-Fi** 名称并输入密码保存。
3. 传感器连上家里路由器后，在路由器后台记下它分到的局域网 IP（建议绑定静态 DHCP IP，如 `192.168.1.100`）。此后：
   - 浏览器直接访问该 IP 即可看实时数据；
   - 传感器会自动支持 AirMon 所需的 `/api/v1/command`（MessagePack）接口。
   *(注：刚通电前 ~3 分钟为 CO₂ 模块 CM1106 预热阶段，预热结束后自动出有效读数；后续固件日常升级请在设备网页上传 `.ota.bin.signed`。)*

---

## 第二部分：主备协同架构与网页看板特性

```mermaid
flowchart LR
    S["大金传感器二代<br/>(HTTP MessagePack API)"]
    PC["Windows PC (Hub 主采)<br/>硬盘永久存储 .rawbin + .airbin<br/>桌面托盘 + 全量看板 :8090"]
    R["路由器 Edge (OpenWrt / 华硕 ARMv7)<br/>/tmp 纯内存 24h 镜像 (~405 KB)<br/>24h 局域网看板 :8090"]

    PC -- "1. 在线时 5s 轮询" --> S
    PC -- "2. 每 10s 心跳租约 + 5s 点镜像<br/>(PC 正常退出发 goodbye 1s 交接)" --> R
    R -. "3. PC 离线 >20s 接管 5s 轮询<br/>(暂存 /tmp 内存)" .-> S
    PC -- "4. PC 上线拉取未同步点并 fsync<br/>ACK 后路由器裁回 24h" --> R
```

> 所有控制与同步连接均由 **PC 主动发起 → 路由器**（单向连接固定路由器 IP），天然避开 Windows 防火墙拦截入站或电脑 DHCP 换 IP 的问题。

### 看板与托盘亮点
- **多时间窗口与交互**：`近 15 分钟` / `近 2 小时 (5秒)` / `24 小时` / `7 天` / `30 天` / `全部` / `自定义日期`；固定窗口比例尺、鼠标左键拖选任意区间放大、`HH:MM:SS` 悬停准星、断电离线自动断线留白、整数指标（CO₂ / PM2.5 / PM10 / TVOC）自动整数纵轴刻度。
- **统计与舒适度分析**：均值 / 最高及发生时刻 / 最低及发生时刻、超标累计时长/占比/连续次数、Magnus-Tetens 露点温度与温湿度舒适度占比、0–23 点分时规律柱状图。
- **原生 Windows 系统托盘**：动态彩色圆点图标（绿=优/良、黄=注意、红=超标、灰=离线），悬停直显温湿度 / CO₂ / PM2.5 / TVOC；右键菜单支持一键勾选 `开机自启`、`立即保存数据`、`立即同步`、`退出`。

---

## 第三部分：运行 AirMon 客户端（Windows + 路由器）

前往本仓库 **[Releases](https://github.com/ReverieBizarre/daikin-airmon/releases)** 下载对应平台的静态单文件：
- Windows 64 位：`airmon-windows-amd64.exe`
- OpenWrt MIPS（软浮点，如斐讯 K3C / GRX350）：`airmon-linux-mips`
- 华硕路由器 ARMv7（如 TUF-AX5400 / RT-AX86U / RT-AC86U / RT-AC68U 等）：`airmon-linux-armv7`

### 1. Windows 单机 / 主端运行
1. 将 `airmon-windows-amd64.exe` 放到任意目录（例如 `D:\airmon\`），双击运行（无黑框，会在同目录自动生成 `config.json` 与 `data\`）。
2. 浏览器打开 **http://127.0.0.1:8090/** ，点右上角 **`⚙ 设置`**：
   - 填写你的大金传感器局域网 IP（如 `192.168.1.100`）；
   - 如配合路由器主备，将 `对端地址` 填为路由器地址（如 `http://192.168.1.1:8090`），角色保持 `hub`。
3. 右键右下角托盘图标，可随时勾选 **`开机自启`**（写入当前用户 `HKCU\...\Run`）。
4. 如需手机在同一 Wi-Fi 下访问电脑看板 `http://<电脑IP>:8090/`，在管理员 PowerShell 中放行一次端口即可：
   ```powershell
   New-NetFirewallRule -DisplayName "AirMon 8090" -Direction Inbound -Protocol TCP -LocalPort 8090 -Action Allow
   ```

### 2. 路由器备采端部署（OpenWrt / 华硕）
- **OpenWrt / 斐讯 K3C（MIPS）**：详见 **[deploy/k3c/README.md](deploy/k3c/README.md)**（`/tmp/airmon-data` 纯内存 + `procd` 开机自启）。
- **华硕路由器（ASUSWRT / 梅林 ARMv7）**：详见 **[deploy/asus/README.md](deploy/asus/README.md)**（`/jffs/airmon` 放程序 + `/tmp/airmon-data` 纯内存 + `cru` 保活 + 梅林/原厂 USB 钩子）。

---

## 从源码编译 & 技术细节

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
CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 go build -trimpath -ldflags="-s -w" -o dist/airmon-linux-armv7 ./cmd/airmon
```

### 目录结构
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
├── deploy/
│   ├── asus/                      # 华硕路由器 (ASUSWRT/梅林 ARMv7) 部署脚本与纯内存配置
│   └── k3c/                       # OpenWrt procd 启动脚本与纯内存模式示例配置
└── scripts/build.ps1              # 单测与三端交叉编译脚本
```

### 二进制存储格式（全平台统一 LittleEndian）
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
