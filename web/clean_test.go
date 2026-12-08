package web

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// 16. 推送后清理分流：tasks 整目录 / downloads 整目录 / local_repo 单文件
func TestCleanupPushedFile(t *testing.T) {
	newTestRouter(t)

	// local_repo：只删单文件，目录保留
	local := localRepoPath("local-a.tar")
	_ = os.MkdirAll(localRepoDir, 0o755)
	_ = os.WriteFile(local, []byte("x"), 0o644)
	other := localRepoPath("keep.tar")
	_ = os.WriteFile(other, []byte("y"), 0o644)
	if err := cleanupPushedFile(local); err != nil {
		t.Fatalf("清理 local_repo 文件失败: %v", err)
	}
	if _, err := os.Stat(local); !os.IsNotExist(err) {
		t.Fatalf("local_repo 文件应已删除, err=%v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatalf("local_repo 其他文件不应被删除: %v", err)
	}

	// tasks：整任务目录 + 镜像记录一起清理
	tid := newTaskID()
	_ = os.MkdirAll(taskDir(tid), 0o755)
	tar := taskFinalPath(tid, "web-a.tar")
	_ = os.WriteFile(tar, []byte("z"), 0o644)
	_ = writeImageRecord(&imageRecord{Name: "web-a.tar", TaskID: tid, Status: imageStatusReady})
	if err := cleanupPushedFile(tar); err != nil {
		t.Fatalf("清理 tasks 文件失败: %v", err)
	}
	if _, err := os.Stat(taskDir(tid)); !os.IsNotExist(err) {
		t.Fatalf("tasks 任务目录应已删除, err=%v", err)
	}
	if _, err := os.Stat(imageRecordPath("web-a.tar")); !os.IsNotExist(err) {
		t.Fatalf("镜像记录应已删除, err=%v", err)
	}

	// downloads：整下载任务目录清理
	dtid := newTaskID()
	dl := downloadTaskPath(dtid, "dl-a.tar")
	_ = os.MkdirAll(filepath.Dir(dl), 0o755)
	_ = os.WriteFile(dl, []byte("w"), 0o644)
	if err := cleanupPushedFile(dl); err != nil {
		t.Fatalf("清理 downloads 文件失败: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(dl)); !os.IsNotExist(err) {
		t.Fatalf("downloads 任务目录应已删除, err=%v", err)
	}
}

// 17. 定时清道夫：过期空闲残包被清理，未过期/活跃文件保留
func TestSweepStaleFiles(t *testing.T) {
	newTestRouter(t)

	old := downloadTaskPath("old-task", "old.tar")
	_ = os.MkdirAll(filepath.Dir(old), 0o755)
	_ = os.WriteFile(old, []byte("old"), 0o644)
	past := time.Now().Add(-10 * 24 * time.Hour)
	_ = os.Chtimes(old, past, past)

	fresh := downloadTaskPath("new-task", "fresh.tar")
	_ = os.MkdirAll(filepath.Dir(fresh), 0o755)
	_ = os.WriteFile(fresh, []byte("new"), 0o644)

	activeOld := downloadTaskPath("active-task", "active.tar")
	_ = os.MkdirAll(filepath.Dir(activeOld), 0o755)
	_ = os.WriteFile(activeOld, []byte("active"), 0o644)
	_ = os.Chtimes(activeOld, past, past)
	markFileActive(activeOld, "pulling")
	defer markFileIdle(activeOld)

	removed := sweepStaleFiles(7*24*time.Hour, time.Now())
	if removed != 1 {
		t.Fatalf("应清理 1 个过期残包，实际 %d", removed)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("过期残包应已删除, err=%v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("未过期文件不应被删除: %v", err)
	}
	if _, err := os.Stat(activeOld); err != nil {
		t.Fatalf("活跃文件不应被删除: %v", err)
	}
}
