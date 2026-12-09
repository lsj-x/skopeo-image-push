package web

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/silenceper/log"
)

// 上传 v2/v3 的全局状态与配置。
//
// v3 三轨制存储结构：
//
//	<UPLOAD_DIR>/tasks/<TaskID>/<文件名.tar>   网页上传区（init 时按声明大小预分配）
//	<UPLOAD_DIR>/tasks/<TaskID>/<文件名.tar>.json   任务状态（status=uploading/completing）
//	<UPLOAD_DIR>/tasks/<TaskID>/<文件名.tar>.bitmap 已写分片位图
//	<UPLOAD_DIR>/.images/<name>.json         镜像记录（complete 后写入）
//	<UPLOAD_DIR>/local_repo/<name>           服务器公共区（local_repo）
//	<DOWNLOAD_DIR>/downloads/<TaskID>/<文件名> 镜像下载区（/api/pull 导出产物）
var (
	// uploadMu 保护 init 的 check-and-create 以及位图/状态的小范围更新。
	// 不复用 WS 命令的包级 mu，避免上传与终端命令互相阻塞。
	uploadMu sync.Mutex

	uploadDir       = envString("UPLOAD_DIR", "./uploads")
	uploadChunkSize = envBytes("UPLOAD_CHUNK_SIZE", 32<<20)
	uploadGCHours   = envInt("UPLOAD_GC_HOURS", 24)
	// staleFileDays v3：定时清道夫清理 tasks/downloads 下超过 N 天且空闲的残包
	staleFileDays = envInt("STALE_FILE_DAYS", 7)
	// downloadDir 镜像下载区根目录（v3：/app/downloads/<TaskID>/文件名.tar）
	downloadDir = envString("DOWNLOAD_DIR", "./downloads")

	// v3 三轨制存储根：tasks（网页上传区）、local_repo（服务器公共区）
	tasksRoot    = filepath.Join(uploadDir, "tasks")
	localRepoDir = filepath.Join(uploadDir, "local_repo")

	// serverBasePath 反向代理前缀（如 /skopeo），留空表示挂在站点根。
	serverBasePath = normalizeBasePath(os.Getenv("BASE_PATH"))
)

const (
	uploadStatusUploading  = "uploading"
	uploadStatusCompleting = "completing"

	imageStatusReady      = "ready"
	imageStatusCompleting = "completing"
	imageStatusFailed     = "failed"
)

// uploadState 对应 <UPLOAD_DIR>/.meta/<name>.json。
type uploadState struct {
	Name         string `json:"name"`
	Size         int64  `json:"size"`
	ChunkSize    int64  `json:"chunkSize"`
	TotalChunks  int    `json:"totalChunks"`
	Sha256       string `json:"sha256,omitempty"` // init 时客户端提供的整文件 sha256，用于完成校验
	Status       string `json:"status"`           // uploading | completing
	CreatedAt    string `json:"createdAt"`
	LastActivity string `json:"lastActivity"`
}

