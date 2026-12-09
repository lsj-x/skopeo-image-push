package web

import (
	"strings"
	"testing"
)

// v3 修复：taskID/parallel 从命令尾部解析，空字段折叠导致错位时仍能定位到正确任务。
func TestParseTaskIDAndParallel(t *testing.T) {
	cases := []struct {
		name     string
		parts    []string
		wantID   string
		wantPara int
	}{
		{
			name:     "完整 12 字段",
			parts:    []string{"image-push", "a.tar", "reg", "ns", "img", "v1", "admin", "pass", "true", "false", "abc123def456", "8"},
			wantID:   "abc123def456",
			wantPara: 8,
		},
		{
			name:     "密码为空（11 字段）",
			parts:    []string{"image-push", "a.tar", "reg", "ns", "img", "v1", "admin", "true", "false", "t1a25878969edd0ce58a", "4"},
			wantID:   "t1a25878969edd0ce58a",
			wantPara: 4,
		},
		{
			name:     "前缀为空（11 字段）",
			parts:    []string{"image-push", "a.tar", "reg", "img", "v1", "admin", "pass", "true", "false", "abc123def456", "2"},
			wantID:   "abc123def456",
			wantPara: 2,
		},
		{
			name:     "密码+前缀为空（10 字段）",
			parts:    []string{"image-push", "a.tar", "reg", "img", "v1", "admin", "true", "false", "abc123def456", "16"},
			wantID:   "abc123def456",
			wantPara: 16,
		},
		{
			name:     "旧格式带 deleteAfter",
			parts:    []string{"image-push", "a.tar", "reg", "ns", "img", "v1", "admin", "pass", "true", "false"},
			wantID:   "",
			wantPara: 4,
		},
		{
			name:     "旧格式不带 deleteAfter",
			parts:    []string{"image-push", "a.tar", "reg", "ns", "img", "v1", "admin", "pass", "true"},
			wantID:   "",
			wantPara: 4,
		},
		{
			name:     "并发数非法",
			parts:    []string{"image-push", "a.tar", "reg", "ns", "img", "v1", "admin", "pass", "true", "false", "abc123def456", "3"},
			wantID:   "",
			wantPara: 4,
		},
		{
			name:     "taskID 太短（不像任务 ID）",
			parts:    []string{"image-push", "a.tar", "reg", "ns", "img", "v1", "admin", "pass", "true", "false", "4", "4"},
			wantID:   "",
			wantPara: 4,
		},
	}

	for _, c := range cases {
		gotID, gotPara := parseTaskIDAndParallel(c.parts)
		if gotID != c.wantID || gotPara != c.wantPara {
			t.Fatalf("%s: got (%q,%d), want (%q,%d)", c.name, gotID, gotPara, c.wantID, c.wantPara)
		}
	}
}

// 26. 归档传输格式解析：新格式带 <transport> 字段，默认 docker-archive；旧格式不受影响。
func TestParseArchiveTransport(t *testing.T) {
	cases := []struct {
		name  string
		parts []string
		want  string
	}{
		{
			name:  "新格式 oci-archive",
			parts: []string{"image-push", "a.tar", "reg", "ns", "img", "v1", "admin", "pass", "true", "false", "oci-archive", "abc123def456", "4"},
			want:  "oci-archive",
		},
		{
			name:  "新格式 docker-archive",
			parts: []string{"image-push", "a.tar", "reg", "ns", "img", "v1", "admin", "pass", "true", "false", "docker-archive", "abc123def456", "4"},
			want:  "docker-archive",
		},
		{
			name:  "旧格式（taskID 在第 10 位，无 transport）",
			parts: []string{"image-push", "a.tar", "reg", "ns", "img", "v1", "admin", "pass", "true", "false", "abc123def456", "4"},
			want:  "docker-archive",
		},
	}
	for _, c := range cases {
		if got := parseArchiveTransport(c.parts); got != c.want {
			t.Fatalf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

// 不需要认证时前端用 - 占位，后端解析时还原为空，避免空字段被 strings.Fields 折叠。
func TestCredValuePlaceholder(t *testing.T) {
	if got := credValue(emptyCredPlaceholder); got != "" {
		t.Fatalf("占位符应还原为空，实际 %q", got)
	}
	if got := credValue("admin"); got != "admin" {
		t.Fatalf("正常账号不应被改写，实际 %q", got)
	}
}

// 空账号/密码用占位符时，日志脱敏不应把 - 变成 ***。
func TestRedactCommandEmptyCred(t *testing.T) {
	cmd := "image-push a.tar reg ns img v1 - - true false abc123def456 4"
	got := redactCommand(cmd)
	if strings.Contains(got, "***") {
		t.Fatalf("空密码占位符不应被脱敏成 ***，实际 %q", got)
	}
	cmd = "image-push a.tar reg ns img v1 admin pass true false abc123def456 4"
	got = redactCommand(cmd)
	if !strings.Contains(got, "***") || strings.Contains(got, "pass") {
		t.Fatalf("真实密码应脱敏，实际 %q", got)
	}
}
