package web

import (
	"bytes"
	"context"
	"crypto/tls"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/olahol/melody"
	"github.com/silenceper/log"
)

//go:embed index.html static/*
var staticFiles embed.FS

var (
	uploadDir = "./uploads" // 工作路径
	mu        sync.Mutex

	// adminToken 访问令牌：设置后所有 API/WS 请求必须携带
	// （请求头 X-Admin-Token 或 query 参数 token），留空则不鉴权（仅限内网使用）
	adminToken = os.Getenv("ADMIN_TOKEN")
	// keepUploads 为 true 时推送成功后不自动删除镜像包（默认自动删除，失败时保留以便重试）
	keepUploads = os.Getenv("KEEP_UPLOADS") == "true"
	// skopeoTimeout 单条 skopeo 命令的最长执行时间，防止 skopeo 卡死导致 handler 永久挂起
	skopeoTimeout = envDuration("SKOPEO_TIMEOUT", 30*time.Minute)
)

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
		parts[7] = "***"
		return strings.Join(parts, " ")
	}
	return msg
}

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool {
		return true // 允许所有来源
	},
}

func Server(port string) {
	r := gin.Default()
	log.SetLogLevel(log.Level(log.LevelInfo))
	// 首页接口
	r.GET("/", func(c *gin.Context) {
		c.Redirect(http.StatusMovedPermanently, "/static")
	})
	// 静态文件目录
	// r.StaticFS("/files", http.FS(staticFiles))
	r.StaticFS("/static", http.FS(staticFiles))

	// 所有 API / WebSocket 路由统一走访问令牌校验（ADMIN_TOKEN 未设置时放行）
	api := r.Group("", authMiddleware())
	{
		api.POST("/upload", uploadHandler)
		api.POST("/upload/chunk", uploadChunkHandler)
		api.GET("/upload/resume", uploadResumeHandler)
		api.POST("/upload/complete", uploadCompleteHandler)
		api.DELETE("/upload/parts-clean", uploadPartsCleanHandler)
		api.GET("/files", getImagesHandler)
		api.DELETE("/files", deleteImagesHandler)

		// --- 对标 skopeo 的 REST API（镜像管理） ---
		api.GET("/api/tags", apiListTags)    // skopeo list-tags
		api.POST("/api/inspect", apiInspect) // skopeo inspect
		api.POST("/api/copy", apiCopy)       // skopeo copy (registry->registry)
		api.POST("/api/delete", apiDelete)   // skopeo delete
		api.POST("/api/registry-test", registryTestHandler)         // 测试仓库连通性
		api.POST("/api/registry-auth-test", registryAuthTestHandler) // 测试账号登录

		// WebSocket 路由
		m := melody.New() // melody用于实现WebSocket功能
		api.GET("/webterminal", func(c *gin.Context) {
			// 在连接建立后，发送帮助信息
			m.HandleConnect(func(s *melody.Session) {
				log.Infof("New WebSocket connection established: %v", s)
				// 发送帮助信息
				if err := s.Write([]byte(help())); err != nil {
					log.Errorf("Failed to send help message: %v", err)
				}
			})
			m.HandleMessage(func(s *melody.Session, msg []byte) { // 处理来自WebSocket的消息
				log.Infof("Received message: %s", redactCommand(string(msg)))
				if err := handleCommand(s, string(msg)); err != nil {
					log.Errorf("执行命令出错: %v", err)
					s.Write([]byte(fmt.Sprintf("[ERROR]: %s\n", err)))
				}
			})
			m.HandleRequest(c.Writer, c.Request) // 访问 /webterminal 时将转交给melody处理
		})
	}
	r.Run(":" + port)
}

func uploadHandler(c *gin.Context) {
	imageFile, err := c.FormFile("file")
	if err != nil {
		log.Errorf("获取镜像包失败: %v", err)
		c.JSON(http.StatusBadRequest, gin.H{"error": "获取镜像包失败"})
		return
	}
	log.Infof("离线镜像包: %s\n", imageFile.Filename)
	if err := os.MkdirAll(uploadDir, 0o755); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "创建上传目录失败"})
		return
	}
	c.SaveUploadedFile(imageFile, path.Join(uploadDir, imageFile.Filename))
	c.JSON(http.StatusOK, gin.H{"message": "文件上传成功" + imageFile.Filename})
}

