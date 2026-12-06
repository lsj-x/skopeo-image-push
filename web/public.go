package web

import (
	"bytes"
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
)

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

	r.POST("/upload", uploadHandler)
	r.POST("/upload/chunk", uploadChunkHandler)
	r.GET("/upload/resume", uploadResumeHandler)
	r.POST("/upload/complete", uploadCompleteHandler)
	r.DELETE("/upload/parts-clean", uploadPartsCleanHandler)
	r.GET("/files", getImagesHandler)
	r.DELETE("/files", deleteImagesHandler)

	// --- 对标 skopeo 的 REST API（镜像管理） ---
	r.GET("/api/tags", apiListTags)      // skopeo list-tags
	r.POST("/api/inspect", apiInspect)   // skopeo inspect
	r.POST("/api/copy", apiCopy)         // skopeo copy (registry->registry)
	r.POST("/api/delete", apiDelete)     // skopeo delete

	// WebSocket 路由
	m := melody.New() // melody用于实现WebSocket功能
	r.GET("/webterminal", func(c *gin.Context) {
		// 在连接建立后，发送帮助信息
		m.HandleConnect(func(s *melody.Session) {
			log.Infof("New WebSocket connection established: %v", s)
			// 发送帮助信息
			if err := s.Write([]byte(help())); err != nil {
				log.Errorf("Failed to send help message: %v", err)
			}
		})
		m.HandleMessage(func(s *melody.Session, msg []byte) { // 处理来自WebSocket的消息
			log.Infof("Received message: %s", msg)
			if err := handleCommand(s, string(msg)); err != nil {
				log.Errorf("执行命令出错: %v", err)
				s.Write([]byte(fmt.Sprintf("[ERROR]: %s\n", err)))
			}
		})
		m.HandleRequest(c.Writer, c.Request) // 访问 /webterminal 时将转交给melody处理
	})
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
	// 删除目录及其内容（全部）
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
func runSkopeo(args []string) (string, error) {
	cmd := exec.Command("skopeo", args...)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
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

func handleCommand(s *melody.Session, command string) error {
	mu.Lock()
	defer mu.Unlock()
	// 按空格切割命令
	parts := strings.Fields(command)
	if len(parts) == 0 {
		return nil
	}
	cmd := parts[0]

	// 如果是退出指令，则优先判断
	if cmd == "exit" {
		s.Set("taskInProgress", false)
		return nil
	}
	// 检查当前任务是否正在运行（只有长连接的请求，才会设置这个变量）
	if inProgress, exists := s.Get("taskInProgress"); exists && inProgress.(bool) {
		return fmt.Errorf("请等待上一个命令执行完毕")
	}

	switch cmd {
	case "image-push":
		// 新命令格式：image-push 镜像包 仓库地址 前缀 镜像名 tag 账号 密码 skipSSL
		if len(parts) < 9 {
			return s.Write([]byte("请参考：image-push 镜像包 仓库地址 前缀 镜像名 tag 账号 密码 skipSSL\n"))
		}
		tarFile := parts[1]
		registry := strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(parts[2], "https://"), "http://"), "/")
		prefix := parts[3]
		image := parts[4]
		tag := parts[5]
		username := parts[6]
		password := parts[7]
		skipSSL := parts[8]

		log.Infof("离线镜像包: %s\n", tarFile)
		log.Infof("目标镜像: %s/%s/%s:%s\n", registry, prefix, image, tag)

		// 构造 skopeo copy 命令（服务端容器内调用，替代手写推送逻辑）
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
		go func() {
			s.Set("taskInProgress", true)
			defer s.Set("taskInProgress", false)
			// 执行前：打印完整命令参数，方便定位（带 ANSI 彩色）
			const (
				cReset   = "\u001b[0m"
				cGreen   = "\u001b[38;2;166;227;161m"
				cBlue    = "\u001b[38;2;137;180;250m"
				cYellow  = "\u001b[38;2;249;226;175m"
				cRed     = "\u001b[38;2;243;139;168m"
			)
			s.Write([]byte(cGreen + "[推送前] 执行命令:" + cReset + "\n"))
			s.Write([]byte("  skopeo copy docker-archive:" + tarFile + " -> " + dest + "\n"))
			s.Write([]byte(fmt.Sprintf("  目标镜像: %s/%s/%s:%s | TLS 校验: %s | 认证: %s****\n", registry, prefix, image, tag, tlsVerify, username)))
			s.Write([]byte(cBlue + "[推送中] skopeo 正在复制镜像层..." + cReset + "\n"))
			if err := executeDockerTarPush(s, append([]string{"skopeo"}, skopeoArgs...), password); err != nil {
				// 失败：打印错误 + 诊断提示（红色高亮）
				s.Write([]byte("\n" + cRed + "[失败] 推送失败: " + cReset + err.Error() + "\n"))
				s.Write([]byte(diagnosePushError(err.Error(), tlsVerify, registry)))
			} else {
				s.Write([]byte("\n" + cGreen + "[成功] 镜像已推送到 " + cReset + dest + "\n"))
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
- image-push <args>: Execute image-push with the provided arguments (镜像包 仓库地址 前缀 镜像名 tag 账号 密码 skipSSL)
- exit: 退出上一个命令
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
		filePath := filepath.Join(uploadDir, file.Name())
		fileList += filePath + "\n"
	}
	return []byte(fileList)
}

func executeDockerTarPush(s *melody.Session, runArgs []string, redact string) error {
	//TODO 解决这里卡死的问题
	// 分割命令和参数
	// runArgs := []string{"skopeo-image-push"} // 通过 skopeo copy 上传
	// // if runtime.GOOS == "windows" {
	// // 	log.Infof("Windows")
	// // 	cmd = exec.Command("C:\\Windows\\System32\\cmd.exe") // Windows 使用 cmd
	// // } else {
	// // 	log.Infof("Linux or other OS")
	// // 	cmd = exec.Command("bash") // Linux 使用 bash
	// // }
	// 由 handleCommand 构造 skopeo 参数后调用
	// runArgs = append(runArgs, args...) // 将用户输入的命令参数添加到 args 中

	// 创建命令
	cmd := exec.Command(runArgs[0], runArgs[1:]...) // 使用 skopeo
	// 不切换工作目录：保持容器默认 WORKDIR (/app)，
	// 使命令里的相对路径 uploads/xxx.tar 能正确解析到 /app/uploads/xxx.tar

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
	go func() {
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
	// 等 stderr 读取完再取内容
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

// diagnosePushError 根据 skopeo 报错信息给出排查方向（失败日志增强）
func diagnosePushError(errMsg, tlsVerify, registry string) string {
	e := strings.ToLower(errMsg)
	var hints []string
	switch {
	case strings.Contains(e, "connection refused"), strings.Contains(e, "no such host"),
		strings.Contains(e, "dial tcp"), strings.Contains(e, "timeout"), strings.Contains(e, "i/o timeout"):
		hints = append(hints, "【网络不通】确认目标 registry 地址 " + registry + " 可达、端口开放；若跨网段需检查防火墙/安全组")
	case strings.Contains(e, "unauthorized"), strings.Contains(e, "401"), strings.Contains(e, "authentication required"):
		hints = append(hints, "【认证失败】账号或密码错误，或该账号无该仓库的推送权限")
	case strings.Contains(e, "x509"), strings.Contains(e, "certificate"), strings.Contains(e, "tls"), strings.Contains(e, "https"):
		hints = append(hints, "【TLS/证书问题】若 registry 是自签证书或 HTTP 明文，请将 skipSSL 设为 true（跳过 TLS 校验）")
	case strings.Contains(e, "name unknown"), strings.Contains(e, "repository name not known"), strings.Contains(e, "not found"):
		hints = append(hints, "【仓库不存在】目标镜像前缀/仓库未创建，需先在 registry 中创建该命名空间/项目")
	case strings.Contains(e, "digest"), strings.Contains(e, "blob"), strings.Contains(e, "manifest"):
		hints = append(hints, "【镜像层问题】镜像包可能损坏或不完整，建议重新导出镜像包")
	default:
		hints = append(hints, "【其他】请检查 skopeo 输出详情；可尝试先手动在容器内执行该 skopeo copy 命令定位")
	}
	var b strings.Builder
	b.WriteString("  " + "\u001b[38;2;249;226;175m" + "排查建议:" + "\u001b[0m" + "\n")
	for _, h := range hints {
		b.WriteString("  - " + h + "\n")
	}
	return b.String()
}
