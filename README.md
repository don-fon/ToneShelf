# ToneShelf

ToneShelf 是一个自托管的多设备音乐播放器服务。Go 服务端管理音乐库、歌词、封面、标签和账号，React/TypeScript 网页客户端在手机和电脑上播放音频。

服务端使用 SQLite 和 FFmpeg/ffprobe，支持 Windows x64 本机运行与 Linux 部署，提供 Linux x64、ARM64 发布包构建，以及 Nginx、HTTPS、systemd 和 Workbench 更新所需的配置与脚本。NAS 部署需准备对应架构的音频工具，并将数据库放在本地文件系统上。

## 功能

- 管理员创建、重置和停用账号；各账号独立管理音乐库，不提供客户端注册。登录状态可保留 30 天，也支持通过链接传入账号。
- 标签开关筛选、标签组、多选设置标签；按歌曲名或上传时间排序，编辑歌曲名、歌手和备注。
- 上传 MP3、AAC/M4A、FLAC、Ogg/Opus、WAV 等音频，探测元数据并按需转码。浏览器支持时优先播放原文件；裸 ADTS AAC 默认使用带时间索引的 MP3 兼容副本。
- Range 分段播放、单曲循环、加权随机及最近歌曲避让；歌曲可设播放区间和 0～200% 单曲音量。支持基础快捷键和手机系统媒体控制。
- 手动编辑歌词，从 LRCLIB 搜索并选择候选；支持 LRC 同步高亮、点击跳转、双语排版和可解析的 kana 注音。支持的桌面浏览器可打开悬浮歌词，远端访问需 HTTPS。
- 自动提取内嵌封面、手动替换封面；在歌曲列表、播放器和歌词背景展示。
- 并发上传与可恢复后台处理、原子文件替换、失败清理重试；回收站歌曲至少保留 72 小时。
- 默认 10 GiB 实例配额与原子空间预留。多首歌曲可引用同一媒体文件，容量只计一次；回收站和进行中的任务保护文件，最后一个引用解除后才清理。
- 按用户隔离并节流保存当前浏览器播放会话，刷新后恢复进度、筛选和随机状态。
- 外置手动增量同步脚本，可将一个普通账号的音乐库单向覆盖到另一个账号；默认预览，不配置自动任务，也不改变账号权限。

当前客户端为响应式网页，尚未提供 React Native 客户端或独立密码登录；共享包为未来移动端保留平台边界。产品规则及浏览器能力限制见[产品需求规格](docs/product-requirements.md)。

## 本地运行

在仓库根目录操作，需要 Go 1.27、Node.js 24、npm，以及可从 PATH 调用或在配置中指定的 FFmpeg/ffprobe。更新和手动同步脚本另需 Python 3.10+。

首次使用，或为尚未配置登录凭据的旧库启用账号时：

```sh
go run ./apps/server/cmd/music-player account add --data-dir ./.data --id default-user
```

命令输出随机生成的登录账号，只显示一次。已有账号无需在每次启动或升级时重复执行；原音乐库归属 `default-user`，升级不重建账号或音乐库。

Windows PowerShell：

```powershell
.\scripts\start.ps1
```

Linux：

```sh
./scripts/start.sh
```

脚本安装前端依赖、构建网页并启动服务；服务端启动时检查音频工具。默认访问 <http://127.0.0.1:8080>，使用刚配置的账号登录。若 PowerShell 执行策略阻止脚本运行，可使用 `powershell -ExecutionPolicy Bypass -File .\scripts\start.ps1`。

开发启动脚本默认使用仓库根目录的 `.data`；提供 `--config`、`--data-dir`、`MUSIC_CONFIG` 或 `MUSIC_DATA_DIR` 时使用指定位置。账号管理命令必须使用与服务相同的数据配置。启动日志会打印实际配置文件、数据目录、数据库和监听地址。

开发网页时，可另开终端运行 `npm run dev`，Vite 会把 `/api` 请求代理到 Go 服务。默认服务仅监听回环地址；其他设备访问需显式配置监听地址或反向代理。

## 服务器账号管理

部署后直接使用服务程序，不需要 Go 开发环境。各命令均需指定与服务相同的 `--config` 或 `--data-dir`：

```sh
./music-player account add --data-dir /var/lib/music-player --id default-user
./music-player account add --data-dir /var/lib/music-player --id phone-user --name 手机用户
./music-player account list --data-dir /var/lib/music-player
./music-player account reset --data-dir /var/lib/music-player --id default-user
./music-player account disable --data-dir /var/lib/music-player --id phone-user
```

`add` 为尚未配置凭据的用户添加账号，新用户获得空音乐库和默认标签组。`reset` 生成新账号并撤销旧会话，也可重新启用已停用用户；`disable` 撤销凭据与会话，保留音乐库。遗失登录账号时使用 `reset`，列表不会返回凭据。

