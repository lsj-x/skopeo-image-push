#!/usr/bin/env bash
###############################################################################
# skopeo-image-push 一键部署脚本
#   支持三种模式：
#     docker   — 本地 Docker 构建 + 运行（适合开发/单机测试）
#     compose  — Docker Compose 一键启动（skopeo-image-push + zot Registry）
#     k8s      — 部署到 Kubernetes 集群（适合生产/测试集群）
#
# 用法示例：
#   ./deploy.sh docker                # 默认端口 8088
#   ./deploy.sh docker --port 9090    # 自定义宿主机端口
#   ./deploy.sh compose               # 前端 + zot 一键
#   ./deploy.sh k8s                   # 部署到 K8s（需 kubectl 且集群就绪）
#   ./deploy.sh k8s --namespace my-ns --tag my-registry/skopeo-image-push:v1
###############################################################################
set -euo pipefail

# ------------------- 默认配置 -------------------
MODE="${MODE:-docker}"            # docker | compose | k8s
PORT="${PORT:-8088}"
NAMESPACE="${NAMESPACE:-skopeo-image-push}"
IMAGE_TAG="${IMAGE_TAG:-skopeo-image-push:latest}"
REGISTRY="${REGISTRY:-}"          # 如 registry.example.com/myproj
BUILD_CONTEXT="."
DOCKERFILE="Dockerfile"
K8S_DIR="k8s"
ZOT_USER="${ZOT_USER:-admin}"
ZOT_PASS="${ZOT_PASS:-admin123}"
ADMIN_TOKEN="${ADMIN_TOKEN:-}"   # 可选：设置后所有 API/WS 请求必须携带该令牌

# ------------------- 工具函数 -------------------
log_info()  { echo -e "\033[32m[INFO]\033[0m $*"; }
log_warn()  { echo -e "\033[33m[WARN]\033[0m $*"; }
log_error() { echo -e "\033[31m[ERROR]\033[0m $*"; exit 1; }

usage() {
  cat <<EOF
用法: $0 [docker|compose|k8s] [选项]

模式:
  docker   本地 Docker 构建并运行（默认）
  compose  Docker Compose 一键启动（前端 + zot Registry）
  k8s      部署到 Kubernetes 集群（前端 + zot Registry）

通用选项:
  --port N            宿主机端口（docker/compose 模式，默认 8088）
  --namespace NS      K8s 命名空间（k8s 模式，默认 skopeo-image-push）
  --tag TAG           镜像标签（默认 skopeo-image-push:latest）
  --registry REG      镜像仓库前缀，如 registry.example.com/myproj
  --zot-user U        zot 默认用户名（k8s 模式，默认 admin）
  --zot-pass P        zot 默认密码（k8s 模式，默认 admin123）
  --admin-token T     访问令牌（docker 模式，设置后 API/WS 需携带该令牌）
  -h, --help          显示此帮助

示例:
  $0 docker --port 9090
  $0 compose
  $0 k8s --namespace prod --tag registry.example.com/skopeo-image-push:v1.0
  $0 k8s --zot-user admin --zot-pass mysecret
EOF
  exit 0
}

# ------------------- 参数解析 -------------------
POSITIONAL=()
while [[ $# -gt 0 ]]; do
  case "$1" in
    docker|compose|k8s) MODE="$1"; shift ;;
    --port)     PORT="$2"; shift 2 ;;
    --namespace) NAMESPACE="$2"; shift 2 ;;
    --tag)      IMAGE_TAG="$2"; shift 2 ;;
    --registry) REGISTRY="$2"; shift 2 ;;
    --zot-user) ZOT_USER="$2"; shift 2 ;;
    --zot-pass) ZOT_PASS="$2"; shift 2 ;;
    --admin-token) ADMIN_TOKEN="$2"; shift 2 ;;
    -h|--help)  usage ;;
    *)          POSITIONAL+=("$1"); shift ;;
  esac
done
set -- "${POSITIONAL[@]}"

# 如果指定了 registry，前缀到镜像标签
if [[ -n "${REGISTRY}" ]]; then
  IMAGE_TAG="${REGISTRY}/${IMAGE_TAG}"
fi

