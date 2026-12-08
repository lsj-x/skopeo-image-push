package web

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
	"github.com/silenceper/log"
)

// activeFiles v3：活跃文件注册表。
// key 为规范化后的绝对路径，value 为占用状态：uploading / downloading / pulling / pushing。
// 查询列表时据此打状态标记，删除接口据此拦截活跃文件，避免误删正在收发/推送的文件。
var activeFiles sync.Map

// activeKey 把路径规范化成绝对路径，作为注册表 key（同一文件不同写法视为同一项）。
func activeKey(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(p)
}

// markFileActive 标记文件正在使用中。
func markFileActive(p, status string) {
	if p == "" {
		return
	}
	activeFiles.Store(activeKey(p), status)
}

// markFileIdle 解除文件的活跃标记。
func markFileIdle(p string) {
	if p == "" {
		return
	}
	activeFiles.Delete(activeKey(p))
}

// fileActiveStatus 查询文件活跃状态；第二个返回值表示是否活跃。
func fileActiveStatus(p string) (string, bool) {
	v, ok := activeFiles.Load(activeKey(p))
	if !ok {
		return "", false
	}
	s, _ := v.(string)
	if s == "" {
		s = "uploading"
	}
	return s, true
}

// isManagedPath 判断路径是否落在三轨制存储区（tasks / local_repo / downloads）内，防止越界删除。
func isManagedPath(abs string) bool {
	roots := []string{tasksRoot, localRepoDir, downloadDir}
	for _, root := range roots {
		rootAbs := activeKey(root)
		rel, err := filepath.Rel(rootAbs, abs)
		if err != nil {
			continue
		}
		if rel == "." || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
			continue
		}
		return true
	}
	return false
}

// cleanupAfterFileDelete 删除文件后清理其关联的上传任务/下载任务元数据，
// 并同步移除活跃标记、失效文件列表缓存（v3.1：防止幽灵状态与缓存残留）。
func cleanupAfterFileDelete(abs string) {
	markFileIdle(abs)
	defer invalidateFilesCache()
	// 网页上传区：tasks/<TaskID>/<name>
	if rel, err := filepath.Rel(activeKey(tasksRoot), abs); err == nil && !strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel) {
		parts := strings.Split(filepath.ToSlash(rel), "/")
		if len(parts) == 2 {
			tid, name := parts[0], parts[1]
			_ = os.Remove(taskStatePath(tid, name))
			_ = os.Remove(taskBitmapPath(tid, name))
			_ = os.Remove(imageRecordPath(name))
			// 任务目录已空则一并删除
			if entries, derr := os.ReadDir(taskDir(tid)); derr == nil && len(entries) == 0 {
				_ = os.Remove(taskDir(tid))
			}
		}
		return
	}
	// 镜像下载区：downloads/<TaskID>/<name>，目录空则删除
	if rel, err := filepath.Rel(activeKey(downloadDir), abs); err == nil && !strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel) {
		dir := filepath.Dir(abs)
		if entries, derr := os.ReadDir(dir); derr == nil && len(entries) == 0 {
			_ = os.Remove(dir)
		}
	}
}

// apiDeleteFilesHandler 删除单个文件或清空所有空闲文件。
//   - DELETE /api/files?path=<绝对路径>：删除单个文件；活跃文件返回 403。
//   - DELETE /api/files?all=true：清空全部空闲文件，跳过活跃文件并返回跳过数量。
func apiDeleteFilesHandler(c *gin.Context) {
	if p := strings.TrimSpace(c.Query("path")); p != "" {
		abs := activeKey(p)
		if !isManagedPath(abs) {
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "非法路径"})
			return
		}
		if st, ok := fileActiveStatus(abs); ok {
			c.JSON(http.StatusForbidden, gin.H{"ok": false, "error": "文件正在使用中（" + st + "），暂不能删除", "status": st})
			return
		}
		// 正在后台校验（completing）的上传成品也禁止删除，避免校验读到半截文件
		base := filepath.Base(abs)
		if tid, ok := findTaskIDByName(base); ok {
			if st, err := readUploadState(tid, base); err == nil && st.Status == uploadStatusCompleting {
				c.JSON(http.StatusForbidden, gin.H{"ok": false, "error": "文件正在校验中，暂不能删除", "status": uploadStatusCompleting})
				return
			}
		}
		if _, err := os.Stat(abs); err != nil {
			c.JSON(http.StatusNotFound, gin.H{"ok": false, "error": "文件不存在或已被其他用户删除"})
			return
		}
		if err := os.Remove(abs); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"ok": false, "error": "删除失败: " + err.Error()})
			return
		}
		cleanupAfterFileDelete(abs)
		log.Infof("已删除文件: %s", abs)
		c.JSON(http.StatusOK, gin.H{"ok": true})
		return
	}

	if c.Query("all") != "true" {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "删除全部需要 ?all=true"})
		return
	}

	deleted, skipped := 0, 0
	for _, f := range listFilesFlattened() {
		abs := activeKey(f.FilePath)
		if _, active := fileActiveStatus(abs); active {
			skipped++
			continue
		}
		if err := os.Remove(abs); err != nil {
			continue
		}
		cleanupAfterFileDelete(abs)
		deleted++
	}
	log.Infof("已清空空闲文件：删除 %d 个，跳过 %d 个活跃文件", deleted, skipped)
	c.JSON(http.StatusOK, gin.H{"ok": true, "deleted": deleted, "skipped": skipped})
}
