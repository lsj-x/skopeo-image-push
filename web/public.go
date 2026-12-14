package web

import (
	"bytes"
	"context"
	"crypto/tls"
	"embed"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/olahol/melody"
	"github.com/silenceper/log"
)

//go:embed index.html static/*
var staticFiles embed.FS

var (
	mu sync.Mutex

	// adminToken 访问令牌：设置后所有 API/WS 请求必须携带
	// （请求头 X-Admin-Token 或 query 参数 token），留空则不鉴权（仅限内网使用）
	adminToken = os.Getenv("ADMIN_TOKEN")
	// keepUploads 为 true 时推送成功后不自动删除镜像包（默认自动删除，失败时保留以便重试）
	keepUploads = os.Getenv("KEEP_UPLOADS") == "true"
	// skopeoTimeout 单条 skopeo 命令的最长执行时间，防止 skopeo 卡死导致 handler 永久挂起（默认 60 分钟）
	skopeoTimeout = envDuration("SKOPEO_TIMEOUT", 60*time.Minute)
	// skopeoTmpDir skopeo 临时目录（v3：强制 --tmpdir，避免写入容器临时层）
	skopeoTmpDir = envString("SKOPEO_TMPDIR", "/app/tmp")
	// skopeoRetryTimes skopeo 网络重试次数（v3：--retry-times，默认 3）
	skopeoRetryTimes = envInt("SKOPEO_RETRY_TIMES", 3)

	// v3：四维并发限流配置（全部可通过环境变量覆盖）
	maxUploadConcurrency   = envInt("MAX_UPLOAD_CONCURRENCY", 3)
	maxPushConcurrency     = envInt("MAX_PUSH_CONCURRENCY", 2)
	maxPullConcurrency     = envInt("MAX_PULL_CONCURRENCY", 2)
	maxDownloadConcurrency = envInt("MAX_DOWNLOAD_CONCURRENCY", 3)

	// v3：推送任务 worker 池（上限 MAX_PUSH_CONCURRENCY）
	pushJobs    = make(chan pushJob, 64)
	pushRunning int32
	// v3：导出（拉镜像到本地）任务 worker 池（上限 MAX_PULL_CONCURRENCY）
	pullJobs    = make(chan pullJob, 64)
	pullRunning int32

	// v3：上传分片并发限制（每个 /api/upload/chunk 请求占用一个并发位）
	uploadSlots = make(chan struct{}, maxUploadConcurrency)

	// v3：浏览器文件下载流并发限制
	downloadSlots   = make(chan struct{}, envInt("MAX_DOWNLOAD_CONCURRENCY", 3))
	downloadRunning int32

	// v3.1：VISIBLE_PAGES 控制左侧导航功能显示（逗号分隔白名单，留空=全部显示）
	visiblePages = parseVisiblePages(os.Getenv("VISIBLE_PAGES"))
)

// pushJob 推送任务：交给 worker 池执行（受 MAX_PUSH_CONCURRENCY 限流）。
type pushJob struct {
	s                *melody.Session
	taskID           string // v3：任务日志隔离标识（空则回退到直连 session）
	tarFile          string
	dest             string
	tlsVerify        string
	username         string
	password         string
	deleteAfter      bool
	parallel         int    // v3：--image-parallel-copies 并发层数
	archiveTransport string // 归档传输格式：docker-archive（默认）/ oci-archive
}

// parseArchiveTransport 从 image-push 命令尾部解析归档传输格式。
// 新格式在 taskID 之前新增 <transport>（docker-archive/oci-archive）字段：
// image-push <tar> <repo> <prefix> <image> <tag> <user> <pass> <skipSSL> <deleteAfter> <transport> <taskID> <parallel>
// 旧格式（无 transport）taskID 直接在第 10 位，解析逻辑不动旧命令也能继续工作。
func parseArchiveTransport(parts []string) string {
	if len(parts) >= 11 && (parts[10] == "docker-archive" || parts[10] == "oci-archive") {
		return parts[10]
	}
	return archiveTransportDefault
}

// skopeoHelpOnce 懒加载 skopeo copy --help 输出，用于探测当前版本支持哪些参数。
var (
	skopeoHelpOnce sync.Once
	skopeoHelpText string
)

// skopeoSupports 判断当前 skopeo 是否支持某参数。
// 注意：--tmpdir 是全局参数，只出现在 `skopeo --help`；--all/--retry-times/
// --image-parallel-copies 是 copy 子命令参数，出现在 `skopeo copy --help`。
// 因此合并两处帮助文本一起判断，避免全局参数被误判为"不支持"。
func skopeoSupports(flag string) bool {
	skopeoHelpOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		copyHelp, _ := exec.CommandContext(ctx, "skopeo", "copy", "--help").CombinedOutput()
		rootHelp, _ := exec.CommandContext(ctx, "skopeo", "--help").CombinedOutput()
		skopeoHelpText = string(copyHelp) + "\n" + string(rootHelp)
	})
	return strings.Contains(skopeoHelpText, flag)
}

// skopeoCopyArgs 构造统一的 skopeo copy 参数（v3 需求 8）：
// 强制 --all（全架构）、--retry-times、--image-parallel-copies；
// 临时目录可用时追加 --tmpdir，避免写入容器临时层。extra 为各调用方的 TLS/凭据参数。
// 以上参数均按当前 skopeo 版本能力探测结果拼接，兼容旧版本。
func skopeoCopyArgs(extra []string, parallel int, src, dst string) []string {
	return skopeoCopyArgsWithSupport(extra, parallel, src, dst, skopeoSupports)
}

func skopeoCopyArgsWithSupport(extra []string, parallel int, src, dst string, supports func(string) bool) []string {
	if parallel <= 0 {
		parallel = 4
	}
	args := []string{"copy"}
	if supports("--all") {
		args = append(args, "--all")
	}
	if supports("--retry-times") {
		args = append(args, "--retry-times", strconv.Itoa(skopeoRetryTimes))
	}
	if supports("--image-parallel-copies") {
		args = append(args, "--image-parallel-copies", strconv.Itoa(parallel))
	}
	args = append(args, extra...)
	if st, err := os.Stat(skopeoTmpDir); err == nil && st.IsDir() && supports("--tmpdir") {
		args = append(args, "--tmpdir", skopeoTmpDir)
	}
	return append(args, src, dst)
}

// pullJob 导出任务：拉取镜像到本地下载区（受 MAX_PULL_CONCURRENCY 限流）。
type pullJob struct {
	taskID           string
	src              string
	saveTo           string
	username         string
	password         string
	parallel         int
	skipTLS          bool
	archiveRef       string // docker-archive 内的镜像名:标签（空则不加引用）
	archiveTransport string // 归档传输格式：docker-archive（默认）/ oci-archive
}

func envDuration(key string, def time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}

