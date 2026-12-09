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

// 19. 导出文件名推导（v3.1：镜像名 + tag，如 nginx:v1 → nginx_v1）
func TestDefaultSaveName(t *testing.T) {
	cases := map[string]string{
		"127.0.0.1:5000/library/nginx:latest":    "nginx_latest",
		"docker://registry.example.com/a/b/c:v1": "c_v1",
		"harbor.local/team/app":                  "app",
		"nginx@sha256:abc":                       "nginx",
		"harbor.com:8443/nginx:v1":               "nginx_v1",
		"registry.example.com/team/app:v1.2-rc1": "app_v1.2-rc1",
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

// 22. 归档内镜像引用推导：默认使用源镜像名:tag，无 tag 补 latest，digest 丢弃
func TestDefaultArchiveRef(t *testing.T) {
	cases := map[string]string{
		"127.0.0.1:5000/test/dbg:ok2":                    "127.0.0.1:5000/test/dbg:ok2",
		"docker://registry.example.com/a/b:v1":           "registry.example.com/a/b:v1",
		"harbor.local/team/app":                          "harbor.local/team/app:latest",
		"nginx":                                          "nginx:latest",
		"nginx@sha256:abc":                               "nginx:latest",
		"harbor.com:8443/nginx":                          "harbor.com:8443/nginx:latest",
		"harbor.com:8443/nginx:v1":                       "harbor.com:8443/nginx:v1",
		"gh.gh-proxy.cn/lsj171/skopeo-image-push:latest": "gh.gh-proxy.cn/lsj171/skopeo-image-push:latest",
	}
	for in, want := range cases {
		if got := defaultArchiveRef(in); got != want {
			t.Fatalf("defaultArchiveRef(%q)=%q，期望 %q", in, got, want)
		}
	}
}

// 23. 用户填写的归档镜像引用校验
func TestValidateArchiveRef(t *testing.T) {
	for _, ok := range []string{"", "nginx:v1", "127.0.0.1:5000/test/dbg:ok2", "gh.gh-proxy.cn/lsj171/x:latest"} {
		if err := validateArchiveRef(ok); err != nil {
			t.Fatalf("validateArchiveRef(%q) 应通过，实际 %v", ok, err)
		}
	}
	for _, bad := range []string{" nginx:v1", "nginx:v1 ", "nginx\n:v1", ":nginx", "nginx:"} {
		if err := validateArchiveRef(bad); err == nil {
			t.Fatalf("validateArchiveRef(%q) 应失败", bad)
		}
	}
}

// 24. 导出文件名含冒号会被 docker-archive 误解析 → 400
func TestApiPullRejectsColonFileName(t *testing.T) {
	r := newTestRouter(t)
	req := httptest.NewRequest(http.MethodPost, "/api/pull", strings.NewReader(`{"source":"127.0.0.1:5000/a/b:1","saveFileName":"a:b"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("含冒号文件名应 400，实际 %d %s", w.Code, w.Body.String())
	}
}

// 25. 非法归档引用 → 400
func TestApiPullRejectsBadArchiveRef(t *testing.T) {
	r := newTestRouter(t)
	req := httptest.NewRequest(http.MethodPost, "/api/pull", strings.NewReader(`{"source":"127.0.0.1:5000/a/b:1","archiveRef":"bad ref"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("非法归档引用应 400，实际 %d %s", w.Code, w.Body.String())
	}
}

// 26. 归档传输格式非法 → 400；docker-archive/oci-archive 均放行
func TestApiPullRejectsBadArchiveTransport(t *testing.T) {
	for _, bad := range []string{"s3", "ftp://x"} {
		r := newTestRouter(t)
		req := httptest.NewRequest(http.MethodPost, "/api/pull", strings.NewReader(`{"source":"127.0.0.1:5000/a/b:1","archiveTransport":"`+bad+`"}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("归档传输格式 %q 应 400，实际 %d %s", bad, w.Code, w.Body.String())
		}
	}
}

func TestApiPullAcceptsOciArchiveTransport(t *testing.T) {
	r := newTestRouter(t)
	req := httptest.NewRequest(http.MethodPost, "/api/pull", strings.NewReader(`{"source":"127.0.0.1:5000/a/b:1","archiveTransport":"oci-archive"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("oci-archive 传输应放行（200），实际 %d %s", w.Code, w.Body.String())
	}
}

// 21. 非法 TaskID → 400（v3.1：路径穿越防御）
func TestPullFileInvalidTaskID(t *testing.T) {
	r := newTestRouter(t)
	for _, bad := range []string{"abc", "TASK12345678", "task-..-..-x"} {
		req := httptest.NewRequest(http.MethodGet, "/api/pull/"+bad+"/file", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("非法 TaskID %q 应 400，实际 %d %s", bad, w.Code, w.Body.String())
		}
	}
}
