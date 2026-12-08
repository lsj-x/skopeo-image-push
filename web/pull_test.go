package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 19. 导出文件名推导
func TestDefaultSaveName(t *testing.T) {
	cases := map[string]string{
		"127.0.0.1:5000/library/nginx:latest": "nginx",
		"docker://registry.example.com/a/b/c:v1":  "c",
		"harbor.local/team/app":                   "app",
		"nginx@sha256:abc":                        "nginx",
	}
	for in, want := range cases {
		if got := defaultSaveName(in); got != want {
			t.Fatalf("defaultSaveName(%q)=%q，期望 %q", in, got, want)
		}
	}
}

// 20. POST /api/pull 入队与文件不存在时的 404；下载并发超限 429
func TestApiPullAndFile(t *testing.T) {
	r := newTestRouter(t)

	// 非法源地址 → 400
	req := httptest.NewRequest(http.MethodPost, "/api/pull", strings.NewReader(`{"source":""}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("空源地址应 400，实际 %d", w.Code)
	}

	// 正常入队 → 200 + taskId + saveFileName
	req = httptest.NewRequest(http.MethodPost, "/api/pull", strings.NewReader(`{"source":"127.0.0.1:5000/library/nginx:latest","saveFileName":"nginx"}`))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("创建导出任务应 200，实际 %d %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	taskID, _ := resp["taskId"].(string)
	if taskID == "" {
		t.Fatalf("应返回 taskId: %v", resp)
	}
	if resp["saveFileName"] != "nginx.tar" {
		t.Fatalf("导出文件名应补 .tar，实际 %v", resp["saveFileName"])
	}

	// 尚未产出文件 → 下载 404
	req = httptest.NewRequest(http.MethodGet, "/api/pull/"+taskID+"/file", nil)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("文件不存在应 404，实际 %d", w.Code)
	}

	// 直接造一个已导出文件 → 正常 200 且带 Content-Disposition
	p := downloadTaskPath(taskID, "nginx.tar")
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	_ = os.WriteFile(p, []byte("fake-tar-bytes"), 0o644)
	req = httptest.NewRequest(http.MethodGet, "/api/pull/"+taskID+"/file", nil)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("下载应 200，实际 %d %s", w.Code, w.Body.String())
	}
	if cd := w.Header().Get("Content-Disposition"); !strings.Contains(cd, "nginx.tar") {
		t.Fatalf("Content-Disposition 应含文件名，实际 %q", cd)
	}

	// 下载并发超限 → 429
	old := downloadSlots
	downloadSlots = make(chan struct{}, 1)
	defer func() { downloadSlots = old }()
	downloadSlots <- struct{}{}
	req = httptest.NewRequest(http.MethodGet, "/api/pull/"+taskID+"/file", nil)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("下载并发超限应 429，实际 %d", w.Code)
	}
}