// authMiddleware 访问令牌校验（ADMIN_TOKEN 未设置时直接放行）
func authMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if adminToken == "" {
			c.Next()
			return
		}
		token := c.GetHeader("X-Admin-Token")
		if token == "" {
			token = c.Query("token")
		}
		if token != adminToken {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "unauthorized: 缺少或错误的访问令牌"})
			return
		}
		c.Next()
	}
}

// redactCommand 日志打印前对命令中的密码字段脱敏
// （image-push <镜像包> <仓库> <前缀> <镜像名> <tag> <账号> <密码> <skipSSL> [deleteAfter]）
func redactCommand(msg string) string {
	parts := strings.Fields(msg)
	if len(parts) >= 9 && parts[0] == "image-push" {
		if parts[7] != "" && parts[7] != emptyCredPlaceholder {
			parts[7] = "***"
		}
		return strings.Join(parts, " ")
	}
	return msg
}

// emptyCredPlaceholder 命令中“账号/密码留空”的占位符。
// 命令按空格分隔，空字段会被 strings.Fields 折叠并导致后续字段整体左移，
// 因此前端在不需要认证时用 - 占位，后端解析时再还原为空。
const emptyCredPlaceholder = "-"

// credValue 把命令中的账号/密码占位符还原为空字符串。
func credValue(v string) string {
	if v == emptyCredPlaceholder {
		return ""
	}
	return v
}

// pageKeys 左侧导航功能固定集合（顺序与前端导航一致）
var pageKeys = []string{"upload", "manage", "pull", "records", "help"}

// parseVisiblePages 解析 VISIBLE_PAGES 环境变量：逗号分隔白名单，留空=全部显示。
// 未知 key 忽略，未列出的功能隐藏。
func parseVisiblePages(v string) map[string]bool {
	m := make(map[string]bool, len(pageKeys))
	if strings.TrimSpace(v) == "" {
		for _, k := range pageKeys {
			m[k] = true
		}
		return m
	}
	known := make(map[string]bool, len(pageKeys))
	for _, k := range pageKeys {
		known[k] = true
	}
	for _, part := range strings.Split(v, ",") {
		k := strings.ToLower(strings.TrimSpace(part))
		if known[k] {
			m[k] = true
		}
	}
	return m
}

// apiPagesHandler GET /api/pages -> 左侧功能显示开关（v3.1：VISIBLE_PAGES 环境变量控制）
func apiPagesHandler(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"ok": true, "pages": visiblePages})
}

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool {
		return true // 允许所有来源
	},
}

// redactLogPath 脱敏访问日志 URL 中的敏感查询参数（token/pass/password），
// 避免 ADMIN_TOKEN 与仓库密码明文落盘。
func redactLogPath(path string) string {
	i := strings.IndexByte(path, '?')
	if i < 0 {
		return path
	}
	q := path[i+1:]
	parts := strings.Split(q, "&")
	for j, p := range parts {
		key := p
		if k := strings.IndexByte(p, '='); k >= 0 {
			key = p[:k]
		}
		switch key {
		case "token", "pass", "password":
			parts[j] = key + "=***"
		}
	}
	return path[:i] + "?" + strings.Join(parts, "&")
}

func Server(port string) {
	r := gin.New()
	r.Use(gin.Recovery())
	// 与 gin.Default 的日志格式一致，但脱敏 URL 里的 token 查询参数
	r.Use(gin.LoggerWithFormatter(func(param gin.LogFormatterParams) string {
		var statusColor, methodColor, resetColor string
		if param.IsOutputColor() {
			statusColor = param.StatusCodeColor()
			methodColor = param.MethodColor()
			resetColor = param.ResetColor()
		}
		if param.Latency > time.Minute {
			param.Latency = param.Latency.Truncate(time.Second)
		}
		return fmt.Sprintf("[GIN] %v |%s %3d %s| %13v | %15s |%s %-7s %s %#v\n%s",
			param.TimeStamp.Format("2006/01/02 - 15:04:05"),
			statusColor, param.StatusCode, resetColor,
			param.Latency,
			param.ClientIP,
			methodColor, param.Method, resetColor,
			redactLogPath(param.Path),
			param.ErrorMessage,
		)
	}))
	log.SetLogLevel(log.Level(log.LevelInfo))
	// 静态文件目录（BASE_PATH 支持反代前缀，如 /skopeo）
	r.GET(serverBasePath+"/", func(c *gin.Context) {
		c.Redirect(http.StatusMovedPermanently, serverBasePath+"/static")
	})
	r.StaticFS(serverBasePath+"/static", http.FS(staticFiles))

	// 所有 API / WebSocket 路由统一走访问令牌校验（ADMIN_TOKEN 未设置时放行）
	api := r.Group(serverBasePath, authMiddleware())
	{
		// 上传 v2（init/chunk/resume/complete/cancel）+ 镜像记录
		registerUploadRoutes(api)

		// v3 全局文件列表（tasks / local_repo / downloads 拍平）
		api.GET("/api/files", apiFilesHandler)
		api.DELETE("/api/files", apiDeleteFilesHandler)        // v3：删除/清空（活跃文件拦截）
		api.GET("/api/files/download", apiFileDownloadHandler) // v3.1：文件下载（三轨存储区）

		// --- 对标 skopeo 的 REST API（镜像管理） ---
		api.GET("/api/tags", apiListTags)                            // skopeo list-tags
		api.POST("/api/inspect", apiInspect)                         // skopeo inspect
		api.POST("/api/copy", apiCopy)                               // skopeo copy (registry->registry)
		api.POST("/api/delete", apiDelete)                           // skopeo delete
		api.GET("/api/usage", apiUsageHandler)                       // 上传目录磁盘占用统计
		api.POST("/api/registry-test", registryTestHandler)          // 测试仓库连通性
		api.POST("/api/registry-auth-test", registryAuthTestHandler) // 测试账号登录
		api.GET("/api/status", apiStatusHandler)                     // v3：四维队列实时状态
		api.GET("/api/pages", apiPagesHandler)                       // v3.1：左侧功能显示开关（VISIBLE_PAGES）

		// v3 镜像下载工作台
		api.POST("/api/pull", apiPullHandler)                      // 创建导出任务（导出队列限流）
		api.GET("/api/pull/:taskId/file", apiPullFileHandler)      // 流式下载导出文件（下载限流）
		api.GET("/api/pull/:taskId/log", apiPullLogHandler)        // 任务日志快照
		api.GET("/api/tasks/:taskId/status", apiTaskStatusHandler) // 任务运行状态（前端关闭日志标签前查询）

		// WebSocket 路由
		m := melody.New() // melody用于实现WebSocket功能
		m.HandleConnect(func(s *melody.Session) {
			// v3：连接可携带 ?taskId=，只接收该任务的日志（日志精准隔离）
			taskID := strings.TrimSpace(s.Request.URL.Query().Get("taskId"))
			if taskID != "" {
				s.Set("taskId", taskID)
				snap := taskLogSubscribe(taskID, s)
				log.Infof("WebSocket 订阅任务日志: %s", taskID)
				if len(snap) == 0 {
					_ = s.Write([]byte("[等待] 任务 " + taskID + " 暂无日志\n"))
				} else {
					_ = s.Write(snap)
				}
				return
			}
			// 全局终端：发送帮助信息
			if err := s.Write([]byte(help())); err != nil {
				log.Errorf("Failed to send help message: %v", err)
			}
		})
		m.HandleDisconnect(func(s *melody.Session) {
			taskLogUnsubscribeAll(s)
		})
		m.HandleMessage(func(s *melody.Session, msg []byte) { // 处理来自WebSocket的消息
			log.Infof("Received message: %s", redactCommand(string(msg)))
			if err := handleCommand(s, string(msg)); err != nil {
				log.Errorf("执行命令出错: %v", err)
				s.Write([]byte(fmt.Sprintf("[ERROR]: %s\n", err)))
			}
		})
		api.GET("/webterminal", func(c *gin.Context) {
			m.HandleRequest(c.Writer, c.Request) // 访问 /webterminal 时将转交给melody处理
		})
	}
	startGCLoop()
	go startPushWorkers()
	go startPullWorkers()
	_ = os.MkdirAll(skopeoTmpDir, 0o755) // v3：确保 --tmpdir 可用（失败则 skopeo 不带该参数）
	r.Run(":" + port)
}