func envString(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

// envBytes 解析带单位的字节数，如 32MB / 8M / 1048576。
func envBytes(key string, def int64) int64 {
	v := strings.ToUpper(strings.TrimSpace(os.Getenv(key)))
	if v == "" {
		return def
	}
	v = strings.ReplaceAll(v, "IB", "B") // 兼容 MiB 写法
	mult := int64(1)
	switch {
	case strings.HasSuffix(v, "GB"):
		mult, v = 1<<30, strings.TrimSuffix(v, "GB")
	case strings.HasSuffix(v, "MB"):
		mult, v = 1<<20, strings.TrimSuffix(v, "MB")
	case strings.HasSuffix(v, "KB"):
		mult, v = 1<<10, strings.TrimSuffix(v, "KB")
	case strings.HasSuffix(v, "G"):
		mult, v = 1<<30, strings.TrimSuffix(v, "G")
	case strings.HasSuffix(v, "M"):
		mult, v = 1<<20, strings.TrimSuffix(v, "M")
	case strings.HasSuffix(v, "K"):
		mult, v = 1<<10, strings.TrimSuffix(v, "K")
	case strings.HasSuffix(v, "B"):
		v = strings.TrimSuffix(v, "B")
	}
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil || n <= 0 {
		return def
	}
	return n * mult
}

// normalizeBasePath 把反向代理前缀规整为 "" 或 "/xxx"（无尾斜杠）。
func normalizeBasePath(v string) string {
	v = strings.TrimSpace(v)
	if v == "" || v == "/" {
		return ""
	}
	if !strings.HasPrefix(v, "/") {
		v = "/" + v
	}
	return strings.TrimRight(v, "/")
}

// taskDir 返回任务目录 tasks/<taskID>/
func taskDir(taskID string) string { return filepath.Join(tasksRoot, taskID) }

// taskFinalPath / taskStatePath / taskBitmapPath：任务目录内的最终文件 / 上传状态 / 分片位图。
// 物理隔离：每个 TaskID 一个目录，同名文件不会互相覆盖。
func taskFinalPath(taskID, name string) string { return filepath.Join(taskDir(taskID), name) }
func taskStatePath(taskID, name string) string { return filepath.Join(taskDir(taskID), name+".json") }
func taskBitmapPath(taskID, name string) string {
	return filepath.Join(taskDir(taskID), name+".bitmap")
}

// imagesDir 镜像记录目录：.images/<name>.json
func imagesDir() string { return filepath.Join(uploadDir, ".images") }

// localRepoPath 服务器公共区（local_repo/<name>）：供服务端本机镜像/来源使用。
func localRepoPath(name string) string { return filepath.Join(localRepoDir, name) }

// downloadTaskPath 镜像下载区：downloads/<taskID>/<name>
func downloadTaskPath(taskID, name string) string { return filepath.Join(downloadDir, taskID, name) }

// findTaskIDByName 按逻辑文件名在 tasks/ 下查找所属 TaskID。
func findTaskIDByName(name string) (string, bool) {
	entries, err := os.ReadDir(tasksRoot)
	if err != nil {
		return "", false
	}
	for _, e := range entries {
		if e.IsDir() && e.Name() != "" {
			if _, err := os.Stat(taskStatePath(e.Name(), name)); err == nil {
				return e.Name(), true
			}
		}
	}
	return "", false
}

func newTaskID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func writeJSONFile(p string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func readUploadState(taskID string, name string) (*uploadState, error) {
	data, err := os.ReadFile(taskStatePath(taskID, name))
	if err != nil {
		return nil, err
	}
	var st uploadState
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

func bitmapLen(total int) int { return (total + 7) / 8 }

func bitmapHas(buf []byte, i int) bool {
	byteIdx := i / 8
	return byteIdx < len(buf) && buf[byteIdx]&(1<<uint(i%8)) != 0
}

func bitmapSet(buf []byte, i int) {
	byteIdx := i / 8
	if byteIdx < len(buf) {
		buf[byteIdx] |= 1 << uint(i%8)
	}
}

func chunkLength(size, chunkSize int64, index, total int) int64 {
	if index < total-1 {
		return chunkSize
	}
	if n := size - int64(index)*chunkSize; n > 0 {
		return n
	}
	return 0
}

func missingChunks(buf []byte, total int) []int {
	missing := make([]int, 0)
	for i := 0; i < total; i++ {
		if !bitmapHas(buf, i) {
			missing = append(missing, i)
		}
	}
	return missing
}

// ======================= 路由注册 =======================

// registerUploadRoutes 把上传 v2 与镜像记录端点挂到给定路由组上（base path 已由调用方处理）。
func registerUploadRoutes(api *gin.RouterGroup) {
	api.POST("/upload/init", uploadInitHandler)
	api.POST("/upload/chunk", uploadChunkHandler)
	api.GET("/upload/resume", uploadResumeHandler)
	api.POST("/upload/complete", uploadCompleteHandler)
	api.DELETE("/upload/cancel", uploadCancelHandler)

	api.GET("/images", getImagesHandler)
	api.DELETE("/images", deleteImagesHandler)
}

// ======================= init =======================

type uploadInitReq struct {
	Filename  string `json:"filename"`
	Size      int64  `json:"size"`
	Sha256    string `json:"sha256"`
	Overwrite bool   `json:"overwrite"`
}

func uploadInitHandler(c *gin.Context) {
	var req uploadInitReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "请求参数错误"})
		return
	}
	name, err := sanitizeUploadFilename(req.Filename)
	if err != nil || req.Size <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "非法参数"})
		return
	}
	sha := strings.ToLower(strings.TrimSpace(req.Sha256))
	if sha != "" && !isHex64(sha) {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "非法 sha256"})
		return
	}

	uploadMu.Lock()
	defer uploadMu.Unlock()

	taskID := newTaskID()
	taskDirPath := taskDir(taskID)
	if err := os.MkdirAll(taskDirPath, 0o755); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"ok": false, "error": "创建任务目录失败"})
		return
	}

	if !req.Overwrite {
		if _, err := os.Stat(imageRecordPath(name)); err == nil {
			c.JSON(http.StatusConflict, gin.H{"ok": false, "conflict": "exists"})
			return
		}
		if _, ok := findTaskIDByName(name); ok {
			c.JSON(http.StatusConflict, gin.H{"ok": false, "conflict": "in_progress"})
			return
		}
	} else {
		// 覆盖：先清旧任务目录与旧成品，再重建
		if tid, ok := findTaskIDByName(name); ok {
			_ = os.RemoveAll(taskDir(tid))
		}
		removeImageRecord(name)
	}

	if err := os.MkdirAll(imagesDir(), 0o755); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"ok": false, "error": "创建镜像目录失败"})
		return
	}

	total := int((req.Size + uploadChunkSize - 1) / uploadChunkSize)
	if total <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "非法文件大小"})
		return
	}

	// 预分配：truncate 到声明大小（稀疏文件，不写数据）
	f, err := os.OpenFile(taskFinalPath(taskID, name), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"ok": false, "error": "创建目标文件失败"})
		return
	}
	if err := f.Truncate(req.Size); err != nil {
		f.Close()
		c.JSON(http.StatusInternalServerError, gin.H{"ok": false, "error": "预分配文件失败"})
		return
	}
	f.Close()

	// 位图全 0
	if err := os.WriteFile(taskBitmapPath(taskID, name), make([]byte, bitmapLen(total)), 0o644); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"ok": false, "error": "初始化分片位图失败"})
		return
	}

	now := time.Now().UTC().Format(time.RFC3339)
	st := uploadState{
		Name:         name,
		Size:         req.Size,
		ChunkSize:    uploadChunkSize,
		TotalChunks:  total,
		Sha256:       sha,
		Status:       uploadStatusUploading,
		CreatedAt:    now,
		LastActivity: now,
	}
	if err := writeJSONFile(taskStatePath(taskID, name), &st); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"ok": false, "error": "写入上传状态失败"})
		return
	}

	log.Infof("上传初始化: task=%s %s size=%d chunks=%d chunkSize=%d", taskID, name, req.Size, total, uploadChunkSize)
	markFileActive(taskFinalPath(taskID, name), "uploading")
	c.JSON(http.StatusOK, gin.H{
		"ok":          true,
		"taskId":      taskID,
		"filename":    name,
		"chunkSize":   uploadChunkSize,
		"totalChunks": total,
	})
}

func isHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// ======================= chunk =======================

var (
	errChunkTooLarge = errors.New("chunk size mismatch: too large")
	errChunkShort    = errors.New("chunk size mismatch: too short")
	errHashMismatch  = errors.New("chunk hash mismatch")
)

func uploadChunkHandler(c *gin.Context) {
	// v3：上传分片并发限流（上限 MAX_UPLOAD_CONCURRENCY），超限直接 429
	if !acquireUploadSlot() {
		c.JSON(http.StatusTooManyRequests, gin.H{"ok": false, "error": "上传并发超限，请稍后重试"})
		return
	}
	defer releaseUploadSlot()

	mr, err := c.Request.MultipartReader()
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "需要 multipart 请求"})
		return
	}

	var (
		filename   string
		indexStr   string
		shaHex     string
		gotFile    bool
		chunkIndex int
		processed  bool
	)

	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "解析 multipart 失败"})
			return
		}
		if part.FileName() == "" {
			val, _ := io.ReadAll(io.LimitReader(part, 4096))
			part.Close()
			switch part.FormName() {
			case "filename":
				filename = strings.TrimSpace(string(val))
			case "index":
				indexStr = strings.TrimSpace(string(val))
			case "sha256":
				shaHex = strings.ToLower(strings.TrimSpace(string(val)))
			}
			continue
		}

		// 文件体：必须能在流式处理前拿到 filename/index
		if gotFile {
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "只允许一个分片文件"})
			return
		}
		gotFile = true
		if filename == "" || indexStr == "" {
			part.Close()
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "分片字段（filename/index）需在文件体之前"})
			return
		}
		idx, convErr := strconv.Atoi(indexStr)
		if convErr != nil || idx < 0 {
			part.Close()
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "非法 index"})
			return
		}
		chunkIndex = idx
		if shaHex != "" && !isHex64(shaHex) {
			part.Close()
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "非法 sha256"})
			return
		}
		processed = true
		taskID, taskOK := findTaskIDByName(filename)
		if !taskOK {
			part.Close()
			c.JSON(http.StatusNotFound, gin.H{"ok": false, "error": "无此上传"})
			return
		}
		if code, resp := storeChunk(taskID, filename, idx, shaHex, part); code != http.StatusOK {
			part.Close()
			c.JSON(code, resp)
			return
		}
		part.Close()
	}

	if !gotFile || !processed {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "缺少分片文件"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "index": chunkIndex})
}

