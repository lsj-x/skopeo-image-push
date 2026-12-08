package web

import (
	"context"
	"testing"
)

// 18. 任务日志隔离注册表：追加/快照/取消/状态
func TestTaskLogRegistry(t *testing.T) {
	id := "t-test-1"
	taskLogAppend(id, "line1\n")
	taskLogAppend(id, "line2\n")
	if got := taskLogSnapshot(id); got != "line1\nline2" {
		t.Fatalf("快照内容不符: %q", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	taskLogSetCancel(id, cancel)
	taskLogSetStatus(id, "running")
	if !taskLogCancel(id) {
		t.Fatalf("运行中的任务应可取消")
	}
	if ctx.Err() != context.Canceled {
		t.Fatalf("context 应被取消，实际 %v", ctx.Err())
	}
	if got := taskLogStatusOf(id); got != "canceled" {
		t.Fatalf("取消后状态应为 canceled，实际 %s", got)
	}
	if taskLogCancel(id) {
		t.Fatalf("已取消的任务不应再次取消")
	}
}