// acquireUploadSlot 获取上传分片并发位；超过 MAX_UPLOAD_CONCURRENCY 时返回 false（由调用方 429）。
func acquireUploadSlot() bool {
	select {
	case uploadSlots <- struct{}{}:
		return true
	default:
		return false
	}
}

// releaseUploadSlot 释放一次上传分片并发位。
func releaseUploadSlot() {
	<-uploadSlots
}

// acquireDownloadSlot 获取浏览器下载流并发位；超过 MAX_DOWNLOAD_CONCURRENCY 时返回 false（由调用方 429）。
func acquireDownloadSlot() bool {
	select {
	case downloadSlots <- struct{}{}:
		atomic.AddInt32(&downloadRunning, 1)
		return true
	default:
		return false
	}
}

// releaseDownloadSlot 释放一次浏览器下载流并发位。
func releaseDownloadSlot() {
	<-downloadSlots
	atomic.AddInt32(&downloadRunning, -1)
}

// GET /api/usage -> 当前上传目录占用统计（文件数 + 总大小）
func apiUsageHandler(c *gin.Context) {
	bytes, files := totalUploadUsage()
	c.JSON(http.StatusOK, gin.H{"ok": true, "files": files, "bytes": bytes})
}

// totalUploadUsage 统计各存储区（tasks / local_repo / downloads）下的镜像文件总大小与数量。
func totalUploadUsage() (int64, int) {
	var total int64
	count := 0
	roots := []string{tasksRoot, localRepoDir, downloadDir}
	for _, root := range roots {
		collectUsageFiles(root, func(p string) {
			base := filepath.Base(p)
			if strings.HasSuffix(base, ".json") || strings.HasSuffix(base, ".bitmap") || strings.HasSuffix(base, ".tmp") {
				return
			}
			if info, err := os.Stat(p); err == nil {
				total += info.Size()
				count++
			}
		})
	}
	return total, count
}

// collectUsageFiles 递归收集目录下非隐藏文件的绝对路径。
func collectUsageFiles(dir string, fn func(string)) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() {
			collectUsageFiles(filepath.Join(dir, e.Name()), fn)
			continue
		}
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		fn(filepath.Join(dir, e.Name()))
	}
}

// queueStatus 单个队列的进行中/等待数/上限。
type queueStatus struct {
	InProgress int `json:"inProgress"`
	Waiting    int `json:"waiting"`
	Limit      int `json:"limit"`
}

// apiStatusHandler 返回四维队列（上传/推送/导出/下载）的实时状态。
// 超限强推时由限流层直接 429，此处仅上报各队列实时数据。
func apiStatusHandler(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"ok":     true,
		"upload": queueStatus{InProgress: len(uploadSlots), Waiting: 0, Limit: maxUploadConcurrency},
		"push":   queueStatus{InProgress: int(atomic.LoadInt32(&pushRunning)), Waiting: len(pushJobs), Limit: maxPushConcurrency},
		"pull":   queueStatus{InProgress: int(atomic.LoadInt32(&pullRunning)), Waiting: len(pullJobs), Limit: maxPullConcurrency},
		"download": queueStatus{
			InProgress: int(atomic.LoadInt32(&downloadRunning)),
			Waiting:    0,
			Limit:      maxDownloadConcurrency,
		},
	})
}

// redactCreds 把 "user:password" 形式的凭据脱敏为 "user:***"。
func redactCreds(creds string) string {
	if i := strings.IndexByte(creds, ':'); i >= 0 {
		return creds[:i+1] + "***"
	}
	return "***"
}

// redactArgs 返回参数副本，仅把 --creds 后的值脱敏（不修改原切片）。
func redactArgs(args []string) []string {
	out := make([]string, len(args))
	copy(out, args)
	for i := 0; i+1 < len(out); i++ {
		if out[i] == "--creds" || strings.HasSuffix(out[i], "-creds") {
			out[i+1] = redactCreds(out[i+1])
		}
	}
	return out
}

func redactedCommand(args []string) string {
	return "skopeo " + strings.Join(redactArgs(args), " ")
}

// redactStderr 把错误输出中出现的明文密码替换为 ***（skopeo 可能回显凭据）。
func redactStderr(stderr string, args []string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] != "--creds" && !strings.HasSuffix(args[i], "-creds") {
			continue
		}
		creds := args[i+1]
		j := strings.IndexByte(creds, ':')
		if j < 0 || j+1 >= len(creds) {
			continue
		}
		if pass := creds[j+1:]; pass != "" {
			stderr = strings.ReplaceAll(stderr, pass, "***")
		}
	}
	return stderr
}

// ======================= 对标 skopeo 的 REST API =======================
// 统一的 skopeo 执行帮助：返回 stdout 字符串（含 stderr 合并到 error）
// 带超时保护（SKOPEO_TIMEOUT，默认 1h），防止 skopeo 卡死导致 HTTP handler 永久挂起
func stderrSummary(stderr string, args []string) string {
	const maxBytes = 2 * 1024
	stderr = strings.TrimSpace(redactStderr(stderr, args))
	if len(stderr) > maxBytes {
		stderr = stderr[len(stderr)-maxBytes:]
	}
	return stderr
}

func runSkopeo(args []string) (string, error) {
	out, _, err := runSkopeoCapture(args)
	return out, err
}

func runSkopeoCapture(args []string) (string, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), skopeoTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "skopeo", args...)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		// 安全：错误信息会直接回传给前端/日志，必须对 --creds 密码脱敏
		safeArgs := strings.Join(redactArgs(args), " ")
		if ctx.Err() == context.DeadlineExceeded {
			return "", stderr.String(), fmt.Errorf("skopeo %s 执行超时（超过 %s，可用 SKOPEO_TIMEOUT 调整）", safeArgs, skopeoTimeout)
		}
		return "", stderr.String(), fmt.Errorf("skopeo %s failed: %s", safeArgs, strings.TrimSpace(redactStderr(stderr.String(), args)))
	}
	return stdout.String(), stderr.String(), nil
}

