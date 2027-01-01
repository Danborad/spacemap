# SpaceMap v2.6.0 - NAS 存储空间可视化分析器

SpaceMap 是一款参考群晖存储空间分析器设计的轻量级 NAS 空间分析工具，采用 **Go 单二进制 + SQLite + 纯离线前端** 架构，原生支持 **飞牛 fnOS (`.fpk`)**、**威联通 QNAP (`.qpkg`)**、**绿联 UGOS Pro (`.upk`)**、**群晖 DSM 7 (`.spk`)** 与 **Docker** 部署，同时兼容 `x86_64` 与 `ARM64` 架构。

## 核心特性

- **100% 离线单文件运行**：前端（含 ECharts）通过 `embed.FS` 内嵌进二进制，纯内网 NAS 零外网依赖。
- **硬链接真实空间去重**：基于 `(dev, ino)` 识别 PT 保种、影音硬链接文件，分别展示实际物理占用与逻辑大小。
- **多维度空间分析**：
  - **空间总览**：Treemap 矩形树图 / 横向条形图切换、按占用空间（可切按数量）的文件类型环形图、历史增长曲线。
  - **目录分析**：面包屑路径下钻，精准展示子文件夹与直接文件。
  - **大文件排行**：关键词搜索、类型与体积筛选、排序分页与 CSV/JSON 报告导出。
  - **重复文件清理**。大小预筛和 5 点指纹筛选后，可选多核 BLAKE2b 全量校验或 16 点极速采样。极速结果仅为疑似副本。重复文件页面删除或合并前会与保留文件逐字节比对，每组至少保留一份。普通文件删除不做查重复核。
  - **大文件查重与硬链接进度**。可筛选严格大于 2 GB 的文件。批量选择跨页保留，硬链接任务在后台逐字节复核，刷新后可继续查看进度。停止任务会保留已完成的合并。
  - **冷数据清理**：快速筛出 90 天 / 180 天 / 1 年 / 2 年未修改的沉睡大文件。
- **SSE 实时进度 & 后台定时任务**：实时展示当前扫描目录与文件数，支持随时取消及每天/每周/固定间隔自动扫描。
- **安全保护**：默认感知挂载只读状态（`:ro` 时自动禁用删除）、批量删除二次确认清单弹窗、SQLite 持久化密码登录会话。

---

## 一键打包飞牛 `.fpk`、威联通 `.qpkg`、绿联 `.upk`、群晖 `.spk` 与双架构二进制

在 Linux/macOS 环境下执行（需要 Go 1.25+ 与 `tar`）：

```bash
chmod +x scripts/build-all.sh
./scripts/build-all.sh
```

打包产物位于 `dist/` 目录：
- **飞牛 fnOS**：`dist/spacemap_2.6.0_x86.fpk`、`dist/spacemap_2.6.0_arm64.fpk`
- **威联通 QNAP**：`dist/SpaceMap_2.6.0_x86_64.qpkg`、`dist/SpaceMap_2.6.0_arm_64.qpkg`
- **绿联 UGOS Pro**：`dist/SpaceMap_2.6.0_amd64.upk`、`dist/SpaceMap_2.6.0_arm64.upk`
- **群晖 DSM** 支持 `dist/SpaceMap_2.6.0_x86_64.spk` 和 `dist/SpaceMap_2.6.0_armv8.spk`
- **裸二进制**：`dist/bin/spacemap-linux-amd64`、`dist/bin/spacemap-linux-arm64`

### 群晖 DSM 7 安装方式

1. DSM 7.0-41890 起，在「套件中心 → 手动安装」上传对应架构的第三方套件。Intel 和 AMD 选 `x86_64`，64 位 ARM 选 `armv8`。不支持 32 位 ARM。可参考[群晖平台架构表](https://help.synology.com/developer-guide/appendix/platarchs.html)。安装前请确认 TCP 7080 未被占用，并用发布页的 `checksums.txt` 核对 SHA-256。
2. 在可信内网从套件中心打开，或访问 `http://群晖IP:7080/`。SpaceMap 使用独立的访问密码，不继承 DSM 登录状态。请先在「设置」启用访问密码，避免将端口直接暴露到公网。
3. 在「控制面板 → 共享文件夹 → 编辑 → 权限 → 系统内部用户」选择 SpaceMap。先对需要分析的共享文件夹授予只读权限，刷新应用目录列表。删除和硬链接需要读写权限，硬链接还要求同一文件系统并满足系统的链接权限。
4. 套件发现 `/volume数字/` 下可访问的目录，跳过系统目录、符号链接、`@eaDir`、`#recycle` 和 `#snapshot`。更新时从应用下载新版 `.spk` 并在套件中心手动覆盖安装。扫描数据位于套件的持久化 var 目录，升级前请先结束正在运行的任务。

### 飞牛 fnOS 安装方式
1. 打开飞牛【应用中心】 -> 右上角【设置】 -> 【手动安装应用】，上传对应架构的 `.fpk`。
2. 在应用详情的「文件夹授权」中勾选要分析的共享目录（系统会通过 `TRIM_DATA_SHARE_PATHS` 自动传入，免手工映射）。
3. 默认 Web 端口为 `7080`，可通过飞牛桌面图标直接打开。

### 威联通 QNAP 安装方式
1. 打开威联通【App Center】 -> 右上角【手动安装】，上传对应架构的 `.qpkg`。
2. 套件自动识别 `/share` 下的有效共享文件夹（自动过滤系统卷与循环挂载），安装后即可在桌面打开（端口 `7080`）。
3. 若 2.5.4 无法启动，或桌面显示默认图标，请在 App Center 手动覆盖安装新版，勿先卸载。应用内更新只替换二进制，覆盖安装才能更新套件图标和启动脚本。安装后刷新威联通桌面，若图标仍未更新，可清除浏览器的图片缓存。

---

## Docker 部署

`latest` 跟随正式版本，也可用 `2.6.0` 或 `v2.6.0` 固定版本。开发分支镜像使用 `dev` 或 `sha-<短提交号>`。从 2.5.3 或更早版本升级后，首次启动会重建部分索引，旧版秒级查重缓存会在下次查重时重新计算。

```yaml
services:
  spacemap:
    image: zhong12138/spacemap:latest
    container_name: spacemap
    restart: unless-stopped
    ports:
      - "7080:7080"
    volumes:
      - ./data:/app/data
      - /your/nas/media:/media:ro
    environment:
      - PORT=7080
      - DATA_DIR=/app/data
      - TRIM_DATA_SHARE_PATHS=/media
```

运行：

```bash
docker compose up -d
```

访问 `http://<NAS_IP>:7080`。如需允许在网页端直接删除文件，请将挂载卷去掉 `:ro` 改为读写挂载。
