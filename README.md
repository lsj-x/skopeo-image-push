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
│   ├── index.html          # 上传 + 镜像管理页面
│   └── static/             # 前端静态资源
├── cmd/                    # CLI 命令（server / version）
├── main.go                 # 入口
└── README.md
```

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
- **上传流程**：浏览器上传 tar → 服务端存 `/app/uploads` → WebSocket 触发 → 容器内 `skopeo copy` → 推送到目标 Registry。
- **可靠性**：所有 skopeo 执行带超时（`SKOPEO_TIMEOUT`，默认 30m）；`exit` 命令会真正终止正在运行的 skopeo 进程；推送成功后自动清理镜像包（`KEEP_UPLOADS=true` 可关闭）。

## License

[MIT](./LICENSE)
