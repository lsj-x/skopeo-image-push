package web

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// fileEntry 全局文件列表项（v3：覆盖网页上传 / 服务器本地 / 镜像下载三源）。
type fileEntry struct {
	DisplayName string `json:"displayName"`
	FilePath    string `json:"filePath"`
	Source      string `json:"source"` // web | local | download
	Size        int64  `json:"size"`
	ModifyTime  string `json:"modifyTime"`
	Status      string `json:"status"` // ready | completing | failed | local | done
}

// listFilesFlattened 扫描三轨制存储，把所有文件拍平成全局列表。
// 来源：tasks（网页上传）/ local_repo（服务器本地）/ downloads（镜像下载）。
func listFilesFlattened() []fileEntry {
	var out []fileEntry

	// 网页上传区：tasks/<TaskID>/<文件名>
	taskEntries, err := os.ReadDir(tasksRoot)
	if err == nil {
		for _, e := range taskEntries {
			if !e.IsDir() {
				continue
			}
			tid := e.Name()
			sub, err := os.ReadDir(taskDir(tid))
			if err != nil {
				continue
			}
			for _, se := range sub {
				if se.IsDir() || strings.HasPrefix(se.Name(), ".") {
					continue
				}
				name := se.Name()
				if strings.HasSuffix(name, ".json") || strings.HasSuffix(name, ".bitmap") || strings.HasSuffix(name, ".tmp") {
					continue // 任务元文件，不是镜像文件
				}
				entry := fileEntry{
					DisplayName: name,
					FilePath:    taskFinalPath(tid, name),
					Source:      "web",
					Status:      uploadStatusUploading,
				}
				if rec, rerr := readImageRecord(name); rerr == nil {
					entry.Size = rec.Size
					entry.ModifyTime = rec.Mtime
					entry.Status = rec.Status
				} else if st, serr := readUploadState(tid, name); serr == nil {
					entry.Size = st.Size
					entry.ModifyTime = st.LastActivity
					entry.Status = st.Status
				} else {
					info, ierr := se.Info()
					if ierr == nil {
						entry.Size = info.Size()
					}
					entry.ModifyTime = time.Now().UTC().Format(time.RFC3339)
				}
				out = append(out, entry)
			}
		}
	}

	// 服务器公共区：local_repo/<文件名>
	localEntries, err := os.ReadDir(localRepoDir)
	if err == nil {
		for _, e := range localEntries {
			if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
				continue
			}
			name := e.Name()
			info, ierr := e.Info()
			if ierr != nil {
				continue
			}
			out = append(out, fileEntry{
				DisplayName: name,
				FilePath:    localRepoPath(name),
				Source:      "local",
				Size:        info.Size(),
				ModifyTime:  info.ModTime().UTC().Format(time.RFC3339),
				Status:      "local",
			})
		}
	}

	// 镜像下载区：downloads/<TaskID>/<文件名>
	downloadEntries, err := os.ReadDir(downloadDir)
	if err == nil {
		for _, e := range downloadEntries {
			if !e.IsDir() {
				continue
			}
			tid := e.Name()
			sub, derr := os.ReadDir(filepath.Join(downloadDir, tid))
			if derr != nil {
				continue
			}
			for _, se := range sub {
				if se.IsDir() || strings.HasPrefix(se.Name(), ".") {
					continue
				}
				name := se.Name()
				if strings.HasSuffix(name, ".json") || strings.HasSuffix(name, ".bitmap") || strings.HasSuffix(name, ".tmp") {
					continue
				}
				info, ierr := se.Info()
				if ierr != nil {
					continue
				}
				out = append(out, fileEntry{
					DisplayName: name,
					FilePath:    downloadTaskPath(tid, name),
					Source:      "download",
					Size:        info.Size(),
					ModifyTime:  info.ModTime().UTC().Format(time.RFC3339),
					Status:      "done",
				})
			}
		}
	}

	// v3：用活跃注册表覆盖状态（uploading/downloading/pulling/pushing）
	for i := range out {
		if st, ok := fileActiveStatus(out[i].FilePath); ok {
			out[i].Status = st
		}
	}

	sort.Slice(out, func(i, j int) bool { return out[i].ModifyTime > out[j].ModifyTime })
	return out
}

// v3.1：文件列表短期缓存，减少多用户同时刷新时对三个目录的重复扫描。
// 有任何文件变更（上传完成/删除/推送清理/导出完成）时调用 invalidateFilesCache 立即失效。
const filesCacheTTL = 3 * time.Second

var filesCache struct {
	mu   sync.Mutex
	at   time.Time
	data []fileEntry
}

func invalidateFilesCache() {
	filesCache.mu.Lock()
	filesCache.at = time.Time{}
	filesCache.data = nil
	filesCache.mu.Unlock()
}

func cachedFilesFlattened() []fileEntry {
	filesCache.mu.Lock()
	if !filesCache.at.IsZero() && time.Since(filesCache.at) < filesCacheTTL {
		out := make([]fileEntry, len(filesCache.data))
		copy(out, filesCache.data)
		filesCache.mu.Unlock()
		return out
	}
	filesCache.mu.Unlock()

	data := listFilesFlattened()
	filesCache.mu.Lock()
	filesCache.at = time.Now()
	filesCache.data = data
	filesCache.mu.Unlock()

	out := make([]fileEntry, len(data))
	copy(out, data)
	return out
}

// GET /api/files -> 全局拍平文件列表（v3）
func apiFilesHandler(c *gin.Context) {
	c.JSON(http.StatusOK, cachedFilesFlattened())
}

// apiFileDownloadHandler GET /api/files/download?path=<绝对路径>：流式下载三轨存储区文件。
// 路径校验复用 isManagedPath 防越界读取；只读操作，不做活跃拦截。
func apiFileDownloadHandler(c *gin.Context) {
	p := strings.TrimSpace(c.Query("path"))
	if p == "" {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "缺少 path 参数"})
		return
	}
	abs := activeKey(p)
	if !isManagedPath(abs) {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "非法路径"})
		return
	}
	f, err := os.Open(abs)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"ok": false, "error": "文件不存在或已被其他用户删除"})
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		c.JSON(http.StatusNotFound, gin.H{"ok": false, "error": "文件不存在或已被其他用户删除"})
		return
	}
	c.Header("Content-Disposition", `attachment; filename="`+st.Name()+`"`)
	c.Header("Content-Type", "application/octet-stream")
	c.Header("Content-Length", fmt.Sprintf("%d", st.Size()))
	c.Status(http.StatusOK)
	_, _ = io.Copy(c.Writer, f)
}
