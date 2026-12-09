package web

import (
	"strings"
	"testing"
)

// v3 安全加固：skopeo 错误信息中的凭据脱敏
func TestRedactCreds(t *testing.T) {
	cases := []struct{ in, want string }{
		{"admin:secret123", "admin:***"},
		{"user:", "user:***"},
		{"nocolon", "***"},
		{"", "***"},
		{"a:b:c", "a:***"},
	}
	for _, c := range cases {
		if got := redactCreds(c.in); got != c.want {
			t.Fatalf("redactCreds(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestRedactArgs(t *testing.T) {
	args := []string{"inspect", "--tls-verify=false", "--creds", "admin:secret123", "docker://r/img"}
	got := redactArgs(args)
	want := []string{"inspect", "--tls-verify=false", "--creds", "admin:***", "docker://r/img"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("redactArgs()[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	// 原始切片不能被修改（避免影响真正的命令执行）
	if args[3] != "admin:secret123" {
		t.Fatalf("redactArgs 修改了原切片: %q", args[3])
	}
	// 无 --creds 时原样返回
	plain := []string{"list-tags", "docker://r/img"}
	for i, v := range redactArgs(plain) {
		if v != plain[i] {
			t.Fatalf("无凭据参数被改动: %v", plain)
		}
	}
}

func TestRedactStderr(t *testing.T) {
	args := []string{"copy", "--creds", "admin:secret123", "docker://r/img"}
	in := "unauthorized: authentication required (admin:secret123)"
	got := redactStderr(in, args)
	if got == in || strings.Contains(got, "secret123") {
		t.Fatalf("stderr 未脱敏: %q", got)
	}
	if !strings.Contains(got, "admin:***") {
		t.Fatalf("stderr 脱敏结果异常: %q", got)
	}
	// 无 --creds 时原样返回
	if redactStderr("boom", []string{"inspect"}) != "boom" {
		t.Fatal("无凭据时不应改动 stderr")
	}
}

// v3 安全加固：上传文件名白名单（拒绝 HTML 特殊字符与控制字符）
func TestSanitizeUploadFilenameRejectsHTML(t *testing.T) {
	bad := []string{`<img src=x onerror=1>.tar`, `a"b.tar`, "a\x01b.tar", "..", ""}
	for _, b := range bad {
		if _, err := sanitizeUploadFilename(b); err == nil {
			t.Fatalf("应拒绝文件名 %q", b)
		}
	}
	// 合法中文 / 冒号 / 常见符号不能被误伤
	good := []string{"镜像包_v1.tar", "my-image:v1.tar", "a&b'.tar", "x y.tar"}
	for _, g := range good {
		if _, err := sanitizeUploadFilename(g); err != nil {
			t.Fatalf("不应拒绝 %q: %v", g, err)
		}
	}
}

// v3 安全加固：访问日志中的敏感查询参数脱敏
func TestRedactLogPath(t *testing.T) {
	cases := []struct{ in, want string }{
		{"/api/files", "/api/files"},
		{"/api/files/download?path=a/b.tar", "/api/files/download?path=a/b.tar"},
		{"/api/files/download?path=a/b.tar&token=secret123", "/api/files/download?path=a/b.tar&token=***"},
		{"/api/pull/x/file?token=secret123", "/api/pull/x/file?token=***"},
		{"/api/files?token=abc&path=x", "/api/files?token=***&path=x"},
		{"/api/tags?registry=r&image=i&user=u&pass=secret123&tls=false", "/api/tags?registry=r&image=i&user=u&pass=***&tls=false"},
	}
	for _, c := range cases {
		if got := redactLogPath(c.in); got != c.want {
			t.Fatalf("redactLogPath(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