// storeChunk 流式接收一个分片：边读边算 sha256、边按偏移写入预分配文件。
// 返回非 200 时应直接作为响应；不会把整片读进内存。
// taskID+name 定位任务目录内的分片写入位置。
func storeChunk(taskID string, name string, index int, wantHash string, body io.Reader) (int, gin.H) {
	state, err := readUploadState(taskID, name)
	if err != nil {
		return http.StatusNotFound, gin.H{"ok": false, "error": "无此上传"}
	}
	if state.Status != uploadStatusUploading {
		return http.StatusConflict, gin.H{"ok": false, "error": "上传已完成校验或正在校验"}
	}
	if index >= state.TotalChunks {
		return http.StatusBadRequest, gin.H{"ok": false, "error": "index 越界"}
	}

	expected := chunkLength(state.Size, state.ChunkSize, index, state.TotalChunks)
	offset := int64(index) * state.ChunkSize

	f, err := os.OpenFile(taskFinalPath(taskID, name), os.O_RDWR, 0o644)
	if err != nil {
		return http.StatusNotFound, gin.H{"ok": false, "error": "目标文件不存在"}
	}
	defer f.Close()

	h := sha256.New()
	buf := make([]byte, 64*1024)
	var total int64
	for total < expected {
		want := int64(len(buf))
		if remain := expected - total; remain < want {
			want = remain
		}
		n, rerr := body.Read(buf[:want])
		if n > 0 {
			if _, werr := f.WriteAt(buf[:n], offset+total); werr != nil {
				return http.StatusInternalServerError, gin.H{"ok": false, "error": "写入分片失败"}
			}
			h.Write(buf[:n])
			total += int64(n)
		}
		if rerr != nil {
			if rerr == io.EOF {
				break
			}
			return http.StatusBadRequest, gin.H{"ok": false, "error": "读取分片失败"}
		}
		if n == 0 {
			break
		}
	}
	// 多传：只多读 1 字节判断，绝不写入越界内容
	if total == expected {
		var extra [1]byte
		if n, _ := body.Read(extra[:]); n > 0 {
			return http.StatusBadRequest, gin.H{"ok": false, "error": errChunkTooLarge.Error()}
		}
	}
	if total != expected {
		return http.StatusBadRequest, gin.H{"ok": false, "error": fmt.Sprintf("%s: 收到 %d 字节，应为 %d", errChunkShort.Error(), total, expected)}
	}
	if wantHash != "" {
		got := hex.EncodeToString(h.Sum(nil))
		if !strings.EqualFold(got, wantHash) {
			return http.StatusBadRequest, gin.H{"ok": false, "error": errHashMismatch.Error()}
		}
	}

	// 标记位图 + 刷新 lastActivity
	uploadMu.Lock()
	defer uploadMu.Unlock()

	state, err = readUploadState(taskID, name)
	if err != nil {
		return http.StatusNotFound, gin.H{"ok": false, "error": "无此上传"}
	}
	bm, err := os.ReadFile(taskBitmapPath(taskID, name))
	if err != nil || len(bm) < bitmapLen(state.TotalChunks) {
		return http.StatusInternalServerError, gin.H{"ok": false, "error": "分片位图缺失"}
	}
	bitmapSet(bm, index)
	if err := os.WriteFile(taskBitmapPath(taskID, name), bm, 0o644); err != nil {
		return http.StatusInternalServerError, gin.H{"ok": false, "error": "更新分片位图失败"}
	}
	state.LastActivity = time.Now().UTC().Format(time.RFC3339)
	if err := writeJSONFile(taskStatePath(taskID, name), state); err != nil {
		return http.StatusInternalServerError, gin.H{"ok": false, "error": "更新上传状态失败"}
	}
	return http.StatusOK, nil
}

