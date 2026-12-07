# skopeo-image-push

镜像 UI 上传与可视化管理工具。浏览器上传离线镜像包（tar），服务端容器内调用 **skopeo** 推送，同时提供对标 skopeo 的镜像管理功能（列出 Tag / 查看详情 / 复制迁移 / 删除）。

- **仓库**：https://github.com/lsj-x/skopeo-image-push
- **Docker 镜像**：`lsj171/skopeo-image-push:latest`
- **许可**：MIT

## 特性

- **浏览器上传离线镜像包**：支持 `docker-archive` 和 `OCI` 两种格式（`docker save` / `skopeo` 导出的 tar）
- **服务端 skopeo 推送**：容器内执行 `skopeo copy`，性能与可靠性接近原生 docker push
- **兼容主流 Registry**：Harbor / 阿里云 / 华为云 / Docker Hub / zot（skopeo 自动处理认证）
- **镜像管理面板**（页面可视化 + 后台 skopeo 执行）：
  - 列出 Tag（`skopeo list-tags`）
  - 查看详情（`skopeo inspect`）：架构 / OS / 层数 / digest / 创建时间
  - 复制 / 迁移（`skopeo copy`）：registry → registry，跨仓库 / 跨环境搬镜像
  - 删除镜像（`skopeo delete`）：按 tag 删除（二次确认）
- **实时日志**：WebSocket 把 skopeo 执行日志实时推送到页面终端

## 快速开始

### 方式一：Docker 单机（推荐，最快）

```bash
docker pull lsj171/skopeo-image-push:latest

# 可选：设置访问令牌（设置后所有 API/WS 请求必须携带，前端左下角可填）
docker run -d --name skopeo-image-push --restart unless-stopped \
  -p 8088:8088 \
  -e ADMIN_TOKEN=change-me \
  -v skopeo-image-push-uploads:/app/uploads \
  lsj171/skopeo-image-push:latest

# 访问：http://localhost:8088/static/
```

### 方式二：一键脚本

```bash
# Docker 单机（默认端口 8088）
./scripts/deploy.sh docker

# Docker Compose 一键（上传工具 + zot Registry）
./scripts/deploy.sh compose

# Kubernetes
./scripts/deploy.sh k8s
```

### 方式三：源码构建

```bash
go mod tidy
go run ./ server            # 开发模式

docker build -t skopeo-image-push:latest .
docker run -d --name skopeo-image-push -p 8088:8088 skopeo-image-push:latest
```

## 使用说明

### 1. 上传镜像

1. 制作离线镜像包：`docker save -o nginx.tar nginx:latest`
2. 打开上传页，把 `nginx.tar` 拖入/上传
3. 填写目标：仓库地址、镜像前缀/项目组、镜像名、Tag、账号、密码
4. 点击「上传镜像包」，页面终端实时显示 skopeo 推送进度

#### 上传协议（v2）

前端与后端只保留一条上传管线，小文件同样走分片（1 片即 1 次 chunk 请求）：

| 端点 | 说明 |
|------|------|
| `POST /upload/init` | `{filename,size,sha256?,overwrite?}`，服务端预分配文件并返回 `chunkSize/totalChunks`；同名成品返回 `409 conflict:"exists"`，上传中返回 `409 conflict:"in_progress"` |
| `POST /upload/chunk` | multipart：`filename`、`index`、`sha256`（该分片 sha256，可空）+ 文件体；服务端边读边校验边按偏移写入 |
| `GET /upload/resume` | 返回 `chunkSize/size/totalChunks/missing[]`，断点续传直接按 missing 补传 |
| `POST /upload/complete` | 位图校验通过后立即返回 `completing`，后台顺序读一遍算整文件 sha256 |
| `DELETE /upload/cancel` | 删除预分配文件与上传状态 |
| `GET /images` | 镜像记录列表（`ready/completing/failed`），`?name=` 查单条 |
| `DELETE /images` | `?name=` 删单条（记录+文件），`?all=true` 清空 |

磁盘上任何时刻只有一份数据：`<UPLOAD_DIR>/<name>` 预分配文件 + `.meta/<name>.bitmap` 位图 + `.meta/<name>.json` 上传状态；完成后写入 `.images/<name>.json` 镜像记录（含整文件 sha256），前端轮询 `GET /images?name=` 直到 `ready`。`image-push` 只允许推送 `status=ready` 的镜像包。

### 2. 镜像管理

在「镜像管理」面板填写仓库地址 + 镜像名 + 可选账号密码：

- **列出 Tag**：展示该仓库全部 tag，点击可查看详情
- **查看详情**：展示架构 / OS / 层数 / digest / 创建时间
- **复制 / 迁移**：填源镜像（`registry/ns/img:tag`）+ 目标镜像，一键跨仓库搬
- **删除镜像**：填 tag，二次确认后删除

## 部署脚本参数

| 参数 | 说明 | 默认 |
|------|------|------|
| `docker` / `compose` / `k8s` | 部署模式 | docker |
| `--port N` | 宿主机端口（docker/compose） | 8088 |
| `--namespace NS` | K8s 命名空间 | skopeo-image-push |
| `--tag TAG` | 镜像标签 | skopeo-image-push:latest |
| `--registry REG` | 镜像仓库前缀 | (空) |
| `--zot-user U` / `--zot-pass P` | zot 账号（k8s 模式） | admin / admin123 |