// 构造带认证的 docker:// 镜像地址 + 公共参数
func skopeoDest(registry, user, pass string) (string, string) {
	r := strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(registry, "https://"), "http://"), "/")
	creds := ""
	if user != "" || pass != "" {
		creds = user + ":" + pass
	}
	return r, creds
}

// GET /api/tags?registry=&image=&user=&pass=&tls=  -> skopeo list-tags
func apiListTags(c *gin.Context) {
	registry := c.Query("registry")
	image := c.Query("image")
	user := c.Query("user")
	pass := c.Query("pass")
	tls := c.DefaultQuery("tls", "false")

	if registry == "" || image == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缺少 registry 或 image"})
		return
	}
	r, creds := skopeoDest(registry, user, pass)
	args := []string{"list-tags", "--tls-verify=" + tls}
	if creds != "" {
		args = append(args, "--creds", creds)
	}
	args = append(args, fmt.Sprintf("docker://%s/%s", r, image))

	out, err := runSkopeo(args)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	// skopeo list-tags 输出 JSON
	var result map[string]interface{}
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		c.JSON(http.StatusOK, gin.H{"raw": out})
		return
	}
	c.JSON(http.StatusOK, result)
}

// POST /api/inspect {registry,image,tag,user,pass,tls} -> skopeo inspect
func apiInspect(c *gin.Context) {
	var req struct {
		Registry string `json:"registry"`
		Image    string `json:"image"`
		Tag      string `json:"tag"`
		User     string `json:"user"`
		Pass     string `json:"pass"`
		TLS      string `json:"tls"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求体错误: " + err.Error()})
		return
	}
	if req.Registry == "" || req.Image == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缺少 registry 或 image"})
		return
	}
	r, creds := skopeoDest(req.Registry, req.User, req.Pass)
	if req.TLS == "" {
		req.TLS = "false"
	}
	ref := fmt.Sprintf("%s/%s", r, req.Image)
	if req.Tag != "" {
		ref += ":" + req.Tag
	}
	args := []string{"inspect", "--tls-verify=" + req.TLS}
	if creds != "" {
		args = append(args, "--creds", creds)
	}
	args = append(args, fmt.Sprintf("docker://%s", ref))

	out, err := runSkopeo(args)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	var result map[string]interface{}
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		c.JSON(http.StatusOK, gin.H{"raw": out})
		return
	}
	c.JSON(http.StatusOK, result)
}

type apiCopyRequest struct {
	SrcRegistry string `json:"srcRegistry"`
	SrcImage    string `json:"srcImage"`
	SrcTag      string `json:"srcTag"`
	SrcUser     string `json:"srcUser"`
	SrcPass     string `json:"srcPass"`
	DstRegistry string `json:"dstRegistry"`
	DstImage    string `json:"dstImage"`
	DstTag      string `json:"dstTag"`
	DstUser     string `json:"dstUser"`
	DstPass     string `json:"dstPass"`
	TLS         string `json:"tls"`
}

func buildAPICopyArgs(req apiCopyRequest, supports func(string) bool) []string {
	sr, screds := skopeoDest(req.SrcRegistry, req.SrcUser, req.SrcPass)
	dr, dcreds := skopeoDest(req.DstRegistry, req.DstUser, req.DstPass)
	tls := req.TLS
	if tls == "" {
		tls = "false"
	}
	srcRef := fmt.Sprintf("%s/%s", sr, req.SrcImage)
	if req.SrcTag != "" {
		srcRef += ":" + req.SrcTag
	}
	dstRef := fmt.Sprintf("%s/%s", dr, req.DstImage)
	if req.DstTag != "" {
		dstRef += ":" + req.DstTag
	}
	extra := []string{"--src-tls-verify=" + tls, "--dest-tls-verify=" + tls}
	if screds != "" {
		extra = append(extra, "--src-creds", screds)
	}
	if dcreds != "" {
		extra = append(extra, "--dest-creds", dcreds)
	}
	return skopeoCopyArgsWithSupport(extra, 4, "docker://"+srcRef, "docker://"+dstRef, supports)
}

// POST /api/copy {src..., dst..., tls} -> skopeo copy (registry->registry)
// 异步执行，返回任务 id；进度可后续扩展
func apiCopy(c *gin.Context) {
	var req apiCopyRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求体错误: " + err.Error()})
		return
	}
	if req.SrcRegistry == "" || req.SrcImage == "" || req.DstRegistry == "" || req.DstImage == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缺少源/目标 registry 或 image"})
		return
	}
	args := buildAPICopyArgs(req, skopeoSupports)
	command := redactedCommand(args)

	// 同步执行并返回结果（registry->registry 通常较快；大镜像可后续改异步）
	out, stderr, err := runSkopeoCapture(args)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error(), "command": command, "detail": stderrSummary(stderr, args)})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "复制成功", "output": out, "command": command, "detail": stderrSummary(stderr, args)})
}

// resolveDeleteTag 将空/空白 tag 规范化为 latest，与前端“留空=最新”的提示保持一致。
func resolveDeleteTag(raw string) string {
	if tag := strings.TrimSpace(raw); tag != "" {
		return tag
	}
	return "latest"
}

// POST /api/delete {registry,image,tag,user,pass,tls} -> skopeo delete
func apiDelete(c *gin.Context) {
	var req struct {
		Registry string `json:"registry"`
		Image    string `json:"image"`
		Tag      string `json:"tag"`
		User     string `json:"user"`
		Pass     string `json:"pass"`
		TLS      string `json:"tls"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求体错误: " + err.Error()})
		return
	}
	if req.Registry == "" || req.Image == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缺少 registry 或 image"})
		return
	}
	tag := resolveDeleteTag(req.Tag)
	r, creds := skopeoDest(req.Registry, req.User, req.Pass)
	if req.TLS == "" {
		req.TLS = "false"
	}
	ref := fmt.Sprintf("%s/%s:%s", r, req.Image, tag)
	args := []string{"delete", "--tls-verify=" + req.TLS}
	if creds != "" {
		args = append(args, "--creds", creds)
	}
	args = append(args, fmt.Sprintf("docker://%s", ref))

	out, err := runSkopeo(args)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "删除成功", "output": out})
}

// ===== 仓库连通性 / 登录测试（服务端发起，规避浏览器 CORS 与网络隔离）=====

// normalizeRegistry 去掉 scheme 前缀和尾部斜杠，得到 host[:port]
func normalizeRegistry(raw string) string {
	raw = strings.TrimSpace(raw)
	raw = strings.TrimPrefix(raw, "https://")
	raw = strings.TrimPrefix(raw, "http://")
	return strings.TrimSuffix(raw, "/")
}

