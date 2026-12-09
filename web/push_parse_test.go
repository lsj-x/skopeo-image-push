package web

import "testing"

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
