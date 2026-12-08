package web

import (
	"context"
	"strings"
	"sync"

	"github.com/olahol/melody"
)

// taskLogMaxBytes 单个任务保留的日志上限（超出只留尾部，避免内存膨胀）。
const taskLogMaxBytes = 512 * 1024

// taskLog 单个任务的独立日志与取消句柄（v3 需求 6）。
type taskLog struct {
	mu     sync.Mutex
	buf    []byte
	subs   map[*melody.Session]struct{}
	cancel context.CancelFunc
	status string
}

// taskLogHub 任务日志注册表：TaskID -> taskLog。
type taskLogHub struct {
	mu    sync.Mutex
	tasks map[string]*taskLog
}

var taskLogs = &taskLogHub{tasks: make(map[string]*taskLog)}

func (h *taskLogHub) get(id string) *taskLog {
	h.mu.Lock()
	defer h.mu.Unlock()
	t, ok := h.tasks[id]
	if !ok {
		t = &taskLog{subs: make(map[*melody.Session]struct{}), status: "running"}
		h.tasks[id] = t
	}
	return t
}

// taskLogAppend 把一段日志写入指定任务：缓存尾部并推送给订阅了该 TaskID 的 WS 连接。
func taskLogAppend(id, text string) {
	if id == "" || text == "" {
		return
	}
	t := taskLogs.get(id)
	t.mu.Lock()
	t.buf = append(t.buf, []byte(text)...)
	if len(t.buf) > taskLogMaxBytes {
		t.buf = t.buf[len(t.buf)-taskLogMaxBytes:]
	}
	subs := make([]*melody.Session, 0, len(t.subs))
	for s := range t.subs {
		subs = append(subs, s)
	}
	t.mu.Unlock()

	for _, s := range subs {
		_ = s.Write([]byte(text))
	}
}

// taskLogSubscribe 订阅任务日志，返回当前缓存快照（连上后先回放）。
func taskLogSubscribe(id string, s *melody.Session) []byte {
	t := taskLogs.get(id)
	t.mu.Lock()
	defer t.mu.Unlock()
	t.subs[s] = struct{}{}
	return append([]byte(nil), t.buf...)
}

// taskLogUnsubscribeAll 连接断开时解除该 session 的所有订阅。
func taskLogUnsubscribeAll(s *melody.Session) {
	taskLogs.mu.Lock()
	all := make([]*taskLog, 0, len(taskLogs.tasks))
	for _, t := range taskLogs.tasks {
		all = append(all, t)
	}
	taskLogs.mu.Unlock()
	for _, t := range all {
		t.mu.Lock()
		delete(t.subs, s)
		t.mu.Unlock()
	}
}

// taskLogSetCancel 绑定任务的取消句柄。
func taskLogSetCancel(id string, cancel context.CancelFunc) {
	if id == "" {
		return
	}
	t := taskLogs.get(id)
	t.mu.Lock()
	t.cancel = cancel
	t.mu.Unlock()
}

// taskLogSetStatus 记录任务状态（running/done/failed/canceled）。
func taskLogSetStatus(id, status string) {
	if id == "" {
		return
	}
	t := taskLogs.get(id)
	t.mu.Lock()
	t.status = status
	t.mu.Unlock()
}

// taskLogCancel 精准取消指定 TaskID 的任务；返回是否确实取消了一个运行中的任务。
func taskLogCancel(id string) bool {
	if id == "" {
		return false
	}
	t := taskLogs.get(id)
	t.mu.Lock()
	cancel := t.cancel
	running := t.status == "running"
	t.mu.Unlock()
	if cancel == nil || !running {
		return false
	}
	cancel()
	taskLogAppend(id, "\n[已终止] 任务 "+id+" 已被手动取消\n")
	taskLogSetStatus(id, "canceled")
	return true
}

// taskLogStatusOf 返回任务当前状态（空表示无此任务）。
func taskLogStatusOf(id string) string {
	if id == "" {
		return ""
	}
	t := taskLogs.get(id)
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.status
}

// taskLogSnapshot 返回任务日志快照（供测试/排查）。
func taskLogSnapshot(id string) string {
	t := taskLogs.get(id)
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.buf))
}
