package web

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/silenceper/log"
)

// imageRecord 对应 <UPLOAD_DIR>/.images/<name>.json。
// 格式预留扩展：v1.1 幂等检查会追加 imageID/refs 字段，整体读写无需迁移。
type imageRecord struct {
	Name       string `json:"name"`
	TaskID     string `json:"taskId,omitempty"` // v3: 所属任务 TaskID（物理隔离目录 tasks/<TaskID>/<name>）
	Address    string `json:"address"`
	Size       int64  `json:"size"`
	Sha256     string `json:"sha256"`
	Status     string `json:"status"` // ready | completing | failed
	UploadedAt string `json:"uploadedAt"`
	Mtime      string `json:"mtime"`
}

func imageRecordPath(name string) string {
	return filepath.Join(imagesDir(), name+".json")
}

func readImageRecord(name string) (*imageRecord, error) {
	data, err := os.ReadFile(imageRecordPath(name))
	if err != nil {
		return nil, err
	}
	var rec imageRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

func writeImageRecord(rec *imageRecord) error {
	if err := os.MkdirAll(imagesDir(), 0o755); err != nil {
		return err
	}
	return writeJSONFile(imageRecordPath(rec.Name), rec)
}

// listImageRecords 读取 .images/ 下所有正式记录，按上传时间倒序。
func listImageRecords() []imageRecord {
	records := make([]imageRecord, 0)
	entries, err := os.ReadDir(imagesDir())
	if err != nil {
		return records
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		name := strings.TrimSuffix(e.Name(), ".json")
		rec, err := readImageRecord(name)
		if err != nil {
			log.Warnf("读取镜像记录失败 %s: %v", e.Name(), err)
			continue
		}
		records = append(records, *rec)
	}
	sort.Slice(records, func(i, j int) bool { return records[i].UploadedAt > records[j].UploadedAt })
	return records
}

// removeImageRecord 删除镜像记录与对应任务文件（忽略不存在）。
func removeImageRecord(name string) {
	defer invalidateFilesCache()
	rec, err := readImageRecord(name)
	if err == nil && rec.TaskID != "" {
		p := taskFinalPath(rec.TaskID, rec.Name)
		_ = os.Remove(p)
		_ = os.Remove(taskStatePath(rec.TaskID, rec.Name))
		_ = os.Remove(taskBitmapPath(rec.TaskID, rec.Name))
		markFileIdle(p)
	}
	_ = os.Remove(imageRecordPath(name))
	if err != nil {
		// 任务状态文件已被清理（已完成/已取消）时，按名称兜底定位任务目录
		if tid, ok := findTaskIDByName(name); ok {
			_ = os.RemoveAll(taskDir(tid))
		}
	}
}

// GET /images[?name=]
func getImagesHandler(c *gin.Context) {
	if name := strings.TrimSpace(c.Query("name")); name != "" {
		clean, err := sanitizeUploadFilename(name)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "非法文件名"})
			return
		}
		rec, err := readImageRecord(clean)
		if err != nil {
			c.JSON(http.StatusNotFound, gin.H{"ok": false, "error": "记录不存在"})
			return
		}
		c.JSON(http.StatusOK, rec)
		return
	}
	c.JSON(http.StatusOK, listImageRecords())
}

// DELETE /images?name=xxx 或 DELETE /images?all=true
func deleteImagesHandler(c *gin.Context) {
	if name := strings.TrimSpace(c.Query("name")); name != "" {
		clean, err := sanitizeUploadFilename(name)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "非法文件名"})
			return
		}
		if _, err := os.Stat(imageRecordPath(clean)); err != nil {
			c.JSON(http.StatusNotFound, gin.H{"ok": false, "error": "记录不存在"})
			return
		}
		removeImageRecord(clean)
		log.Infof("已删除镜像: %s", clean)
		c.JSON(http.StatusOK, gin.H{"ok": true})
		return
	}

	if c.Query("all") != "true" {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "删除全部需要 ?all=true"})
		return
	}

	deleted := 0
	for _, rec := range listImageRecords() {
		removeImageRecord(rec.Name)
		deleted++
	}
	// 清空时一并清理未完成上传的任务目录残留
	if entries, err := os.ReadDir(tasksRoot); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				_ = os.RemoveAll(filepath.Join(tasksRoot, e.Name()))
			}
		}
	}
	log.Infof("已清空全部镜像/上传残留，共删除 %d 条记录", deleted)
	c.JSON(http.StatusOK, gin.H{"ok": true, "deleted": deleted})
}