// registryScheme 根据输入与 skipSSL 决定优先使用的 scheme
func registryScheme(raw string, skipSSL bool) string {
	r := strings.TrimSpace(raw)
	if strings.HasPrefix(r, "https://") {
		return "https"
	}
	if strings.HasPrefix(r, "http://") {
		return "http"
	}
	if skipSSL {
		return "http" // 勾选跳过 TLS 的多为 HTTP 明文 / 自签
	}
	return "https"
}

// newRegistryClient 构造带超时与 TLS 配置的 HTTP 客户端
func newRegistryClient(skipSSL bool, timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: skipSSL},
		},
	}
}

// POST /api/registry-test {registry, skipSSL} -> 测试仓库网卡通不通
func registryTestHandler(c *gin.Context) {
	var req struct {
		Registry string `json:"registry"`
		SkipSSL  bool   `json:"skipSSL"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "请求体错误: " + err.Error()})
		return
	}
	registry := normalizeRegistry(req.Registry)
	if registry == "" {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "registry 地址为空"})
		return
	}

	logs := []string{}
	addLog := func(format string, args ...interface{}) {
		logs = append(logs, fmt.Sprintf(format, args...))
	}

	// 候选 scheme：显式指定则只试该 scheme，否则按 skipSSL 排序两种都试
	var schemes []string
	if r := strings.TrimSpace(req.Registry); strings.HasPrefix(r, "http://") || strings.HasPrefix(r, "https://") {
		schemes = []string{registryScheme(req.Registry, req.SkipSSL)}
	} else if req.SkipSSL {
		schemes = []string{"http", "https"}
	} else {
		schemes = []string{"https", "http"}
	}

	client := newRegistryClient(req.SkipSSL, 5*time.Second)
	for _, scheme := range schemes {
		url := scheme + "://" + registry + "/v2/"
		addLog("尝试 %s ...", url)
		start := time.Now()
		resp, err := client.Get(url)
		latency := time.Since(start)
		if err != nil {
			addLog("  失败: %s", err.Error())
			continue
		}
		resp.Body.Close()
		addLog("  连接成功，HTTP %d，耗时 %dms", resp.StatusCode, latency.Milliseconds())
		c.JSON(http.StatusOK, gin.H{
			"ok": true, "reachable": true, "url": url,
			"status": resp.StatusCode, "latencyMs": latency.Milliseconds(), "logs": logs,
		})
		return
	}
	addLog("所有地址均不可达，请检查网络 / 防火墙 / 地址端口")
	c.JSON(http.StatusOK, gin.H{"ok": false, "reachable": false, "logs": logs})
}

// POST /api/registry-auth-test {registry, skipSSL, username, password} -> 测试账号能否登录仓库
func registryAuthTestHandler(c *gin.Context) {
	var req struct {
		Registry string `json:"registry"`
		SkipSSL  bool   `json:"skipSSL"`
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "请求体错误: " + err.Error()})
		return
	}
	registry := normalizeRegistry(req.Registry)
	if registry == "" {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "registry 地址为空"})
		return
	}

	logs := []string{}
	addLog := func(format string, args ...interface{}) {
		logs = append(logs, fmt.Sprintf(format, args...))
	}

	scheme := registryScheme(req.Registry, req.SkipSSL)
	base := scheme + "://" + registry
	client := newRegistryClient(req.SkipSSL, 8*time.Second)
	addLog("测试登录 %s （账号: %s）", base, req.Username)

	v2URL := base + "/v2/"
	httpReq, _ := http.NewRequest(http.MethodGet, v2URL, nil)
	httpReq.SetBasicAuth(req.Username, req.Password)
	start := time.Now()
	resp, err := client.Do(httpReq)
	if err != nil {
		addLog("连接失败: %s", err.Error())
		c.JSON(http.StatusOK, gin.H{"ok": false, "authed": false, "logs": logs})
		return
	}
	latency := time.Since(start)
	challenge := resp.Header.Get("WWW-Authenticate")
	resp.Body.Close()

	// 200：Basic 认证直接通过
	if resp.StatusCode == http.StatusOK {
		addLog("登录成功（HTTP 200，耗时 %dms）", latency.Milliseconds())
		c.JSON(http.StatusOK, gin.H{"ok": true, "authed": true, "status": resp.StatusCode, "latencyMs": latency.Milliseconds(), "logs": logs})
		return
	}

	// 401 且带 Bearer 挑战：走 token 流程（Docker Hub / ACR 等）
	if resp.StatusCode == http.StatusUnauthorized && strings.HasPrefix(challenge, "Bearer") {
		realm := extractChallengeParam(challenge, "realm")
		service := extractChallengeParam(challenge, "service")
		if realm != "" {
			addLog("registry 使用 Bearer token 认证，获取 token ...")
			tokenURL := realm
			if service != "" {
				tokenURL += "?service=" + service
			}
			tokenReq, _ := http.NewRequest(http.MethodGet, tokenURL, nil)
			tokenReq.SetBasicAuth(req.Username, req.Password)
			tresp, terr := client.Do(tokenReq)
			if terr != nil {
				addLog("获取 token 失败: %s", terr.Error())
				c.JSON(http.StatusOK, gin.H{"ok": false, "authed": false, "logs": logs})
				return
			}
			var tokenData struct {
				Token       string `json:"token"`
				AccessToken string `json:"access_token"`
			}
			_ = json.NewDecoder(tresp.Body).Decode(&tokenData)
			tresp.Body.Close()
			tok := tokenData.Token
			if tok == "" {
				tok = tokenData.AccessToken
			}
			if tresp.StatusCode != http.StatusOK || tok == "" {
				addLog("获取 token 失败（HTTP %d），账号或密码可能错误", tresp.StatusCode)
				c.JSON(http.StatusOK, gin.H{"ok": false, "authed": false, "logs": logs})
				return
			}
			addLog("获取 token 成功，验证 ...")
			bearerReq, _ := http.NewRequest(http.MethodGet, v2URL, nil)
			bearerReq.Header.Set("Authorization", "Bearer "+tok)
			bresp, berr := client.Do(bearerReq)
			if berr != nil {
				addLog("验证失败: %s", berr.Error())
				c.JSON(http.StatusOK, gin.H{"ok": false, "authed": false, "logs": logs})
				return
			}
			bresp.Body.Close()
			if bresp.StatusCode == http.StatusOK {
				addLog("登录成功（Bearer token，耗时 %dms）", time.Since(start).Milliseconds())
				c.JSON(http.StatusOK, gin.H{"ok": true, "authed": true, "logs": logs})
				return
			}
			addLog("登录失败（HTTP %d）", bresp.StatusCode)
			c.JSON(http.StatusOK, gin.H{"ok": false, "authed": false, "logs": logs})
			return
		}
	}

	addLog("登录失败（HTTP %d，账号或密码错误）", resp.StatusCode)
	c.JSON(http.StatusOK, gin.H{"ok": false, "authed": false, "status": resp.StatusCode, "logs": logs})
}

// extractChallengeParam 从 WWW-Authenticate 挑战串中提取 key="value" 参数
func extractChallengeParam(challenge, key string) string {
	for _, part := range strings.Split(challenge, ",") {
		part = strings.TrimSpace(part)
		if strings.HasPrefix(part, key+"=") {
			v := strings.TrimPrefix(part, key+"=")
			return strings.Trim(v, `"`)
		}
	}
	return ""
}