# ------------------- Docker 模式 -------------------
deploy_docker() {
  log_info "=== Docker 模式部署 skopeo-image-push ==="
  log_info "构建镜像: ${IMAGE_TAG}"

  if ! command -v docker &>/dev/null; then
    log_error "未安装 Docker，请先安装 Docker"
  fi

  # 构建镜像
  docker build \
    -t "${IMAGE_TAG}" \
    -f "${DOCKERFILE}" \
    "${BUILD_CONTEXT}"

  log_info "镜像构建完成: ${IMAGE_TAG}"

  # 停止并删除已存在的同名容器（如果有）
  if docker ps -a --format '{{.Names}}' | grep -q "^skopeo-image-push$"; then
    log_warn "检测到已存在的容器 skopeo-image-push，将停止并重建"
    docker stop skopeo-image-push >/dev/null 2>&1 || true
    docker rm skopeo-image-push >/dev/null 2>&1 || true
  fi

  # 运行容器（挂载 uploads 数据卷，服务端存储上传的 tar）
  docker volume create skopeo-image-push-uploads >/dev/null 2>&1 || true
  EXTRA_ENV=()
  if [[ -n "${ADMIN_TOKEN}" ]]; then
    EXTRA_ENV+=(-e "ADMIN_TOKEN=${ADMIN_TOKEN}")
  fi
  docker run -d \
    --name skopeo-image-push \
    --restart unless-stopped \
    -p "${PORT}:8088" \
    -v skopeo-image-push-uploads:/app/uploads \
    ${EXTRA_ENV[@]+"${EXTRA_ENV[@]}"} \
    "${IMAGE_TAG}"

  log_info "========================================================"
  log_info "部署完成！"
  log_info "访问地址: http://localhost:${PORT}/static/"
  log_info "镜像标签: ${IMAGE_TAG}"
  log_info "查看日志: docker logs -f skopeo-image-push"
  log_info "停止容器: docker stop skopeo-image-push"
  log_info "========================================================"
  log_info "提示: 上传目标 registry 需容器可访问；如目标在本机，请加 --network host 或 --add-host 映射"
}

# ------------------- Compose 模式 -------------------
deploy_compose() {
  log_info "=== Docker Compose 模式部署 skopeo-image-push + zot ==="

  if ! command -v docker &>/dev/null || ! command -v docker-compose &>/dev/null; then
    if ! docker compose version &>/dev/null; then
      log_error "未安装 Docker Compose"
    fi
  fi

  # 进入 docker/ 目录（compose 文件所在）
  cd "$(dirname "$0")/../docker"

  log_info "构建并启动服务（前端端口: ${PORT}，zot: 5000）"
  PORT="${PORT}" docker compose up -d --build

  log_info "========================================================"
  log_info "部署完成！"
  log_info "前端上传页面: http://localhost:${PORT}/static/"
  log_info "zot Registry: http://localhost:5000/v2/_catalog"
  log_info "zot Web UI:   http://localhost:8081/"
  log_info ""
  log_info "查看日志: docker compose logs -f"
  log_info "停止服务: docker compose down"
  log_info "========================================================"
}

