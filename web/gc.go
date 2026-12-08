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
	maxStale := time.Duration(staleFileDays) * 24 * time.Hour
	go func() {
		gcOnce(maxIdle, time.Now())
		sweepStaleFiles(maxStale, time.Now())
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for range ticker.C {
			gcOnce(maxIdle, time.Now())
			sweepStaleFiles(maxStale, time.Now())
		}
	}()
}

// sweepStaleFiles v3 定时清道夫：清理 tasks/downloads 下超过 maxAge 且空闲的残包。
// 跳过活跃文件（上传/推送/导出/下载中），local_repo 不参与自动清理。
func sweepStaleFiles(maxAge time.Duration, now time.Time) int {
	removed := 0
	for _, f := range listFilesFlattened() {
		if f.Source != "web" && f.Source != "download" {
			continue
		}
		if _, active := fileActiveStatus(f.FilePath); active {
			continue
		}
		mt, err := time.Parse(time.RFC3339, f.ModifyTime)
		if err != nil {
			continue
		}
		if now.Sub(mt) <= maxAge {
			continue
		}
		if err := cleanupPushedFile(f.FilePath); err != nil {
			continue
		}
		log.Infof("清道夫: 清理过期残包 %s（来源 %s，最后修改 %s）", f.FilePath, f.Source, f.ModifyTime)
		removed++
	}
	return removed
}

// gcOnce 清理闲置超时的未完成上传，返回清理数量。
// 只扫 tasks/<TaskID>/ 下的任务状态，绝不动已完成的成品记录。
func gcOnce(maxIdle time.Duration, now time.Time) int {
	removed := 0
	entries, err := os.ReadDir(tasksRoot)
	if err != nil {
		return 0
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		tid := e.Name()
		taskEntries, err := os.ReadDir(taskDir(tid))
		if err != nil {
			continue
		}
		for _, te := range taskEntries {
			if te.IsDir() || !strings.HasSuffix(te.Name(), ".json") {
				continue
			}
			name := strings.TrimSuffix(te.Name(), ".json")
			st, err := readUploadState(tid, name)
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
			_ = os.Remove(taskFinalPath(tid, name))
			_ = os.Remove(taskStatePath(tid, name))
			_ = os.Remove(taskBitmapPath(tid, name))
			markFileIdle(taskFinalPath(tid, name))
			log.Infof("GC: 清理闲置上传 task=%s %s（最后活动 %s）", tid, name, st.LastActivity)
			removed++
		}
	}
	warnOrphans()
	if removed > 0 {
		invalidateFilesCache()
	}
	return removed
}

// warnOrphans 对 uploadDir 根下的既无任务状态、也无镜像记录的大文件只记 warn，不自动删除。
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
		if _, ok := findTaskIDByName(name); ok {
			continue
		}
		if _, err := readImageRecord(name); err == nil {
			continue
		}
		log.Warnf("GC: 发现无记录的镜像文件 %s（可能是 v1 遗留，未自动删除）", filepath.Join(uploadDir, name))
	}
}