// pushTask 记录当前正在运行的推送任务，供 exit 命令真正终止
type pushTask struct {
	cmd    *exec.Cmd
	cancel context.CancelFunc
}

// parseTaskIDAndParallel 从命令尾部解析 TaskID 与并发层数。
// 新格式把 <taskID> <parallel> 固定放在末尾，二者都非空；从末尾读取可避免前面
// 某个字段为空（被 strings.Fields 折叠）导致 taskID 错位、日志写进别的任务。
// 旧格式（无 taskID/parallel）尾部是 true/false，不会误判。
func parseTaskIDAndParallel(parts []string) (string, int) {
	const defaultParallel = 4
	n := len(parts)
	if n < 2 {
		return "", defaultParallel
	}
	p, err := strconv.Atoi(parts[n-1])
	if err != nil || (p != 2 && p != 4 && p != 8 && p != 16) {
		return "", defaultParallel
	}
	id := parts[n-2]
	if !isTaskIDLike(id) {
		return "", defaultParallel
	}
	return id, p
}

// isTaskIDLike 判断字符串是否像前端生成的任务 ID（字母数字，长度 8-64）。
func isTaskIDLike(id string) bool {
	if len(id) < 8 || len(id) > 64 {
		return false
	}
	for _, r := range id {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			continue
		}
		return false
	}
	return true
}

func handleCommand(s *melody.Session, command string) error {
	mu.Lock()
	defer mu.Unlock()
	// 按空格切割命令
	parts := strings.Fields(command)
	if len(parts) == 0 {
		return nil
	}
	cmd := parts[0]

	// 如果是退出指令，则优先判断：真正终止正在运行的 skopeo 进程
	if cmd == "exit" {
		// v3：优先按当前连接订阅的 TaskID 精准取消
		if tid, ok := s.Get("taskId"); ok {
			if id, _ := tid.(string); id != "" && taskLogCancel(id) {
				return s.Write([]byte("[已终止] 已取消任务 " + id + "\n"))
			}
		}
		if t, exists := s.Get("currentTask"); exists {
			if pt, ok := t.(*pushTask); ok {
				if pt.cmd.Process != nil {
					_ = pt.cmd.Process.Kill()
				}
				pt.cancel() // 进程尚未启动时取消 context，阻止其继续
				s.Set("taskInProgress", false)
				return s.Write([]byte("[已终止] 已停止当前推送任务\n"))
			}
		}
		s.Set("taskInProgress", false)
		return s.Write([]byte("当前没有正在运行的推送任务\n"))
	}
	// v3：按 TaskID 精准取消任务（cancel <taskId>）
	if cmd == "cancel" {
		id := ""
		if len(parts) >= 2 {
			id = parts[1]
		}
		if id == "" {
			// 无参数时回退到当前连接订阅的 TaskID
			if tid, ok := s.Get("taskId"); ok {
				if v, _ := tid.(string); v != "" {
					id = v
				}
			}
		}
		if id != "" && taskLogCancel(id) {
			return s.Write([]byte("[已终止] 已取消任务 " + id + "\n"))
		}
		return s.Write([]byte("未找到运行中的任务：" + id + "\n"))
	}
	// 检查当前任务是否正在运行（只有长连接的请求，才会设置这个变量）
	if inProgress, exists := s.Get("taskInProgress"); exists && inProgress.(bool) {
		return fmt.Errorf("请等待上一个命令执行完毕")
	}

	switch cmd {
	case "image-push":
		// 新命令格式：image-push 镜像包 仓库地址 前缀 镜像名 tag 账号 密码 skipSSL [deleteAfter]
		if len(parts) < 9 {
			return s.Write([]byte("请参考：image-push 镜像包 仓库地址 前缀 镜像名 tag 账号 密码 skipSSL [deleteAfter] [archiveTransport] <taskID> <parallel>\n（目标仓库不需要认证时，账号和密码都用 - 占位；archiveTransport 默认 docker-archive，可用 oci-archive 指定 OCI layout tar）\n"))
		}
		// v3 修复：<taskID> <parallel> 固定在命令尾部，从末尾解析可避免前面某个字段为空
		// 被 strings.Fields 折叠后导致 taskID 错位、日志写进别的任务（页面一直“暂无日志”）。
		taskID, parallel := parseTaskIDAndParallel(parts)
		tarFile := parts[1]
		// v3 闸门：网页上传区要求已完成校验（status=ready），防止半成品推出；
		// 服务器公共区 / 镜像下载区的文件没有校验记录，只要文件真实存在即允许推送。
		archiveName := filepath.Base(tarFile)
		rec, recErr := readImageRecord(archiveName)
		ready := recErr == nil && rec.Status == imageStatusReady
		if !ready {
			abs := activeKey(tarFile)
			for _, root := range []string{localRepoDir, downloadDir} {
				if rel, err := filepath.Rel(activeKey(root), abs); err == nil && !strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel) {
					if st, serr := os.Stat(abs); serr == nil && st.Mode().IsRegular() {
						ready = true
					}
					break
				}
			}
		}
		if !ready {
			status := "不存在"
			if rec != nil {
				status = rec.Status
			}
			msg := "[失败] 镜像包未完成校验（不存在或 status=" + status + "），拒绝推送\n"
			// v3：前端已切到任务标签页，失败原因也要写进该任务日志，避免只回给已关闭的连接
			if taskID != "" {
				taskLogAppend(taskID, msg)
				taskLogSetStatus(taskID, "failed")
				return nil
			}
			return s.Write([]byte(msg))
		}
		registry := strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(parts[2], "https://"), "http://"), "/")
		prefix := parts[3]
		image := parts[4]
		tag := parts[5]
		username := credValue(parts[6])
		password := credValue(parts[7])
		skipSSL := parts[8]
		// deleteAfter：推送成功后是否删除镜像包（默认 true，保持原自动清理行为；KEEP_UPLOADS=true 可全局关闭）
		deleteAfter := true
		if len(parts) >= 10 {
			deleteAfter = parts[9] == "true"
		}
		// 归档传输格式：命令尾部新增可选 <transport> 字段（image-push ... <deleteAfter> <transport> <taskID> <parallel>），
		// 默认 docker-archive；旧命令（无 transport）不受影响。
		archiveTransport := parseArchiveTransport(parts)

		log.Infof("离线镜像包: %s\n", tarFile)
		log.Infof("目标镜像: %s/%s/%s:%s\n", registry, prefix, image, tag)

		// v3：构造 skopeo copy 参数（保留 skipSSL / 密码脱敏所需信息），
		// 统一由推送 worker 池执行（上限 MAX_PUSH_CONCURRENCY，超出进入队列等待）
		tlsVerify := "true"
		if skipSSL == "true" {
			tlsVerify = "false"
		}
		dest := fmt.Sprintf("docker://%s/%s/%s:%s", registry, prefix, image, tag)
		job := pushJob{
			s:                s,
			taskID:           taskID,
			tarFile:          tarFile,
			dest:             dest,
			tlsVerify:        tlsVerify,
			username:         username,
			password:         password,
			deleteAfter:      deleteAfter,
			parallel:         parallel,
			archiveTransport: archiveTransport,
		}
		// v3：队列满时立即明确告知，避免命令看似发出却一直排队无响应
		select {
		case pushJobs <- job:
		default:
			if taskID != "" {
				taskLogSetStatus(taskID, "failed")
				taskLogAppend(taskID, "\n[失败] 推送队列已满（最多排队 64 个），请稍后重试\n")
				return nil
			}
			return s.Write([]byte("[失败] 推送队列已满（最多排队 64 个），请稍后重试\n"))
		}
		if taskID != "" {
			return s.Write([]byte("推送中\n任务ID: " + taskID + "（终端已切到该任务日志）\n"))
		}
		return s.Write([]byte("推送中\n"))
	case "ls":
		return s.Write([]byte(listFiles(tasksRoot)))
	case "help":
		return s.Write([]byte(help()))
	default:
		return s.Write([]byte("暂不支持的指令：" + help()))
		// TODO后续支持自定义的代码执行
		// return executeDockerTarPush(s, parts) // 将参数传递给执行函数
	}
}

