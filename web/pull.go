package web

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
	"github.com/silenceper/log"
)

// pullRequest POST /api/pull 请求体。
type pullRequest struct {
	Source           string `json:"source"`           // 源镜像地址，如 127.0.0.1:5000/library/nginx:latest
	Username         string `json:"username"`         // 源仓库账号（可选）
	Password         string `json:"password"`         // 源仓库密码（可选）
	SaveFileName     string `json:"saveFileName"`     // 导出文件名（可选，默认取镜像名）
	Parallel         int    `json:"parallel"`         // 并发层数（2/4/8/16，默认4）
	SkipTLS          bool   `json:"skipTLS"`          // 跳过源仓库 TLS 校验（默认 false，即校验证书）
	DeleteAfter      bool   `json:"deleteAfter"`      // 浏览器下载完成后删除服务器上的导出 tar
	ArchiveRef       string `json:"archiveRef"`       // 归档内镜像名:标签（可选，默认取源镜像名:tag）
	ArchiveTransport string `json:"archiveTransport"` // 归档传输格式：docker-archive（默认）/ oci-archive
}

// archiveTransportDefault 归档传输格式默认值（docker-archive：docker save 格式 tar）。
const archiveTransportDefault = "docker-archive"

// validArchiveTransports skopeo 支持的本地归档传输列表。
var validArchiveTransports = map[string]bool{
	"docker-archive": true,
	"oci-archive":    true,
}

// pullDeleteAfter 记录需要在浏览器下载完成后删除服务器 tar 的导出任务（taskID -> true）。
var pullDeleteAfter sync.Map

// defaultSaveName 从镜像地址推导导出文件名：镜像名 + tag（如 nginx:v1 → nginx_v1）。
// 会先剥离 scheme、registry 端口与 digest，避免把冒号/斜杠带进文件名。
func defaultSaveName(source string) string {
	s := strings.TrimSpace(source)
	s = strings.TrimPrefix(strings.TrimPrefix(s, "docker://"), "http://")
	s = strings.TrimPrefix(strings.TrimPrefix(s, "https://"), "//")
	// 去掉 @sha256:...（digest 不参与文件名）
	if i := strings.Index(s, "@"); i >= 0 {
		s = s[:i]
	}
	// 提取 tag（注意 registry:port 的冒号在最后一个 / 之前）
	tag := ""
	if i := strings.LastIndex(s, ":"); i > strings.LastIndex(s, "/") {
		tag = s[i+1:]
		s = s[:i]
	}
	base := filepath.Base(s)
	if base == "." || base == "/" || base == "" {
		base = "image"
	}
	if tag != "" {
		tag = strings.Map(func(r rune) rune {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
				return r
			}
			return '-'
		}, tag)
		tag = strings.Trim(tag, ".-")
		if tag != "" {
			base += "_" + tag
		}
	}
	return base
}

// defaultArchiveRef 由源镜像推导 docker-archive 内的镜像引用（name:tag）。
// 源镜像带 digest 时去掉 digest；没有 tag 时补 :latest。
func defaultArchiveRef(source string) string {
	s := strings.TrimSpace(source)
	s = strings.TrimPrefix(strings.TrimPrefix(s, "docker://"), "http://")
	s = strings.TrimPrefix(strings.TrimPrefix(s, "https://"), "//")
	if i := strings.Index(s, "@"); i >= 0 {
		s = s[:i]
	}
	if s == "" {
		return ""
	}
	// 最后一个冒号在最后一个斜杠之前，说明只有 registry 端口、没有 tag
	if i := strings.LastIndex(s, ":"); i <= strings.LastIndex(s, "/") {
		s += ":latest"
	}
	return s
}

// validateArchiveRef 校验用户填写的归档内镜像引用，避免空白/控制字符破坏参数。
func validateArchiveRef(ref string) error {
	if ref == "" {
		return nil
	}
	if len(ref) > 255 {
		return fmt.Errorf("too long")
	}
	if strings.ContainsAny(ref, " \t\r\n") {
		return fmt.Errorf("contains whitespace")
	}
	if strings.IndexFunc(ref, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
		return fmt.Errorf("contains control char")
	}
	if strings.HasPrefix(ref, ":") || strings.HasSuffix(ref, ":") {
		return fmt.Errorf("invalid ref")
	}
	return nil
}

var taskIDRe = regexp.MustCompile(`^[a-f0-9]{8,40}$`)