func sanitizeUploadFilename(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", fmt.Errorf("empty filename")
	}
	clean := filepath.Base(filepath.Clean(name))
	if clean == "." || clean == ".." || clean == "" || strings.ContainsAny(clean, `/\`) {
		return "", fmt.Errorf("invalid filename")
	}
	return clean, nil
}

func partsDirFor(filename string) string {
	return filepath.Join(uploadDir, ".parts", filename)
}

func uploadChunkHandler(c *gin.Context) {
	filename, err := sanitizeUploadFilename(c.PostForm("filename"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "非法文件名"})
		return
	}
	indexStr := c.PostForm("index")
	totalStr := c.PostForm("total")
	index, err := strconv.Atoi(indexStr)
	if err != nil || index < 0 {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "非法 index"})
		return
	}
	total, err := strconv.Atoi(totalStr)
	if err != nil || total <= 0 || index >= total {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "非法 total/index"})
		return
	}
	file, err := c.FormFile("file")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "获取分片失败"})
		return
	}
	dir := partsDirFor(filename)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"ok": false, "error": "创建分片目录失败"})
		return
	}
	dst := filepath.Join(dir, strconv.Itoa(index))
	if err := c.SaveUploadedFile(file, dst); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"ok": false, "error": "保存分片失败"})
		return
	}
	info, _ := os.Stat(dst)
	size := int64(0)
	if info != nil {
		size = info.Size()
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "index": index, "size": size})
}

func uploadResumeHandler(c *gin.Context) {
	filename, err := sanitizeUploadFilename(c.Query("filename"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "非法文件名"})
		return
	}
	dir := partsDirFor(filename)
	uploaded := []int{}
	var totalSize int64
	entries, err := os.ReadDir(dir)
	if err == nil {
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			idx, err := strconv.Atoi(e.Name())
			if err != nil || idx < 0 {
				continue
			}
			uploaded = append(uploaded, idx)
			if info, ierr := e.Info(); ierr == nil {
				totalSize += info.Size()
			}
		}
	}
	sort.Ints(uploaded)
	c.JSON(http.StatusOK, gin.H{"ok": true, "uploaded": uploaded, "size": totalSize})
}

type completeReq struct {
	Filename string `json:"filename"`
	Total    int    `json:"total"`
}

func uploadCompleteHandler(c *gin.Context) {
	var req completeReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "请求参数错误"})
		return
	}
	filename, err := sanitizeUploadFilename(req.Filename)
	if err != nil || req.Total <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "非法参数"})
		return
	}
	dir := partsDirFor(filename)
	// verify all chunks exist
	for i := 0; i < req.Total; i++ {
		p := filepath.Join(dir, strconv.Itoa(i))
		if _, err := os.Stat(p); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": fmt.Sprintf("缺少分片 %d", i)})
			return
		}
	}
	if err := os.MkdirAll(uploadDir, 0o755); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"ok": false, "error": "创建上传目录失败"})
		return
	}
	finalPath := filepath.Join(uploadDir, filename)
	tmpPath := finalPath + ".assembling"
	out, err := os.Create(tmpPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"ok": false, "error": "创建目标文件失败"})
		return
	}
	var written int64
	for i := 0; i < req.Total; i++ {
		p := filepath.Join(dir, strconv.Itoa(i))
		in, err := os.Open(p)
		if err != nil {
			out.Close()
			os.Remove(tmpPath)
			c.JSON(http.StatusInternalServerError, gin.H{"ok": false, "error": fmt.Sprintf("读取分片 %d 失败", i)})
			return
		}
		n, err := io.Copy(out, in)
		in.Close()
		if err != nil {
			out.Close()
			os.Remove(tmpPath)
			c.JSON(http.StatusInternalServerError, gin.H{"ok": false, "error": fmt.Sprintf("拼接分片 %d 失败", i)})
			return
		}
		written += n
	}
	if err := out.Close(); err != nil {
		os.Remove(tmpPath)
		c.JSON(http.StatusInternalServerError, gin.H{"ok": false, "error": "写入目标文件失败"})
		return
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		os.Remove(tmpPath)
		c.JSON(http.StatusInternalServerError, gin.H{"ok": false, "error": "落盘失败"})
		return
	}
	os.RemoveAll(dir)
	c.JSON(http.StatusOK, gin.H{"ok": true, "size": written, "filename": filename})
}

// uploadPartsCleanHandler 清理未完成的分片残留（覆盖同名前调用）
// DELETE /upload/parts-clean?filename=xxx
func uploadPartsCleanHandler(c *gin.Context) {
	filename, err := sanitizeUploadFilename(c.Query("filename"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "非法文件名"})
		return
	}
	dir := partsDirFor(filename)
	if err := os.RemoveAll(dir); err != nil {
		c.JSON(http.StatusOK, gin.H{"ok": true, "cleaned": false}) // 不存在也不算失败
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "cleaned": true, "filename": filename})
}

func getImagesHandler(c *gin.Context) {
	type fileRecord struct {
		Name    string `json:"name"`
		Address string `json:"address"`
		Size    int64  `json:"size"`
		MTime   string `json:"mtime"`
	}
	var records []fileRecord
	files, err := os.ReadDir(uploadDir)
	if err == nil {
		for _, file := range files {
			if !file.IsDir() {
				info, ierr := file.Info()
				size := int64(0)
				mtime := ""
				if ierr == nil {
					size = info.Size()
					mtime = info.ModTime().Format("2006-01-02 15:04:05")
				}
				records = append(records, fileRecord{
					Name:    file.Name(),
					Address: path.Join(uploadDir, file.Name()),
					Size:    size,
					MTime:   mtime,
				})
			}
		}
	}
	if records == nil {
		records = []fileRecord{}
	}
	c.JSON(http.StatusOK, records)
}

func deleteImagesHandler(c *gin.Context) {
	// 带 name 参数删单个文件，不带 name 则删全部
	name := c.Query("name")
	dirPath := uploadDir
	if name != "" {
		// 防目录遍历：只取 basename，拼接后校验确实在 uploadDir 内
		clean := filepath.Clean(name)
		if clean == "." || clean == ".." || strings.Contains(clean, "/") || strings.Contains(clean, "\\") || strings.HasPrefix(clean, "..") {
			c.String(http.StatusBadRequest, "invalid file name")
			return
		}
		full := filepath.Join(dirPath, clean)
		info, err := os.Stat(full)
		if err != nil || info.IsDir() {
			c.String(http.StatusNotFound, "file not found: " + name)
			return
		}
		if err := os.Remove(full); err != nil {
			c.String(http.StatusInternalServerError, "delete failed: "+err.Error())
			return
		}
		c.String(http.StatusOK, "deleted: " + name)
		return
	}
	// 删除目录及其内容（全部）：必须显式带 all=true，防止误删整个上传目录
	if c.Query("all") != "true" {
		c.String(http.StatusBadRequest, "deleting all files requires ?all=true")
		return
	}
	err := os.RemoveAll(dirPath)
	if err != nil {
		c.String(http.StatusInternalServerError, "Failed to delete files: %v", err)
		return
	}
	// 返回成功响应
	c.String(http.StatusOK, "All files deleted successfully")
}

// ======================= 对标 skopeo 的 REST API =======================
// 统一的 skopeo 执行帮助：返回 stdout 字符串（含 stderr 合并到 error）
// 带超时保护（SKOPEO_TIMEOUT，默认 30m），防止 skopeo 卡死导致 HTTP handler 永久挂起
func runSkopeo(args []string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), skopeoTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "skopeo", args...)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return "", fmt.Errorf("skopeo %s 执行超时（超过 %s，可用 SKOPEO_TIMEOUT 调整）", strings.Join(args, " "), skopeoTimeout)
		}
		return "", fmt.Errorf("skopeo %s failed: %s", strings.Join(args, " "), strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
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

// POST /api/copy {src..., dst..., tls} -> skopeo copy (registry->registry)
// 异步执行，返回任务 id；进度可后续扩展
func apiCopy(c *gin.Context) {
	var req struct {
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
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求体错误: " + err.Error()})
		return
	}
	if req.SrcRegistry == "" || req.SrcImage == "" || req.DstRegistry == "" || req.DstImage == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缺少源/目标 registry 或 image"})
		return
	}
	sr, screds := skopeoDest(req.SrcRegistry, req.SrcUser, req.SrcPass)
	dr, dcreds := skopeoDest(req.DstRegistry, req.DstUser, req.DstPass)
	if req.TLS == "" {
		req.TLS = "false"
	}
	srcRef := fmt.Sprintf("%s/%s", sr, req.SrcImage)
	if req.SrcTag != "" {
		srcRef += ":" + req.SrcTag
	}
	dstRef := fmt.Sprintf("%s/%s", dr, req.DstImage)
	if req.DstTag != "" {
		dstRef += ":" + req.DstTag
	}

	args := []string{"copy", "--all", "--src-tls-verify=" + req.TLS, "--dest-tls-verify=" + req.TLS}
	if screds != "" {
		args = append(args, "--src-creds", screds)
	}
	if dcreds != "" {
		args = append(args, "--dest-creds", dcreds)
	}
	args = append(args, fmt.Sprintf("docker://%s", srcRef), fmt.Sprintf("docker://%s", dstRef))

	// 同步执行并返回结果（registry->registry 通常较快；大镜像可后续改异步）
	out, err := runSkopeo(args)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "复制成功", "output": out})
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
	if req.Registry == "" || req.Image == "" || req.Tag == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缺少 registry/image/tag"})
		return
	}
	r, creds := skopeoDest(req.Registry, req.User, req.Pass)
	if req.TLS == "" {
		req.TLS = "false"
	}
	ref := fmt.Sprintf("%s/%s:%s", r, req.Image, req.Tag)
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
	// 检查当前任务是否正在运行（只有长连接的请求，才会设置这个变量）
	if inProgress, exists := s.Get("taskInProgress"); exists && inProgress.(bool) {
		return fmt.Errorf("请等待上一个命令执行完毕")
	}

	switch cmd {
	case "image-push":
		// 新命令格式：image-push 镜像包 仓库地址 前缀 镜像名 tag 账号 密码 skipSSL [deleteAfter]
		if len(parts) < 9 {
			return s.Write([]byte("请参考：image-push 镜像包 仓库地址 前缀 镜像名 tag 账号 密码 skipSSL [deleteAfter]\n"))
		}
		tarFile := parts[1]
		registry := strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(parts[2], "https://"), "http://"), "/")
		prefix := parts[3]
		image := parts[4]
		tag := parts[5]
		username := parts[6]
		password := parts[7]
		skipSSL := parts[8]
		// deleteAfter：推送成功后是否删除镜像包（默认 true，保持原自动清理行为；KEEP_UPLOADS=true 可全局关闭）
		deleteAfter := true
		if len(parts) >= 10 {
			deleteAfter = parts[9] == "true"
		}

		log.Infof("离线镜像包: %s\n", tarFile)
		log.Infof("目标镜像: %s/%s/%s:%s\n", registry, prefix, image, tag)

		// 构造 skopeo copy 命令（服务端容器内调用，替代手写推送逻辑）
		// skipSSL 勾选时 --dest-tls-verify=false：视为不安全仓库，跳过证书校验，
		// 对 HTTP 明文 / 自签证书仓库均适用
		tlsVerify := "true"
		if skipSSL == "true" {
			tlsVerify = "false"
		}
		dest := fmt.Sprintf("docker://%s/%s/%s:%s", registry, prefix, image, tag)
		skopeoArgs := []string{
			"copy",
			"--dest-tls-verify=" + tlsVerify,
			"--dest-creds", username + ":" + password,
			"docker-archive:" + tarFile,
			dest,
		}
		// 带超时 context 创建命令（防止 skopeo 卡死永久阻塞），并记入会话供 exit 终止
		ctx, cancel := context.WithTimeout(context.Background(), skopeoTimeout)
		pushCmd := exec.CommandContext(ctx, "skopeo", skopeoArgs...)
		s.Set("currentTask", &pushTask{cmd: pushCmd, cancel: cancel})
		go func() {
			defer cancel()
			defer s.Set("currentTask", nil)
			s.Set("taskInProgress", true)
			defer s.Set("taskInProgress", false)
			// 执行前：打印完整命令参数，方便定位（带 ANSI 彩色）
			const (
				cReset  = "\u001b[0m"
				cGreen  = "\u001b[38;2;166;227;161m"
				cBlue   = "\u001b[38;2;137;180;250m"
				cYellow = "\u001b[38;2;249;226;175m"
				cRed    = "\u001b[38;2;243;139;168m"
			)
			s.Write([]byte(cGreen + "[推送前] 执行命令:" + cReset + "\n"))
			// 打印完整 skopeo 命令（密码脱敏），方便直接复现
			displayArgs := append([]string{"skopeo"}, skopeoArgs...)
			for i, a := range displayArgs {
				if a == username+":"+password {
					displayArgs[i] = username + ":****"
				}
			}
			s.Write([]byte("  $ " + strings.Join(displayArgs, " ") + "\n"))
			s.Write([]byte(cBlue + "[推送中] skopeo 正在复制镜像层..." + cReset + "\n"))
			if err := executeDockerTarPush(s, pushCmd, password); err != nil {
				switch {
				case ctx.Err() == context.DeadlineExceeded:
					s.Write([]byte("\n" + cRed + "[超时] skopeo 执行超过上限（" + skopeoTimeout.String() + "），任务已终止，可用 SKOPEO_TIMEOUT 环境变量调整" + cReset + "\n"))
				case ctx.Err() == context.Canceled:
					s.Write([]byte("\n" + cYellow + "[已终止] 推送任务已被手动终止（exit）" + cReset + "\n"))
				default:
					// 失败：打印错误（红色高亮）
					s.Write([]byte("\n" + cRed + "[失败] 推送失败: " + cReset + err.Error() + "\n"))
				}
			} else {
				s.Write([]byte("\n" + cGreen + "[成功] 镜像已推送到 " + cReset + dest + "\n"))
				// 推送成功后自动清理镜像包（由 deleteAfter 勾选控制；KEEP_UPLOADS=true 可全局关闭）；失败时保留，方便重试
				if deleteAfter && !keepUploads {
					if rmErr := os.Remove(tarFile); rmErr == nil {
						s.Write([]byte("[清理] 已自动删除镜像包: " + tarFile + "\n"))
					} else {
						s.Write([]byte("[清理] 自动删除镜像包失败: " + rmErr.Error() + "\n"))
					}
				}
			}
		}()
		return s.Write([]byte("推送中\n"))
	case "ls":
		return s.Write([]byte(listFiles(uploadDir)))
	case "help":
		return s.Write([]byte(help()))
	default:
		return s.Write([]byte("暂不支持的指令：" + help()))
		// TODO后续支持自定义的代码执行
		// return executeDockerTarPush(s, parts) // 将参数传递给执行函数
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
- image-push <args>: Execute image-push with the provided arguments (镜像包 仓库地址 前缀 镜像名 tag 账号 密码 skipSSL [deleteAfter])
- exit: 终止当前正在运行的推送任务
`
}

func listFiles(dir string) []byte {
	files, err := os.ReadDir(dir)
	if err != nil {
		return []byte(fmt.Sprintf("failed to list files: %v", err))
	}

	var fileList string
	for _, file := range files {
		// 获取文件的绝对路径
		filePath := filepath.Join(dir, file.Name())
		fileList += filePath + "\n"
	}
	return []byte(fileList)
}

func executeDockerTarPush(s *melody.Session, cmd *exec.Cmd, redact string) error {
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
				s.Write(redactString(string(buf[:n]), redact))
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
				s.Write(redacted)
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