// startPushWorkers 启动推送 worker 池：并发上限 MAX_PUSH_CONCURRENCY。
func startPushWorkers() {
	for i := 0; i < maxPushConcurrency; i++ {
		go func() {
			for j := range pushJobs {
				atomic.AddInt32(&pushRunning, 1)
				executePushJob(j)
			}
		}()
	}
}

// executePushJob 由推送 worker 执行一次 skopeo copy；job 内含 session 用于回写日志。
// 该函数同步阻塞直到推送结束，确保同一 worker 同时只跑一个任务（真正的并发上限）。
func executePushJob(j pushJob) {
	ctx, cancel := context.WithTimeout(context.Background(), skopeoTimeout)
	defer cancel()
	// v3 需求 8：统一 skopeo copy 参数（--all / --retry-times / --image-parallel-copies / --tmpdir）
	extra := []string{"--dest-tls-verify=" + j.tlsVerify}
	// 账号/密码都为空时说明目标仓库不需要认证，不能传 --dest-creds ":"
	if j.username != "" || j.password != "" {
		extra = append(extra, "--dest-creds", j.username+":"+j.password)
	}
	copyArgs := skopeoCopyArgs(extra, j.parallel, j.archiveTransport+":"+j.tarFile, j.dest)
	pushCmd := exec.CommandContext(ctx, "skopeo", copyArgs...)
	j.s.Set("currentTask", &pushTask{cmd: pushCmd, cancel: cancel})
	defer j.s.Set("currentTask", nil)
	j.s.Set("taskInProgress", true)
	defer j.s.Set("taskInProgress", false)
	// v3：绑定 TaskID 的取消句柄，支持按任务精准取消
	taskLogSetCancel(j.taskID, cancel)
	taskLogSetStatus(j.taskID, "running")
	// v3：输出统一走 emit：有 TaskID 时进任务日志，否则回退直连 session
	emit := func(b []byte) {
		if j.taskID != "" {
			taskLogAppend(j.taskID, string(b))
			return
		}
		j.s.Write(b)
	}
	// v3：推送期间标记文件活跃，文件管理页禁止删除
	markFileActive(j.tarFile, "pushing")
	defer markFileIdle(j.tarFile)
	// v3 乐观锁：执行前二次校验文件仍存在（可能已被其他用户删除）
	if _, statErr := os.Stat(j.tarFile); statErr != nil {
		emit([]byte("\n[失败] 该文件已被其他用户删除，任务结束\n"))
		taskLogSetStatus(j.taskID, "failed")
		atomic.AddInt32(&pushRunning, -1)
		return
	}
	const (
		cReset  = "\u001b[0m"
		cGreen  = "\u001b[38;2;166;227;161m"
		cBlue   = "\u001b[38;2;137;180;250m"
		cYellow = "\u001b[38;2;249;226;175m"
		cRed    = "\u001b[38;2;243;139;168m"
	)
	emit([]byte(cGreen + "[推送前] 执行命令:" + cReset + "\n"))
	displayArgs := append([]string{"skopeo"}, copyArgs...)
	for i, a := range displayArgs {
		if a == j.username+":"+j.password {
			displayArgs[i] = j.username + ":****"
		}
	}
	emit([]byte("  $ " + strings.Join(displayArgs, " ") + "\n"))
	emit([]byte(cBlue + "[推送中] skopeo 正在复制镜像层..." + cReset + "\n"))
	status := "done"
	if err := executeDockerTarPush(emit, pushCmd, j.password); err != nil {
		switch {
		case ctx.Err() == context.DeadlineExceeded:
			status = "failed"
			emit([]byte("\n" + cRed + "[超时] skopeo 执行超过上限（" + skopeoTimeout.String() + "），任务已终止，可用 SKOPEO_TIMEOUT 环境变量调整" + cReset + "\n"))
		case ctx.Err() == context.Canceled:
			status = "canceled"
			emit([]byte("\n" + cYellow + "[已终止] 推送任务已被手动终止" + cReset + "\n"))
		default:
			status = "failed"
			emit([]byte("\n" + cRed + "[失败] 推送失败: " + cReset + err.Error() + "\n"))
		}
	} else {
		emit([]byte("\n" + cGreen + "[成功] 镜像已推送到 " + cReset + j.dest + "\n"))
		if j.deleteAfter && !keepUploads {
			if rmErr := cleanupPushedFile(j.tarFile); rmErr == nil {
				emit([]byte("[清理] 已自动删除镜像包: " + j.tarFile + "\n"))
			} else {
				emit([]byte("[清理] 自动删除镜像包失败: " + rmErr.Error() + "\n"))
			}
		}
	}
	// 取消标记可能由 cancel 命令提前写入，保留 canceled 状态
	if taskLogStatusOf(j.taskID) != "canceled" {
		taskLogSetStatus(j.taskID, status)
	}
	atomic.AddInt32(&pushRunning, -1)
}

// startPullWorkers 启动导出 worker 池：并发上限 MAX_PULL_CONCURRENCY。
func startPullWorkers() {
	for i := 0; i < maxPullConcurrency; i++ {
		go func() {
			for j := range pullJobs {
				atomic.AddInt32(&pullRunning, 1)
				executePullJob(j)
				atomic.AddInt32(&pullRunning, -1)
			}
		}()
	}
}

