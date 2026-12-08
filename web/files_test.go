package web

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// v3.1：GET /api/files/download 文件下载
func TestApiFileDownload(t *testing.T) {
	r := newTestRouter(t)

	// local_repo 下放一个文件
	if err := os.MkdirAll(localRepoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	content := []byte("download me")
	p := localRepoPath("dl-test.tar")
	if err := os.WriteFile(p, content, 0o644); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(p)

	// 正常下载 → 200 + 内容 + Content-Disposition
	req := httptest.NewRequest(http.MethodGet, "/api/files/download?path="+p, nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("下载应 200，实际 %d %s", w.Code, w.Body.String())
	}
	if got := w.Body.String(); got != string(content) {
		t.Fatalf("下载内容错误: %q", got)
	}
	if cd := w.Header().Get("Content-Disposition"); cd == "" {
		t.Fatal("缺少 Content-Disposition")
	}

	// 越界路径 → 400
	req = httptest.NewRequest(http.MethodGet, "/api/files/download?path=/etc/passwd", nil)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("越界路径应 400，实际 %d", w.Code)
	}

	// 路径穿越 → 400
	req = httptest.NewRequest(http.MethodGet, "/api/files/download?path="+filepath.Join(localRepoDir, "..", "..", "passwd"), nil)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("路径穿越应 400，实际 %d", w.Code)
	}

	// 不存在的文件 → 404
	req = httptest.NewRequest(http.MethodGet, "/api/files/download?path="+localRepoPath("nope.tar"), nil)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("不存在文件应 404，实际 %d", w.Code)
	}

	// 缺 path 参数 → 400
	req = httptest.NewRequest(http.MethodGet, "/api/files/download", nil)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("缺 path 应 400，实际 %d", w.Code)
	}
}
