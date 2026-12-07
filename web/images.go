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

// removeImageRecord 删除记录与对应文件（忽略不存在）。
func removeImageRecord(name string) {
	_ = os.Remove(imageRecordPath(name))
	_ = os.Remove(finalFilePath(name))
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
		removeMeta(clean)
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
	// 清空时一并清理未完成上传的残留
	if entries, err := os.ReadDir(metaDir()); err == nil {
		for _, e := range entries {
			_ = os.Remove(filepath.Join(metaDir(), e.Name()))
		}
	}
	if entries, err := os.ReadDir(uploadDir); err == nil {
		for _, e := range entries {
			if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
				continue
			}
			_ = os.Remove(filepath.Join(uploadDir, e.Name()))
		}
	}
	log.Infof("已清空全部镜像/上传残留，共删除 %d 条记录", deleted)
	c.JSON(http.StatusOK, gin.H{"ok": true, "deleted": deleted})
}