## 安全与环境变量

| 环境变量 | 说明 | 默认 |
|------|------|------|
| `ADMIN_TOKEN` | 访问令牌。设置后所有 API/WS 请求必须携带（请求头 `X-Admin-Token` 或 query 参数 `token`）；前端左下角「访问令牌」输入框填写后自动携带 | 空（不鉴权，仅限内网使用） |
| `KEEP_UPLOADS` | `true` 时推送成功后不自动删除镜像包 | `false`（推送成功自动删除；失败保留以便重试） |
| `SKOPEO_TIMEOUT` | 单条 skopeo 命令最长执行时间（Go duration 格式，如 `30m`、`2h`），超时自动终止 | `30m` |
| `UPLOAD_DIR` | 镜像包与上传状态目录 | `./uploads` |
| `UPLOAD_CHUNK_SIZE` | 上传分片大小（支持 `32MB` / `8M` / 字节数），由服务端在 init 时下发 | `32MB` |
| `UPLOAD_GC_HOURS` | 未完成上传的闲置清理阈值（小时），每小时扫描一轮 | `24` |
| `BASE_PATH` | 反向代理统一前缀（如 `/skopeo`），同时作用于页面、API 与 WebSocket | 空（挂在根路径） |

## 目录结构

```
skopeo-image-push/
├── Dockerfile              # 构建镜像（含 skopeo v1.25）
├── docker/
│   ├── docker-compose.yml  # 上传工具 + zot 一键
│   └── zot/config.json     # zot 配置
├── k8s/
│   ├── namespace.yaml
│   ├── zot/                # zot 的 K8s 清单（deployment/service/pvc/secret/configmap）
│   └── uploader/           # 上传工具的 K8s 清单（deployment/service/ingress/pvc）
├── scripts/
│   └── deploy.sh           # 一键部署脚本（docker/compose/k8s）
├── web/                    # Go 后端 + 前端
│   ├── public.go           # HTTP / WebSocket / REST API（list-tags/inspect/copy/delete）
│   ├── upload.go           # 上传 v2（init/chunk/resume/complete/cancel、预分配+位图）
│   ├── images.go           # 镜像记录 sidecar JSON + GET/DELETE /images
│   ├── gc.go               # 闲置上传清理
│   ├── index.html          # 上传 + 镜像管理页面
│   └── static/             # 前端静态资源
├── cmd/                    # CLI 命令（server / version）
├── main.go                 # 入口
└── README.md
```

## 反向代理（统一前缀）

如果通过 nginx 挂在子路径（如 `/skopeo`），有两种方式，任选其一：

1. **推荐**：nginx 保留前缀 + 应用设置 `BASE_PATH=/skopeo`

```nginx
location /skopeo/ {
    proxy_pass http://127.0.0.1:8088;
    proxy_http_version 1.1;
    proxy_set_header Host $host;
    proxy_set_header X-Real-IP $remote_addr;
    # WebSocket（推送日志终端）
    proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection "upgrade";
    proxy_read_timeout 3600s;
    proxy_send_timeout 3600s;
}
```

启动应用时加 `-e BASE_PATH=/skopeo`，访问 `http://host/skopeo/`。

2. nginx 剥掉前缀 + 应用不设 `BASE_PATH`：

```nginx
location /skopeo/ {
    proxy_pass http://127.0.0.1:8088/;   # 结尾斜杠会剥掉 /skopeo
    proxy_http_version 1.1;
    proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection "upgrade";
    proxy_read_timeout 3600s;
}
```

> 反向代理必须透传 `Upgrade` / `Connection`，否则推送日志终端（WebSocket）无法连接。

## 常用命令

```bash
# 查看日志
docker logs -f skopeo-image-push

# 停止
docker stop skopeo-image-push

# Compose 停止/查看
cd docker && docker compose down
cd docker && docker compose logs -f
```

## 设计说明

- **为什么用 skopeo 而不是手写推送**：原项目（docker-tar-push-ui）手写了整套 OCI 推送逻辑，仅支持 docker-archive、串行无重试、不支持 OCI 格式。改用 skopeo 后，格式支持更全（docker-archive + OCI）、认证自动处理、性能更接近原生 docker push。
- **上传流程**：浏览器按 `init → chunk → complete` 分片上传 tar（服务端预分配文件 + offset 写，磁盘峰值 1× 文件大小）→ 后台校验整文件 sha256 → WebSocket 触发 → 容器内 `skopeo copy` → 推送到目标 Registry。
- **可续传**：分片位图与上传状态落在 `<UPLOAD_DIR>/.meta/`，服务端重启后仍可 `resume` 续传；闲置超过 `UPLOAD_GC_HOURS` 的上传会被自动清理。
- **可靠性**：所有 skopeo 执行带超时（`SKOPEO_TIMEOUT`，默认 30m）；`exit` 命令会真正终止正在运行的 skopeo 进程；推送成功后自动清理镜像包（`KEEP_UPLOADS=true` 可关闭）。

## License

[MIT](./LICENSE)
