package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// v3.1：VISIBLE_PAGES 解析（白名单，留空=全部显示，未知 key 忽略）
func TestParseVisiblePages(t *testing.T) {
	m := parseVisiblePages("")
	for _, k := range pageKeys {
		if !m[k] {
			t.Fatalf("空 VISIBLE_PAGES 应全部显示，%s 被隐藏", k)
		}
	}

	m = parseVisiblePages("upload, records")
	if !m["upload"] || !m["records"] {
		t.Fatal("列出的功能应显示")
	}
	if m["manage"] || m["pull"] || m["help"] {
		t.Fatal("未列出的功能应隐藏")
	}

	m = parseVisiblePages("upload,foo")
	if m["foo"] {
		t.Fatal("未知 key 应忽略")
	}
	if !m["upload"] {
		t.Fatal("列出的功能应显示")
	}
}

// v3.1：GET /api/pages 返回功能可见性映射
func TestApiPages(t *testing.T) {
	r := newTestRouter(t)
	req := httptest.NewRequest(http.MethodGet, "/api/pages", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/pages 应 200，实际 %d", w.Code)
	}
	var d struct {
		OK    bool            `json:"ok"`
		Pages map[string]bool `json:"pages"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &d); err != nil {
		t.Fatalf("解析 /api/pages 失败: %v", err)
	}
	if !d.OK || len(d.Pages) != len(pageKeys) {
		t.Fatalf("响应内容错误: %+v", d)
	}
}