// ======================= resume =======================

func uploadResumeHandler(c *gin.Context) {
	name, err := sanitizeUploadFilename(c.Query("filename"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "非法文件名"})
		return
	}
	taskID, ok := findTaskIDByName(name)
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"ok": false, "error": "无此上传"})
		return
	}
	state, err := readUploadState(taskID, name)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"ok": false, "error": "无此上传"})
		return
	}
	bm, err := os.ReadFile(taskBitmapPath(taskID, name))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"ok": false, "error": "分片位图不存在"})
		return
	}
	var missing []int
	if state.Status == uploadStatusUploading {
		missing = missingChunks(bm, state.TotalChunks)
	} else {
		missing = []int{}
	}
	c.JSON(http.StatusOK, gin.H{
		"ok":          true,
		"taskId":      taskID,
		"filename":    name,
		"chunkSize":   state.ChunkSize,
		"size":        state.Size,
		"totalChunks": state.TotalChunks,
		"missing":     missing,
	})
}

// ======================= complete =======================

func uploadCompleteHandler(c *gin.Context) {
	var req struct {
		Filename string `json:"filename"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "请求参数错误"})
		return
	}
	name, err := sanitizeUploadFilename(req.Filename)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "非法文件名"})
		return
	}

	uploadMu.Lock()
	taskID, taskExists := findTaskIDByName(name)
	if !taskExists {
		uploadMu.Unlock()
		if _, ierr := os.Stat(imageRecordPath(name)); ierr == nil {
			c.JSON(http.StatusConflict, gin.H{"ok": false, "error": "该文件已完成上传"})
			return
		}
		c.JSON(http.StatusNotFound, gin.H{"ok": false, "error": "无此上传"})
		return
	}
	state, err := readUploadState(taskID, name)
	if err != nil {
		uploadMu.Unlock()
		c.JSON(http.StatusNotFound, gin.H{"ok": false, "error": "无此上传"})
		return
	}
	if state.Status == uploadStatusCompleting {
		uploadMu.Unlock()
		c.JSON(http.StatusConflict, gin.H{"ok": false, "error": "该文件正在校验"})
		return
	}

	bm, err := os.ReadFile(taskBitmapPath(taskID, name))
	if err != nil {
		uploadMu.Unlock()
		c.JSON(http.StatusInternalServerError, gin.H{"ok": false, "error": "分片位图缺失"})
		return
	}
	missing := missingChunks(bm, state.TotalChunks)
	if len(missing) > 0 {
		uploadMu.Unlock()
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "分片不齐", "missing": missing})
		return
	}

	now := time.Now().UTC().Format(time.RFC3339)
	state.Status = uploadStatusCompleting
	state.LastActivity = now
	if err := writeJSONFile(taskStatePath(taskID, name), state); err != nil {
		uploadMu.Unlock()
		c.JSON(http.StatusInternalServerError, gin.H{"ok": false, "error": "更新上传状态失败"})
		return
	}
	// 先落一条 completing 记录，前端据此显示“校验中”
	rec := imageRecord{
		Name:       name,
		TaskID:     taskID,
		Address:    taskFinalPath(taskID, name),
		Size:       state.Size,
		Sha256:     state.Sha256,
		Status:     imageStatusCompleting,
		UploadedAt: now,
		Mtime:      now,
	}
	if err := writeImageRecord(&rec); err != nil {
		uploadMu.Unlock()
		c.JSON(http.StatusInternalServerError, gin.H{"ok": false, "error": "写入镜像记录失败"})
		return
	}
	uploadMu.Unlock()

	go verifyUpload(taskID, name)
	c.JSON(http.StatusOK, gin.H{"ok": true, "status": imageStatusCompleting})
}

// verifyUpload 后台对最终文件做一次顺序读，计算整文件 sha256，并把记录转为 ready/failed。
func verifyUpload(taskID string, name string) {
	defer func() {
		if r := recover(); r != nil {
			log.Errorf("校验镜像包 %s 时 panic: %v", name, r)
			finishVerify(taskID, name, "", false, fmt.Errorf("内部错误: %v", r))
		}
	}()

	state, err := readUploadState(taskID, name)
	if err != nil {
		return // 已被删除/取消
	}

	f, err := os.Open(taskFinalPath(taskID, name))
	if err != nil {
		finishVerify(taskID, name, "", false, err)
		return
	}
	h := sha256.New()
	buf := make([]byte, 1<<20)
	if _, err := io.CopyBuffer(h, f, buf); err != nil {
		f.Close()
		finishVerify(taskID, name, "", false, err)
		return
	}
	f.Close()

	sum := hex.EncodeToString(h.Sum(nil))
	if state.Sha256 != "" && !strings.EqualFold(sum, state.Sha256) {
		finishVerify(taskID, name, sum, false, fmt.Errorf("整文件 sha256 不匹配（客户端 %s，实测 %s）", state.Sha256, sum))
		return
	}
	finishVerify(taskID, name, sum, true, nil)
}

func finishVerify(taskID string, name string, sum string, ok bool, cause error) {
	uploadMu.Lock()
	defer uploadMu.Unlock()

	rec, err := readImageRecord(name)
	if err != nil {
		removeTaskFiles(taskID, name) // 记录已被用户删除，清理残留状态
		return
	}
	now := time.Now().UTC().Format(time.RFC3339)
	rec.Sha256 = sum
	rec.Mtime = now
	if ok {
		rec.Status = imageStatusReady
		log.Infof("镜像包校验完成: %s sha256=%s", name, sum)
	} else {
		rec.Status = imageStatusFailed
		log.Warnf("镜像包校验失败: %s: %v（文件保留，可用 DELETE /images 清理）", name, cause)
	}
	_ = writeImageRecord(rec)
	removeTaskFiles(taskID, name)
	markFileIdle(taskFinalPath(taskID, name))
	invalidateFilesCache()
}

// ======================= cancel =======================

func uploadCancelHandler(c *gin.Context) {
	name, err := sanitizeUploadFilename(c.Query("filename"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "非法文件名"})
		return
	}
	uploadMu.Lock()
	defer uploadMu.Unlock()

	taskID, taskExists := findTaskIDByName(name)
	if taskExists {
		// 已经完成的成品不因 cancel 被删掉（避免误删 ready 文件）
		if _, err := os.Stat(imageRecordPath(name)); err != nil {
			_ = os.Remove(taskFinalPath(taskID, name))
		}
		removeTaskFiles(taskID, name)
		markFileIdle(taskFinalPath(taskID, name))
		invalidateFilesCache()
	}
	log.Infof("上传已取消: %s", name)
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// removeTaskFiles 清理任务目录内的位图与状态文件（就绪成品保留最终文件）。
func removeTaskFiles(taskID string, name string) {
	_ = os.Remove(taskStatePath(taskID, name))
	_ = os.Remove(taskBitmapPath(taskID, name))
}

// sanitizeUploadFilename 去掉路径成分并拒绝 .. / 空文件名 / HTML 特殊字符与控制字符。
func sanitizeUploadFilename(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", fmt.Errorf("empty filename")
	}
	clean := filepath.Base(filepath.Clean(name))
	if clean == "." || clean == ".." || clean == "" {
		return "", fmt.Errorf("invalid filename")
	}
	// 安全：拒绝 HTML 特殊字符与控制字符（前端已做 HTML 转义，这里做纵深防御；
	// 同时避免文件名进入 Content-Disposition 响应头时造成异常）。
	if strings.ContainsAny(clean, `/\<>"`) || strings.IndexFunc(clean, func(r rune) bool {
		return r < 0x20 || r == 0x7f
	}) >= 0 {
		return "", fmt.Errorf("invalid filename")
	}
	return clean, nil
}
