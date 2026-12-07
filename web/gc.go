package web

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/silenceper/log"
)

// startGCLoop 启动后台清理 goroutine：启动时扫一轮，之后每小时一轮。
func startGCLoop() {
	maxIdle := time.Duration(uploadGCHours) * time.Hour
	go func() {
		gcOnce(maxIdle, time.Now())
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for range ticker.C {
			gcOnce(maxIdle, time.Now())
		}
	}()
}

// gcOnce 清理闲置超时的未完成上传，返回清理数量。
// 只删“有位图 + 状态文件”的上传，绝不动没有记录的成品文件（可能是 v1 遗留）。
func gcOnce(maxIdle time.Duration, now time.Time) int {
	removed := 0
	entries, err := os.ReadDir(metaDir())
	if err != nil {
		return 0
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		name := strings.TrimSuffix(e.Name(), ".json")
		st, err := readUploadState(name)
		if err != nil {
			continue
		}
		last, err := time.Parse(time.RFC3339, st.LastActivity)
		if err != nil {
			continue
		}
		if now.Sub(last) <= maxIdle {
			continue
		}
		_ = os.Remove(finalFilePath(name))
		removeMeta(name)
		log.Infof("GC: 清理闲置上传 %s（最后活动 %s）", name, st.LastActivity)
		removed++
	}
	warnOrphans()
	return removed
}

// warnOrphans 对根目录下既无上传状态、也无镜像记录的大文件只记 warn，不自动删除。
func warnOrphans() {
	entries, err := os.ReadDir(uploadDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		name := e.Name()
		if _, err := os.Stat(metaJSONPath(name)); err == nil {
			continue
		}
		if _, err := readImageRecord(name); err == nil {
			continue
		}
		log.Warnf("GC: 发现无记录的镜像文件 %s（可能是 v1 遗留，未自动删除）", filepath.Join(uploadDir, name))
	}
}