账号本身承担密码作用，登录框为普通文本输入。添加 `--account-stdin` 可通过标准输入指定账号，命令不回显该值；不要将私密账号写到命令行参数、脚本或版本库中。登录凭据、稳定用户 ID 与会话分开存储；账号管理与同步参数使用用户 ID。

例如管理员已将登录账号配置为 `guest`，可通过 `/?account=guest` 直接登录；特殊字符须做 URL 编码。链接中的非空账号优先于已有会话，前端读取后从当前地址栏移除参数，身份仍由服务器校验。没有内置的公开账号。

## 配置与数据目录

配置优先级为 **命令行 > 环境变量 > config.json > 平台默认值**。直接运行服务器时，Windows 默认使用 `%LOCALAPPDATA%/MusicPlayer/`，配置文件位于该目录的 `config.json`；Linux 默认读取 `/etc/music-player/config.json`，数据位于 `/var/lib/music-player/`。开发启动脚本的默认 `.data` 行为见上文。

可复制 [config.example.json](config.example.json) 为自己的配置文件：

```powershell
.\scripts\start.ps1 --config .\config.json
# 直接启动时，命令行参数覆盖配置文件和环境变量
go run ./apps/server/cmd/music-player --config ./config.json --data-dir ./.data --addr 127.0.0.1:8080
```

```sh
./scripts/start.sh --config ./config.json
./music-player --data-dir /var/lib/music-player --web-dir ./web
```

| JSON 字段 | 环境变量 | 命令行参数 |
| --- | --- | --- |
| 配置文件选择 | `MUSIC_CONFIG` | `--config` |
| `addr` | `MUSIC_ADDR` | `--addr` |
| `dataDir` | `MUSIC_DATA_DIR` | `--data-dir` |
| `database` | `MUSIC_DATABASE` | `--database` |
| `webDir` | `MUSIC_WEB_DIR` | `--web-dir` |
| `quotaBytes` | `MUSIC_QUOTA_BYTES` | `--quota-bytes` |
| `ffmpeg` / `ffprobe` | `MUSIC_FFMPEG` / `MUSIC_FFPROBE` | `--ffmpeg` / `--ffprobe` |
| `logLevel` | `MUSIC_LOG_LEVEL` | `--log-level` |
| `lrclibUrl` | `MUSIC_LRCLIB_URL` | `--lrclib-url` |
| `beianNumber` | `MUSIC_BEIAN_NUMBER` | `--beian-number` |

`database` 默认是 `data/music.db`，必须相对数据根目录，不能使用绝对路径或 `..` 越界。配置文件中的相对目录和工具路径相对配置文件所在目录；环境变量及命令行中的相对路径相对启动工作目录。工具填 `ffmpeg` / `ffprobe` 这样的命令名时从 PATH 查找。空 `webDir` 自动查找程序旁的 `web/` 和开发构建目录。显式指定的配置文件不存在或格式无效时会报错。运行 `--help` 查看全部参数。

数据库内媒体路径相对数据根目录保存，SQLite 数据库须位于本机文件系统或本地容器卷，不能放在 SMB/NFS 上。移动数据目录前先停服并备份；迁移与恢复步骤见[部署文档](docs/linux-deployment.md)。

## 部署、更新与手动同步

生产部署使用 Go 可执行程序和独立 `web/` 目录，服务器无需 Go 或 Node.js，仍需 FFmpeg/ffprobe。Linux 的运行用户、Nginx、HTTPS、证书续期及 systemd 配置见[Linux 部署与维护](docs/linux-deployment.md)。

已有符合文档布局的 Linux 服务器，可通过 Workbench 更新：

```powershell
.\scripts\update.ps1 -InstanceId <实例ID>
# 仅验证并打包，不连接服务器
.\scripts\update.ps1 -PackageOnly
```

更新脚本执行测试和构建、校验上传包、停服冷备份并切换版本；不把本地音乐库或账号上传到服务器。默认构建 Linux x64，ARM64 使用 `-Arch arm64`。脚本不用于首次安装，具体前提、Workbench 路径和其他参数见部署文档。发生数据库迁移后，回滚须配套恢复数据，不能只切换旧程序。

普通账号间需要单向镜像时，使用[手动增量同步音乐库](docs/manual-library-sync.md)。脚本默认只预览，显式执行才备份并写入；已有文件通过引用共享，不复制整库媒体，不创建定时器或常驻任务。主程序不区分“源账号”和“目标账号”。

## 验证

主程序与网页：

```sh
npm run verify
```

依次执行 Go 测试与 vet、前端及共享播放策略测试、TypeScript 类型检查和生产构建。安装了 FFmpeg/ffprobe 时，Go 集成测试还会实际验证上传、转码和 Range 播放。

外置管理脚本另行验证，需要 Python 和 Go：

```sh
python -X utf8 -m unittest discover -s scripts
```

## 文档

- [产品需求规格](docs/product-requirements.md)
- [技术设计](docs/technical-design.md)
- [Linux 部署与维护](docs/linux-deployment.md)
- [管理员手动增量同步音乐库](docs/manual-library-sync.md)