# ------------------- K8s 模式 -------------------
deploy_k8s() {
  log_info "=== Kubernetes 模式部署 skopeo-image-push ==="

  if ! command -v kubectl &>/dev/null; then
    log_error "未安装 kubectl，请先安装 kubectl"
  fi

  if ! kubectl cluster-info &>/dev/null; then
    log_error "无法连接到 Kubernetes 集群，请检查 kubeconfig"
  fi

  # 确定最终镜像标签
  FINAL_TAG="${IMAGE_TAG}"

  # 1. 创建命名空间
  log_info "创建命名空间: ${NAMESPACE}"
  kubectl create namespace "${NAMESPACE}" --dry-run=client -o yaml | kubectl apply -f -

  # 2. 生成 zot 的 htpasswd 密码
  log_info "生成 zot 鉴权密码（用户: ${ZOT_USER}）"
  ZOT_HASH=$(openssl passwd -6 "${ZOT_PASS}" 2>/dev/null || htpasswd -nbBC 10 "${ZOT_USER}" "${ZOT_PASS}" 2>/dev/null | cut -d: -f2)
  if [[ -z "${ZOT_HASH}" ]]; then
    log_warn "无法生成密码哈希，将使用明文（不推荐）"
    ZOT_HTPASSWD="${ZOT_USER}:${ZOT_PASS}"
  else
    ZOT_HTPASSWD="${ZOT_USER}:${ZOT_HASH}"
  fi

  # 3. 创建 zot-htpasswd Secret
  log_info "创建 zot 鉴权 Secret"
  kubectl create secret generic zot-htpasswd \
    --from-literal=htpasswd="${ZOT_HTPASSWD}" \
    -n "${NAMESPACE}" \
    --dry-run=client -o yaml | kubectl apply -f -

  # 4. 部署 zot 资源（配置 -> PVC -> Deployment -> Service）
  log_info "部署 zot OCI Registry"
  sed "s/namespace: skopeo-image-push/namespace: ${NAMESPACE}/g" "${K8S_DIR}/zot/configmap.yaml" | kubectl apply -n "${NAMESPACE}" -f -
  kubectl apply -f "${K8S_DIR}/zot/pvc.yaml" -n "${NAMESPACE}"
  kubectl apply -f "${K8S_DIR}/zot/secret.yaml" -n "${NAMESPACE}"
  sed "s/namespace: skopeo-image-push/namespace: ${NAMESPACE}/g" "${K8S_DIR}/zot/deployment.yaml" | kubectl apply -n "${NAMESPACE}" -f -
  kubectl apply -f "${K8S_DIR}/zot/service.yaml" -n "${NAMESPACE}"

  # 5. 部署前端资源（Deployment -> Service -> Ingress）
  log_info "部署 skopeo-image-push 前端"
  sed -e "s#image: skopeo-image-push:latest#image: ${FINAL_TAG}#g" \
      -e "s/namespace: skopeo-image-push/namespace: ${NAMESPACE}/g" \
      "${K8S_DIR}/uploader/deployment.yaml" | kubectl apply -n "${NAMESPACE}" -f -
  kubectl apply -f "${K8S_DIR}/uploader/service.yaml" -n "${NAMESPACE}"

  # Ingress 可选
  if [[ -f "${K8S_DIR}/uploader/ingress.yaml" ]]; then
    log_info "部署 Ingress（如需域名，请先编辑 k8s/uploader/ingress.yaml）"
    sed "s/namespace: skopeo-image-push/namespace: ${NAMESPACE}/g" "${K8S_DIR}/uploader/ingress.yaml" | kubectl apply -n "${NAMESPACE}" -f - || \
      log_warn "Ingress 应用失败，请检查域名或 Ingress Controller 是否可用"
  fi

  # 6. 等待 Pod 就绪
  log_info "等待 zot 和 skopeo-image-push Pod 就绪..."
  kubectl rollout status deployment/zot -n "${NAMESPACE}" --timeout=180s
  kubectl rollout status deployment/skopeo-image-push -n "${NAMESPACE}" --timeout=120s

  # 7. 显示访问方式
  log_info "========================================================"
  log_info "部署完成！"
  log_info "命名空间: ${NAMESPACE}"
  log_info "前端镜像: ${FINAL_TAG}"
  log_info "zot 镜像: lsj171/zot:latest"
  log_info ""
  log_info "访问方式:"
  log_info "  1. NodePort: http://<节点IP>:30080/static/"
  log_info "  2. Port-Forward: kubectl port-forward -n ${NAMESPACE} svc/skopeo-image-push 8088:8088"
  log_info "     然后访问: http://localhost:8088/static/"
  log_info ""
  log_info "查看 Pod: kubectl get pods -n ${NAMESPACE} -l app=skopeo-image-push"
  log_info "查看 zot Pod: kubectl get pods -n ${NAMESPACE} -l app=zot"
  log_info "查看日志: kubectl logs -f -n ${NAMESPACE} deployment/skopeo-image-push"
  log_info "========================================================"
}

# ------------------- 入口 -------------------
case "${MODE}" in
  docker)
    deploy_docker
    ;;
  compose)
    deploy_compose
    ;;
  k8s)
    deploy_k8s
    ;;
  *)
    log_error "未知模式: ${MODE}，支持 docker、compose 或 k8s"
    usage
    ;;
esac
