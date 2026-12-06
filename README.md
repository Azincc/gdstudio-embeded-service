# GDStudio 嵌入式下载微服务

[![Docker Publish](https://github.com/Azincc/gdstudio-embeded-service/actions/workflows/docker-publish.yml/badge.svg)](https://github.com/Azincc/gdstudio-embeded-service/actions/workflows/docker-publish.yml)

基于 Go 的音乐下载与元数据刮削服务，为 Navidrome 提供已刮削的音频文件。

**统一服务架构** - API 和 Worker 在同一容器中运行，简化部署。

## 功能特性

- 🎵 支持多音乐源（网易云、酷我、QQ 音乐等）
- 🏷️ 自动写入元数据（ID3v2/FLAC VorbisComment）
- 🖼️ 封面内嵌与歌词处理
- 🔄 内置任务队列（基于 SQLite `jobs` 表轮询）
- 🎯 幂等性保证（避免重复下载）
- 📊 Prometheus 指标监控
- 🐳 Docker 容器化部署
- ⚡ 统一服务架构（API + Worker 一体化）

## 技术栈

- **Web 框架**: Gin
- **任务队列**: 内置轮询 Worker
- **音频标签**: taglib
- **数据库**: SQLite
- **日志**: zap (结构化日志)

## 快速开始

### 🐳 Docker 部署（推荐）

**使用预构建镜像（生产环境）**:

```bash
# 1. 下载 docker-compose 配置
wget https://raw.githubusercontent.com/Azincc/gdstudio-embeded-service/main/docker-compose.prod.yml

# 2. 创建 .env 文件
umask 077
cat > .env << EOF
NAVIDROME_BASE_URL=http://your-navidrome:4533
NAVIDROME_USER=admin
NAVIDROME_PASSWORD=your_password
NAVIDROME_MUSIC_DIR=/path/to/music
WORK_ROOT=/path/to/embed-data
API_KEY=$(openssl rand -hex 32)
EOF

# 3. 启动服务
docker-compose -f docker-compose.prod.yml up -d

# 4. 检查状态
curl http://localhost:5434/healthz
```

**本地构建（开发环境）**:

```bash
# 1. 克隆仓库
git clone https://github.com/Azincc/gdstudio-embeded-service.git
cd gdstudio-embeded-service

# 2. 配置环境变量
cp .env.example .env
# 编辑 .env 填入配置

# 3. 构建并启动
docker-compose up -d --build

# 4. 查看日志
docker-compose logs -f embed-service
```

📖 **详细部署文档**: [DOCKER_DEPLOYMENT.md](./DOCKER_DEPLOYMENT.md)

### 浏览器管理台

打开服务根地址（默认 [http://localhost:5434/](http://localhost:5434/)），使用部署时配置的私有 `API_KEY` 登录。「下载任务」支持新建任务、暂停、继续和失败重试。下载期间会显示实时速度、已下载量，以及音源提供文件长度时的完成百分比、总大小和剩余大小。暂停会保留临时文件；继续时会重新取链接，音源支持字节范围请求且文件版本可校验时从断点续传，否则从头下载。标签写入、移动文件和曲库扫描会在下载完成后单独显示。

任务按实际音频格式入库。网易云下载的 MP3、FLAC、M4A 和 OGG 均支持内嵌专辑封面和曲目标签。获取到的歌词也会写入同名 `.lrc` 文件。上游没有匹配时，下载任务沿用提交的曲目信息。目标文件重名时，新音频及其歌词文件名会加上任务 ID。若该名称也已占用，任务会报错并保留已有文件。

下载与标签写入、移库可以并行，各自的并发上限为 `worker.max_concurrent`。每个 Worker 串行处理 Navidrome 全库扫描；扫描期间仍可写入新曲目，这些曲目会在后续扫描中处理。音频已写入音乐目录但扫描超时或失败时，不必重新下载：任务 `message` 会注明扫描未确认，可在 Navidrome 中手动重扫。音源没有提供的可选标签会保留；封面地址返回 HTML 等非图片内容时，会跳过封面而不影响音频入库。

下载任务保存在 SQLite 中，超过 50 条的历史记录也可按页查看。管理台每页显示 20 条，同一浏览器会记住上次打开的页面、任务状态筛选和页码。切换筛选会从第一页开始，删除记录导致原页消失时会回到最后一个有效页。

剩余大小至少 8 MiB、支持字节范围请求且有强 ETag 的音频，可以用四路并行下载。暂停会保留各分段，单个分段中断时从各自的断点重连。音源拒绝分段或返回不一致的数据时，服务会恢复为单路下载。

Compose 内的网易云增强 API 通过 `http://ncm-api:3000` 供 Embed 访问。在「服务配置 → 音源 → 网易云接口顺序」设置首选接口。歌曲和专辑搜索、歌单、试听、歌词、封面、元数据候选和下载都使用该设置。增强 API 根据歌曲 ID 查询曲目所属专辑的封面；写入文件前，Worker 会获取并检查图片数据。首选接口请求失败时，Embed 会尝试备用接口。下载链接或音频无效时，Worker 以相同音质档位重试。单独部署增强 API 时，在 Embed 配置 `NETEASE_ENHANCED_BASE_URL`。需要账号下载权限时，可在 Compose 的 `.env` 中设置供增强 API 使用的 `NETEASE_COOKIE`。

新任务使用 `999` 档位。失败任务可选「重试」沿用当前档位，或选「以更低的音质重试」沿 `999 → 740 → 320 → 192 → 128` 降一档后重新排队。增强 API 对应的音质依次为 `hires`、`lossless`、`exhigh`、`higher`、`standard`。任务显示最终下载的音源报告的码率。

「服务配置」可修改 GD Studio 地址、Navidrome 连接、音乐目录、任务并发数、轮询间隔和下载超时。使用 Docker 时，音乐目录应填写容器内已挂载的路径。

网易云接口顺序保存后立即生效。其他设置在重启 Embed 容器后生效。页面修改过的字段保存在现有 SQLite 数据库中，优先于 YAML 和环境变量。更新镜像时继续挂载同一个 `/work` 数据卷即可保留配置。Token 由部署配置管理，公开示例 Token 无法进入管理台。

### 本地开发

```bash
# 1. 安装依赖 (macOS)
brew install taglib

# 2. 初始化项目
go mod init github.com/azin/gdstudio-embed-service
go mod tidy

# 3. 准备目录
mkdir -p /work/tmp /work/data /path/to/navidrome/music

# 4. 配置私有密钥并运行 API 服务
export API_KEY="$(openssl rand -hex 32)"
go run cmd/api/main.go

# 5. 运行 Worker（另开终端）
go run cmd/worker/main.go
```

### Docker 部署

```bash
# 1. 配置环境变量
cp .env.example .env
# 编辑 .env 填入配置

# 2. 启动服务（API 和 Worker 在同一容器中）
docker-compose up -d

# 3. 查看日志
docker-compose logs -f embed-service

# 4. 检查健康状态
curl http://localhost:8080/healthz
```

📖 **完整部署指南**: [DOCKER_DEPLOYMENT.md](./DOCKER_DEPLOYMENT.md)
📖 **架构说明**: [SERVICE_MERGE.md](./SERVICE_MERGE.md)

## 项目结构

```
.
├── cmd/
│   ├── api/          # API 服务入口
│   └── worker/       # Worker 进程入口
├── internal/
│   ├── api/          # API 层 (Gin handlers)
│   ├── worker/       # 任务执行器
│   ├── service/      # 业务逻辑
│   │   ├── gdstudio/    # GDStudio API 客户端
│   │   ├── navidrome/   # Navidrome API 客户端
│   │   └── tagger/      # 音频标签写入
│   ├── model/        # 数据模型
│   └── repository/   # 数据访问层
├── configs/
│   └── config.yaml
├── docker-compose.yml
└── Dockerfile
```

## API 接口

### 创建下载任务

```bash
POST /v1/jobs
Content-Type: application/json
X-API-Key: your-api-key

{
  "source": "netease",
  "track_id": "5084198",
  "library_id": "default"
}
```

再次提交相同幂等键时，失败或已取消的任务会被替换，新任务返回新的 `job_id` 并重新排队。被替换任务的私有工作目录会清理，包括已下载但尚未入库的完整音频；不会删除已发布的曲库文件。若要保留失败任务的原 ID 和下载断点，请使用 `POST /v1/jobs/{job_id}/retry`。已完成的任务需要传入 `"force": true` 才会重新下载。对活动任务（含已暂停）重复提交会返回原任务的 `job_id`、`status` 和 `"existing": true`。

### 查询任务状态

```bash
GET /v1/jobs/{job_id}
X-API-Key: your-api-key
```

列表接口 `GET /v1/jobs` 支持 `library_id`、`status`、`limit`（单页默认 50，最多 100）和 `offset`。响应的 `total` 是符合筛选条件的任务总数，`has_more` 表示还有下一页。传入 `include_counts=true` 可同时获取 `status_counts`，其中包含所选音乐库按状态统计的任务数量，缺少的状态按零计。省略 `library_id` 时返回全部音乐库的任务和统计。

任务字段 `completed_bytes`、`total_bytes` 和 `speed_bytes_per_second` 分别表示已传字节数、总字节数和每秒传输字节数。`total_bytes` 大于零时可计算剩余量。

使用同一 Token 调用 `POST /v1/jobs/{job_id}/pause` 可暂停排队、解析或下载中的任务。对已暂停任务调用 `POST /v1/jobs/{job_id}/resume`，对失败任务调用 `POST /v1/jobs/{job_id}/retry`，均重新进入下载队列。重试接口默认使用当前档位，传入 `{"lower_quality":true}` 可降一档。可同时传入列表里的 `retry_count`，避免对已重新排队的任务重复降档。

### 搜索网易云歌曲和专辑曲目

`GET /v1/external-tracks?source=netease&query=原神&page=1&limit=20` 使用同一 `X-API-Key`。响应中的 `tracks` 是当前页的歌曲，`provider` 表示实际返回结果的接口。首页的页码为 1。

查询专辑时加上 `type=album`，例如 `/v1/external-tracks?source=netease&type=album&query=Genshin&page=1&limit=30`。接口返回匹配专辑的曲目，顺序沿用专辑详情。使用 `has_more` 判断是否继续读取下一页。

使用相同的 API Key 可按歌曲 ID 读取以下资源，`source` 默认为 `netease`。

| GET 路径 | 返回内容 |
| --- | --- |
| `/v1/external-tracks/{id}` | 歌名、艺术家、专辑、曲序、年份、封面及歌词标识 |
| `/v1/external-tracks/{id}/cover` | 经 Embed 检查的图片地址 `url`，可选参数 `pic_id` |
| `/v1/external-tracks/{id}/lyrics` | 原词 `lyric` 和翻译 `tlyric`，可选参数 `lyric_id` |
| `/v1/external-tracks/{id}/preview` | 试听地址 `url`、码率、大小、格式及实际音源，可选参数 `br`，默认 320 |

### 网易云歌单

以下接口使用同一 `X-API-Key`。

- `GET /v1/external-playlists?query=歌单名称&offset=0` 搜索公开歌单，支持 `limit` 和 `offset` 分页。
- `GET /v1/external-playlists/{id}` 按原顺序返回曲目和无法读取的曲目数。
- `POST /v1/playlist-imports/{id}` 传入 `{"library_id":"default"}` 后提交整单导入。可加 `"retry_failed":true` 重试未完成的下载。
- `GET /v1/playlist-imports/{id}?library_id=default` 查询导入状态。

Embed 会复用曲库里的歌曲和现有下载任务，新下载任务默认使用 `999`。导入由 Worker 持续处理，并在 Embed 配置的 Navidrome 账号下创建私有歌单，按原顺序加入已入库的曲目。

调用 `POST /v1/jobs/{job_id}/cancel` 可取消进行中或已暂停的任务。调用 `DELETE /v1/jobs/{job_id}` 可删除任务记录。

### 元数据候选任务

配置了 Embed 的 Echoes 音乐库通过 Embed 搜索网易云元数据候选。使用异步接口的客户端可通过 `POST /v1/metadata/candidates/jobs` 提交任务，并通过 `GET /v1/metadata/candidates/jobs/{id}` 查询结果。API 将任务写入 SQLite，Worker 领取并执行。只运行 API 时，新任务会保持排队，启动 Worker 后继续处理。

### 编辑现有文件的元数据

`POST /v1/metadata/apply` 仍需传入歌曲路径和非空的 `metadata.title`、`metadata.artist`。为兼容未读取全部文件标签的客户端，可选字段省略、传空字符串或数字零时，默认保留原标签。例如，只改标题不会删除嵌入歌词、译词或同名 `.lrc`。

旧版 Echoes 会把曲目艺术家填入 `albumArtist`。若两者相同，服务默认只补全缺失的专辑艺术家，不覆盖合辑已有的值；要显式将专辑艺术家改为曲目艺术家，请同时传 `"setAlbumArtist": true`。

若用户明确要清除歌词，请在 `metadata` 中加入 `"clearFields": ["lyrics"]`；这会同时清除嵌入歌词和同名 `.lrc`，但不会删除译词。`clearFields` 支持 `album`、`albumArtist`、`trackNumber`、`discNumber`、`year`、`genre`、`lyrics`、`translation`、`comment`、`composer` 和 `label`。清空指令优先于同次请求中的字段值；未知字段返回 HTTP 400。

### 健康检查

```bash
GET /healthz
```

`uptime` 为 API 已运行的秒数。请求日志和 panic 堆栈使用 `logging.format` 与 `logging.output` 指定的格式和输出位置。

## 配置说明

主要配置项（`configs/config.yaml`）：

```yaml
server:
  port: 8080

gdstudio:
  base_url: https://music-api.gdstudio.xyz
  timeout: 15s

navidrome:
  base_url: http://localhost:4533
  username: admin
  password: admin

storage:
  work_dir: /work/tmp
  music_dir: /music/library  # Docker 中会被 NAVIDROME_MUSIC_DIR 覆盖
  libraries:
    - id: classical
      music_dir: /music/classical
  path_template: "{artist}/{album}/{trackNo:02d} - {title}.{ext}"

worker:
  max_concurrent: 3
  download_timeout: 600s
```

Echoes 音乐库设置中的 `Library ID` 默认为 `default`，使用 `storage.music_dir`。其他 ID 由 `storage.libraries` 映射到独立音乐目录，区分大小写。下载文件、读取候选元数据和写回标签都使用所选库目录。元数据请求的 `song.path` 可以是相对该库的路径，也可以是该目录下的绝对路径。

升级时，已使用自定义 Library ID 的部署需要先为每个 ID 填写原文件所在目录；已有文件不会自动迁移。Docker 部署需将自定义配置挂载到 `/app/configs/config.yaml`，并把各音乐目录挂载到配置指定的容器内路径，使 API 和 worker 都能访问。重启服务后生效。未配置的 ID 会在提交时返回 HTTP 400。

## 环境变量

所有 `/v1` 请求都通过 `X-API-Key` 请求头提交私有密钥。音频与封面下载使用 `security.allowed_download_hosts` 列出的公网域名。音源使用新的 CDN 时，可将其域名加入该列表，或用逗号分隔的 `ALLOWED_DOWNLOAD_HOSTS` 替换整个列表。配置支持完整主机名和 `*.example.com` 形式的子域名规则。

直接启动 API 和 Worker 时可以只用环境变量。找到 `configs/config.yaml` 或 `./config.yaml` 时，环境变量会覆盖对应的文件配置。Navidrome 支持密码或成对提供的 Subsonic Token 和 Salt，部署中同时指定两种方式时优先使用 Token。管理台显式保存密码后将改用该密码。

扫描等待时间由 `worker.scan_timeout` 或 `SCAN_TIMEOUT` 控制，默认 5 分钟。旧配置仅设置 `navidrome.scan_timeout` 时会沿用该值。开启限流后，服务按直接连接的客户端 IP 统计 `/v1` 请求，超额请求返回 HTTP 429 和 `Retry-After`。

```bash
# 数据库
DATABASE_URL=file:/work/data/embed.db?_journal_mode=WAL&_busy_timeout=5000

# GDStudio API
GD_API_BASE=https://music-api.gdstudio.xyz

# Navidrome
NAVIDROME_BASE_URL=http://navidrome:4533
NAVIDROME_MUSIC_DIR=/path/to/navidrome/music
NAVIDROME_USER=admin
NAVIDROME_TOKEN=your-token
NAVIDROME_SALT=your-salt

# Worker 配置
MAX_CONCURRENT_JOBS=3
JOB_POLL_INTERVAL=2s
DOWNLOAD_TIMEOUT=600s
SCAN_TIMEOUT=300s
WORK_DIR=/work/tmp
RATE_LIMIT_ENABLED=true
RATE_LIMIT_REQUESTS_PER_MINUTE=60
LOG_LEVEL=info
```

## 开发路线图

### ✅ M1（最小可用）已完成
- [x] 项目脚手架搭建
- [x] 单曲任务 API
- [x] GDStudio 客户端（search/url/pic/lyric）
- [x] MP3 标签写入
- [x] 文件移动与 Navidrome 扫描
- [x] Docker 容器化部署
- [x] GitHub Actions CI/CD

### M2（增强）
- [ ] FLAC 支持与 .lrc 歌词
- [ ] 幂等性实现
- [x] 暂停、继续、重试和取消下载任务
- [ ] Prometheus 指标

### M3（生产化）
- [ ] 批量下载 API
- [ ] 高可用部署
- [ ] Grafana Dashboard

## 镜像仓库

所有镜像自动发布到 GitHub Container Registry:

- **统一镜像**: `ghcr.io/azincc/gdstudio-embeded-service:latest`
  - 包含 API 和 Worker
  - 一个容器同时运行两个服务

支持架构: `linux/amd64`, `linux/arm64`

## 许可证

MIT

## 相关文档

- **架构说明**: [SERVICE_MERGE.md](./SERVICE_MERGE.md) - API + Worker 统一服务架构
- **部署指南**: [DOCKER_DEPLOYMENT.md](./DOCKER_DEPLOYMENT.md) - Docker 部署完整指南
- **测试文档**: [TESTING.md](./TESTING.md) - 功能测试指南
- **快速开始**: [QUICKSTART.md](./QUICKSTART.md) - 5 分钟快速上手
- **M1 完成报告**: [M1_COMPLETION.md](./M1_COMPLETION.md) - M1 阶段完成情况
- **项目信息**: [PROJECT_INFO.md](./PROJECT_INFO.md) - 项目架构和技术栈
- **设计文档**: `/Users/azin/echo/docs/gdstudio_embed_service_plan.md` - 详细设计文档