// apiPullHandler POST /api/pull：创建导出任务，推入导出队列（受 MAX_PULL_CONCURRENCY 限流）。
func apiPullHandler(c *gin.Context) {
	var req pullRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "请求参数错误"})
		return
	}
	src := strings.TrimSpace(req.Source)
	src = strings.TrimPrefix(src, "docker://")
	src = strings.TrimPrefix(src, "https://")
	src = strings.TrimPrefix(src, "http://")
	if src == "" || strings.ContainsAny(src, " \t\r\n") {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "非法源镜像地址"})
		return
	}

	name := strings.TrimSpace(req.SaveFileName)
	// docker-archive:<path>:<ref> 用冒号分隔，路径里出现冒号会被 skopeo 误解析。
	// 在 sanitize 之前检查原始输入，避免 Windows 下 filepath.Base 把 "a:b" 当成卷名截断。
	if strings.Contains(name, ":") {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "导出文件名不能包含冒号（会与归档镜像引用冲突）"})
		return
	}
	if name == "" {
		name = defaultSaveName(src)
	}
	name, err := sanitizeUploadFilename(name)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "非法导出文件名"})
		return
	}
	if !strings.HasSuffix(name, ".tar") {
		name += ".tar"
	}

	archiveRef := strings.TrimSpace(req.ArchiveRef)
	if archiveRef == "" {
		archiveRef = defaultArchiveRef(src)
	} else if err := validateArchiveRef(archiveRef); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "非法的归档内镜像名:标签"})
		return
	}

	archiveTransport := strings.TrimSpace(req.ArchiveTransport)
	if archiveTransport == "" {
		archiveTransport = archiveTransportDefault
	}
	if !validArchiveTransports[archiveTransport] {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "不支持的归档传输格式，仅支持 docker-archive / oci-archive"})
		return
	}

	parallel := req.Parallel
	if parallel != 2 && parallel != 4 && parallel != 8 && parallel != 16 {
		parallel = 4
	}

	taskID := newTaskID()
	saveTo := downloadTaskPath(taskID, name)
	if err := os.MkdirAll(filepath.Dir(saveTo), 0o755); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"ok": false, "error": "创建下载目录失败"})
		return
	}

	job := pullJob{
		taskID:           taskID,
		src:              src,
		saveTo:           saveTo,
		username:         req.Username,
		password:         req.Password,
		parallel:         parallel,
		skipTLS:          req.SkipTLS,
		archiveRef:       archiveRef,
		archiveTransport: archiveTransport,
	}
	// 队列满时立即返回 429，避免请求一直挂起、前端误以为没反应
	select {
	case pullJobs <- job:
	default:
		_ = os.RemoveAll(filepath.Dir(saveTo))
		c.JSON(http.StatusTooManyRequests, gin.H{"ok": false, "error": "导出队列已满（最多排队 64 个），请稍后重试"})
		return
	}
	if req.DeleteAfter {
		pullDeleteAfter.Store(taskID, true)
	}
	log.Infof("导出任务入队: task=%s src=%s -> %s", taskID, src, saveTo)
	c.JSON(http.StatusOK, gin.H{"ok": true, "taskId": taskID, "saveFileName": name, "status": "pulling"})
}

// findPullFile 在 downloads/<TaskID>/ 下定位导出文件（忽略隐藏文件与元数据）。
func findPullFile(taskID string) (string, error) {
	if !taskIDRe.MatchString(taskID) {
		return "", fmt.Errorf("非法 TaskID")
	}
	dir := filepath.Join(downloadDir, taskID)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		p := filepath.Join(dir, e.Name())
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
			return p, nil
		}
	}
	return "", fmt.Errorf("导出文件不存在")
}

// apiPullFileHandler GET /api/pull/:taskId/file：流式下载导出文件（受 MAX_DOWNLOAD_CONCURRENCY 限流）。
func apiPullFileHandler(c *gin.Context) {
	taskID := c.Param("taskId")
	// v3.1：严格校验 TaskID 格式，非法参数直接 400，防止路径穿越探测
	if !taskIDRe.MatchString(taskID) {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "非法 TaskID"})
		return
	}
	p, err := findPullFile(taskID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"ok": false, "error": "该文件已被其他用户删除，列表已刷新"})
		return
	}
	if !acquireDownloadSlot() {
		c.JSON(http.StatusTooManyRequests, gin.H{"ok": false, "error": "下载并发已满，请稍后再试"})
		return
	}
	defer releaseDownloadSlot()

	f, err := os.Open(p)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"ok": false, "error": "该文件已被其他用户删除，列表已刷新"})
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"ok": false, "error": "读取文件失败"})
		return
	}

	markFileActive(p, "downloading")
	defer markFileIdle(p)

	c.Header("Content-Disposition", `attachment; filename="`+st.Name()+`"`)
	c.Header("Content-Type", "application/octet-stream")
	c.Header("Content-Length", fmt.Sprintf("%d", st.Size()))
	c.Status(http.StatusOK)
	if _, err := io.Copy(c.Writer, f); err != nil {
		log.Warnf("下载文件中断: %s: %v", p, err)
		return
	}
	// 按需在浏览器下载完成后删除服务器上的导出 tar，避免下载区长期堆积
	if v, ok := pullDeleteAfter.LoadAndDelete(taskID); ok && v.(bool) {
		if rmErr := os.Remove(p); rmErr != nil {
			log.Warnf("下载完成后删除导出文件失败: %s: %v", p, rmErr)
		} else {
			invalidateFilesCache()
			_ = os.Remove(filepath.Dir(p)) // 任务目录为空时顺手清理
		}
	}
}

// apiPullLogHandler GET /api/pull/:taskId/log：返回任务日志快照（便于页面刷新后恢复）。
func apiPullLogHandler(c *gin.Context) {
	taskID := c.Param("taskId")
	c.JSON(http.StatusOK, gin.H{"ok": true, "taskId": taskID, "status": taskLogStatusOf(taskID), "log": taskLogSnapshot(taskID)})
}