// executePullJob 执行一次 skopeo copy：源镜像 -> docker-archive 本地 tarball（下载区任务目录）。
// 输出走任务日志，支持按 TaskID 取消与前端实时展示。
func executePullJob(j pullJob) {
	ctx, cancel := context.WithTimeout(context.Background(), skopeoTimeout)
	defer cancel()
	taskLogSetCancel(j.taskID, cancel)
	taskLogSetStatus(j.taskID, "running")
	emit := func(b []byte) { taskLogAppend(j.taskID, string(b)) }

	if err := os.MkdirAll(filepath.Dir(j.saveTo), 0o755); err != nil {
		emit([]byte("[失败] 创建下载目录失败: " + err.Error() + "\n"))
		taskLogSetStatus(j.taskID, "failed")
		return
	}
	// v3.1：拉起 skopeo 前二次校验目标目录仍可用（目录可能被清理/挂载丢失）
	if st, statErr := os.Stat(filepath.Dir(j.saveTo)); statErr != nil || !st.IsDir() {
		emit([]byte("[失败] 下载目录不可用，任务结束\n"))
		taskLogSetStatus(j.taskID, "failed")
		return
	}
	// v3：导出期间标记文件活跃（pulling），防止误删
	markFileActive(j.saveTo, "pulling")
	defer markFileIdle(j.saveTo)

	srcTLSVerify := "true"
	if j.skipTLS {
		srcTLSVerify = "false"
	}
	extra := []string{"--src-tls-verify=" + srcTLSVerify, "--dest-tls-verify=false"}
	if j.username != "" || j.password != "" {
		extra = append(extra, "--src-creds", j.username+":"+j.password)
	}
	dst := j.archiveTransport + ":" + j.saveTo
	if j.archiveRef != "" {
		dst += ":" + j.archiveRef
	}
	copyArgs := skopeoCopyArgs(extra, j.parallel, "docker://"+j.src, dst)

	emit([]byte("[导出中] 源镜像: " + j.src + "\n"))
	displayArgs := append([]string{"skopeo"}, copyArgs...)
	if j.password != "" {
		for i, a := range displayArgs {
			if a == j.username+":"+j.password {
				displayArgs[i] = j.username + ":****"
			}
		}
	}
	emit([]byte("  $ " + strings.Join(displayArgs, " ") + "\n"))

	cmd := exec.CommandContext(ctx, "skopeo", copyArgs...)
	if err := executeDockerTarPush(emit, cmd, j.password); err != nil {
		// v3：失败/取消时清理半成品 tar，避免残包被误当作可推送的完整镜像
		_ = os.Remove(j.saveTo)
		invalidateFilesCache()
		switch {
		case ctx.Err() == context.DeadlineExceeded:
			emit([]byte("\n[失败] 导出超时（超过 " + skopeoTimeout.String() + "），已清理半成品文件\n"))
			taskLogSetStatus(j.taskID, "failed")
		case ctx.Err() == context.Canceled:
			emit([]byte("\n[已终止] 导出任务已被手动取消，已清理半成品文件\n"))
			taskLogSetStatus(j.taskID, "canceled")
		default:
			emit([]byte("\n[失败] 导出失败: " + err.Error() + "\n"))
			taskLogSetStatus(j.taskID, "failed")
		}
		return
	}
	emit([]byte("\n[成功] 导出完成: " + j.saveTo + "\n"))
	invalidateFilesCache()
	if taskLogStatusOf(j.taskID) != "canceled" {
		taskLogSetStatus(j.taskID, "done")
	}
}

func help() string {
	return `WELCOME 欢迎使用 镜像UI上传工具
 _____ __  __          _____ ______      _    _ _____  _      ____          _____  
|_   _|  \/  |   /\   / ____|  ____|    | |  | |  __ \| |    / __ \   /\   |  __ \ 
  | | | \  / |  /  \ | |  __| |__ ______| |  | | |__) | |   | |  | | /  \  | |  | |
  | | | |\/| | / /\ \| | |_ |  __|______| |  | |  ___/| |   | |  | |/ /\ \ | |  | |
 _| |_| |  | |/ ____ \ |__| | |____     | |__| | |    | |___| |__| / ____ \| |__| |
|_____|_|  |_/_/    \_\_____|______|     \____/|_|    |______\____/_/    \_\_____/ 
Available commands:
- help: Show this help message
- ls: List files in the upload directory
- image-push <args>: Execute image-push with the provided arguments (镜像包 仓库地址 前缀 镜像名 tag 账号 密码 skipSSL [deleteAfter] [archiveTransport] <taskID> <parallel>); 不需要认证时账号和密码用 - 占位；archiveTransport 默认 docker-archive，可用 oci-archive 指定 OCI layout tar
- exit: 终止当前正在运行的推送任务
`
}

func listFiles(dir string) []byte {
	var fileList string
	collectUsageFiles(dir, func(p string) {
		base := filepath.Base(p)
		if strings.HasSuffix(base, ".json") || strings.HasSuffix(base, ".bitmap") || strings.HasSuffix(base, ".tmp") {
			return
		}
		fileList += p + "\n"
	})
	if fileList == "" {
		fileList = "no files"
	}
	return []byte(fileList)
}

func executeDockerTarPush(emit func([]byte), cmd *exec.Cmd, redact string) error {
	// 创建管道
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("failed to create stdout pipe: %s", err)
	}

	stderr, err := cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("failed to create stderr pipe: %s", err)
	}

	// 启动命令
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("failed to start command: %s", err)
	}

	// 收集 stderr 用于失败诊断
	var stderrBuf bytes.Buffer
	var wg sync.WaitGroup

	// 实时读取 stdout
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer stdout.Close()
		buf := make([]byte, 1024)
		for {
			n, err := stdout.Read(buf)
			if n > 0 {
				emit(redactString(string(buf[:n]), redact))
			}
			if err != nil {
				break
			}
		}
	}()

	// 实时读取 stderr（转发 + 收集）
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer stderr.Close()
		buf := make([]byte, 1024)
		for {
			n, err := stderr.Read(buf)
			if n > 0 {
				redacted := redactString(string(buf[:n]), redact)
				emit(redacted)
				stderrBuf.Write(redacted)
			}
			if err != nil {
				break
			}
		}
	}()

	// 等待命令完成
	var waitErr error
	if err := cmd.Wait(); err != nil {
		waitErr = err
	}
	// 等两条管道都读完再返回，避免丢失日志尾部
	wg.Wait()
	stderrStr := strings.TrimSpace(stderrBuf.String())
	if waitErr != nil {
		// 把 skopeo 的 stderr 错误文本附加进 error，供诊断命中关键词
		return fmt.Errorf("command execution failed: %s | stderr: %s", waitErr, stderrStr)
	}
	return nil
}

// redactString 将输出中的敏感字符串替换为 ***（脱敏密码等）
func redactString(s, secret string) []byte {
	if secret == "" {
		return []byte(s)
	}
	return []byte(strings.ReplaceAll(s, secret, "***"))
}
