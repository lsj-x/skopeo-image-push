package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRedactedCommandRedactsCopyCredentials(t *testing.T) {
	command := redactedCommand([]string{"copy", "--src-creds", "source:source-password", "--dest-creds", "target:target-password"})
	if !strings.Contains(command, "source:***") || !strings.Contains(command, "target:***") {
		t.Fatalf("credentials were not redacted: %q", command)
	}
	if strings.Contains(command, "source-password") || strings.Contains(command, "target-password") {
		t.Fatalf("command contains a password: %q", command)
	}
}

func TestBuildAPICopyArgsUsesUnifiedFlagsAndTmpdir(t *testing.T) {
	oldTmpDir := skopeoTmpDir
	skopeoTmpDir = t.TempDir()
	t.Cleanup(func() { skopeoTmpDir = oldTmpDir })
	supports := func(string) bool { return true }

	for _, tls := range []string{"false", "true"} {
		args := buildAPICopyArgs(apiCopyRequest{
			SrcRegistry: "source.example", SrcImage: "team/app", SrcTag: "v1",
			DstRegistry: "target.example", DstImage: "team/app", DstTag: "v1",
			TLS: tls,
		}, supports)
		for _, want := range []string{"--all", "--src-tls-verify=" + tls, "--dest-tls-verify=" + tls, "--retry-times", "--image-parallel-copies", "4", "--tmpdir", skopeoTmpDir} {
			if !containsArg(args, want) {
				t.Errorf("TLS %s: args %q do not contain %q", tls, args, want)
			}
		}
	}
}

func TestStderrSummaryRedactsAndTruncates(t *testing.T) {
	args := []string{"copy", "--src-creds", "source:secret"}
	stderr := strings.Repeat("x", 3000) + " secret tail"
	summary := stderrSummary(stderr, args)
	if len(summary) > 2*1024 {
		t.Fatalf("summary is %d bytes, want at most %d", len(summary), 2*1024)
	}
	if strings.Contains(summary, "secret") || !strings.Contains(summary, "tail") {
		t.Fatalf("summary should redact credentials and retain the tail: %q", summary[len(summary)-32:])
	}
}

func containsArg(args []string, want string) bool {
	for _, arg := range args {
		if arg == want {
			return true
		}
	}
	return false
}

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

// 删除镜像时留空 tag 应规范化为 latest，与前端“留空=最新”一致。
func TestResolveDeleteTag(t *testing.T) {
	cases := map[string]string{
		"":       "latest",
		"   ":    "latest",
		"latest": "latest",
		"v1.2.3": "v1.2.3",
		" v1 ":   "v1",
	}
	for in, want := range cases {
		if got := resolveDeleteTag(in); got != want {
			t.Fatalf("resolveDeleteTag(%q) = %q, want %q", in, got, want)
		}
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
