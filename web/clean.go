package web

import (
	"os"
	"path/filepath"
	"strings"
)

// cleanupPushedFile 推送成功后按存储轨清理源文件（v3 需求 5 清理分流）：
//   - tasks/<TaskID>/<name>：整任务目录 RemoveAll，并删除镜像记录
//   - downloads/<TaskID>/<name>：整下载任务目录 RemoveAll
//   - local_repo/<name>：仅删除该文件（服务器公共区可能还有别的文件）
func cleanupPushedFile(p string) error {
	abs := activeKey(p)
	markFileIdle(abs)
	defer invalidateFilesCache()

	if rel, err := filepath.Rel(activeKey(tasksRoot), abs); err == nil && !strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel) {
		parts := strings.Split(filepath.ToSlash(rel), "/")
		if len(parts) == 2 {
			tid, name := parts[0], parts[1]
			_ = os.RemoveAll(taskDir(tid))
			_ = os.Remove(imageRecordPath(name))
			return nil
		}
	}

	if rel, err := filepath.Rel(activeKey(downloadDir), abs); err == nil && !strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel) {
		return os.RemoveAll(filepath.Dir(abs))
	}

	return os.Remove(abs)
}
