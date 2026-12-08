package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

const testChunkSize = 1024

func TestMain(m *testing.M) {
	gin.SetMode(gin.TestMode)
	os.Exit(m.Run())
}

func newTestRouter(t *testing.T) *gin.Engine {
	t.Helper()
	uploadDir = t.TempDir()
	tasksRoot = filepath.Join(uploadDir, "tasks")
	localRepoDir = filepath.Join(uploadDir, "local_repo")
	downloadDir = filepath.Join(t.TempDir(), "downloads")
	uploadChunkSize = testChunkSize
	uploadGCHours = 24
	_ = os.MkdirAll(tasksRoot, 0o755)
	_ = os.MkdirAll(localRepoDir, 0o755)
	invalidateFilesCache()

	r := gin.New()
	registerUploadRoutes(r.Group(""))
	r.GET("/api/files", apiFilesHandler)
	r.DELETE("/api/files", apiDeleteFilesHandler)
	r.GET("/api/files/download", apiFileDownloadHandler)
	r.GET("/api/status", apiStatusHandler)
	r.GET("/api/pages", apiPagesHandler)
	r.POST("/api/pull", apiPullHandler)
	r.GET("/api/pull/:taskId/file", apiPullFileHandler)
	r.GET("/api/pull/:taskId/log", apiPullLogHandler)
	return r
}

func hashHex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func doInit(t *testing.T, r http.Handler, name string, size int64, sha string, overwrite bool) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"filename":  name,
		"size":      size,
		"sha256":    sha,
		"overwrite": overwrite,
	})
	req := httptest.NewRequest(http.MethodPost, "/upload/init", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func doChunk(t *testing.T, r http.Handler, name string, index int, data []byte, sha string) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("filename", name)
	_ = mw.WriteField("index", strconv.Itoa(index))
	_ = mw.WriteField("sha256", sha)
	fw, err := mw.CreateFormFile("file", name+".part")
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	if _, err := fw.Write(data); err != nil {
		t.Fatalf("write form file: %v", err)
	}
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/upload/chunk", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func chunkOf(content []byte, index int) []byte {
	start := index * testChunkSize
	end := start + testChunkSize
	if start > len(content) {
		start = len(content)
	}
	if end > len(content) {
		end = len(content)
	}
	return content[start:end]
}

func doComplete(t *testing.T, r http.Handler, name string) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"filename": name})
	req := httptest.NewRequest(http.MethodPost, "/upload/complete", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func doResume(t *testing.T, r http.Handler, name string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/upload/resume?filename="+name, nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func doCancel(t *testing.T, r http.Handler, name string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodDelete, "/upload/cancel?filename="+name, nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func waitRecord(t *testing.T, name string, timeout time.Duration) *imageRecord {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		rec, err := readImageRecord(name)
		if err == nil && rec.Status != imageStatusCompleting {
			return rec
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("等待镜像记录 %s 变为终态超时", name)
	return nil
}

// mustInit 完成一次上传初始化，返回所属 TaskID。
func mustInit(t *testing.T, r http.Handler, name string, size int64) string {
	t.Helper()
	w := doInit(t, r, name, size, "", false)
	if w.Code != http.StatusOK {
		t.Fatalf("init %s 失败: %d %s", name, w.Code, w.Body.String())
	}
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	tid, _ := body["taskId"].(string)
	if tid == "" {
		t.Fatalf("init %s 应返回 taskId, body=%v", name, body)
	}
	return tid
}

func mustChunk(t *testing.T, r http.Handler, name string, index int, data []byte) {
	t.Helper()
	w := doChunk(t, r, name, index, data, hashHex(data))
	if w.Code != http.StatusOK {
		t.Fatalf("chunk %s[%d] 失败: %d %s", name, index, w.Code, w.Body.String())
	}
}

// taskOf 按逻辑文件名解析所属 TaskID（用于状态/文件路径断言）。
func taskOf(t *testing.T, name string) string {
	t.Helper()
	tid, ok := findTaskIDByName(name)
	if !ok {
		t.Fatalf("未找到任务 %s", name)
	}
	return tid
}

// 1. 乱序传 3 片 → 文件内容/位图/missing 正确
func TestUploadOutOfOrder(t *testing.T) {
	r := newTestRouter(t)
	content := bytes.Repeat([]byte("abcdefgh"), 300) // 2400 字节 → 3 片（1024/1024/352）
	name := "out-of-order.tar"
	tid := mustInit(t, r, name, int64(len(content)))

	// 乱序：2 → 0 → 1
	mustChunk(t, r, name, 2, chunkOf(content, 2))
	mustChunk(t, r, name, 0, chunkOf(content, 0))

	code, res := doResume(t, r, name)
	if code != http.StatusOK {
		t.Fatalf("resume 失败: %d", code)
	}
	missing, _ := res["missing"].([]any)
	if len(missing) != 1 || int(missing[0].(float64)) != 1 {
		t.Fatalf("resume missing 应为 [1]，实际 %v", res["missing"])
	}
	if int(res["chunkSize"].(float64)) != testChunkSize {
		t.Fatalf("resume chunkSize 错误: %v", res["chunkSize"])
	}

	mustChunk(t, r, name, 1, chunkOf(content, 1))

	code, res = doResume(t, r, name)
	if code != http.StatusOK {
		t.Fatalf("resume 失败: %d", code)
	}
	if missing, _ := res["missing"].([]any); len(missing) != 0 {
		t.Fatalf("分片传齐后 missing 应为空，实际 %v", res["missing"])
	}

	if w := doComplete(t, r, name); w.Code != http.StatusOK {
		t.Fatalf("complete 失败: %d %s", w.Code, w.Body.String())
	}
	rec := waitRecord(t, name, 5*time.Second)
	if rec.Status != imageStatusReady {
		t.Fatalf("记录状态应为 ready，实际 %s", rec.Status)
	}
	if rec.Sha256 != hashHex(content) {
		t.Fatalf("sha256 不符: %s != %s", rec.Sha256, hashHex(content))
	}

	got, err := os.ReadFile(taskFinalPath(tid, name))
	if err != nil {
		t.Fatalf("读取最终文件失败: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("最终文件内容与原始数据不一致（len %d vs %d）", len(got), len(content))
	}
	if _, err := os.Stat(taskStatePath(tid, name)); !os.IsNotExist(err) {
		t.Fatalf("校验完成后任务状态应被清理")
	}
}

// 2. 分片 hash 不符 → 400 且不标记；重传成功
func TestChunkHashMismatch(t *testing.T) {
	r := newTestRouter(t)
	content := []byte("hello world, this is a chunk")
	name := "hash.tar"
	mustInit(t, r, name, int64(len(content)))

	data := content
	w := doChunk(t, r, name, 0, data, hashHex([]byte("wrong")))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("hash 不符应 400，实际 %d", w.Code)
	}
	code, res := doResume(t, r, name)
	if code != http.StatusOK {
		t.Fatalf("resume 失败: %d", code)
	}
	if missing, _ := res["missing"].([]any); len(missing) != 1 || int(missing[0].(float64)) != 0 {
		t.Fatalf("hash 不符不应标记已写，missing=%v", res["missing"])
	}

	mustChunk(t, r, name, 0, data)
	if w := doComplete(t, r, name); w.Code != http.StatusOK {
		t.Fatalf("重传后 complete 失败: %d %s", w.Code, w.Body.String())
	}
	rec := waitRecord(t, name, 5*time.Second)
	if rec.Status != imageStatusReady {
		t.Fatalf("状态应为 ready，实际 %s", rec.Status)
	}
}

// 3. 分片字节数不符（多/少）→ 400
func TestChunkSizeMismatch(t *testing.T) {
	r := newTestRouter(t)
	content := bytes.Repeat([]byte("x"), 1500) // 2 片：1024 + 476
	name := "size.tar"
	mustInit(t, r, name, int64(len(content)))

	// 少传
	if w := doChunk(t, r, name, 0, content[:500], hashHex(content[:500])); w.Code != http.StatusBadRequest {
		t.Fatalf("少传应 400，实际 %d", w.Code)
	}
	// 多传
	big := bytes.Repeat([]byte("y"), testChunkSize+10)
	if w := doChunk(t, r, name, 0, big, hashHex(big)); w.Code != http.StatusBadRequest {
		t.Fatalf("多传应 400，实际 %d", w.Code)
	}
	// 正常仍可传
	mustChunk(t, r, name, 0, chunkOf(content, 0))
}

// 4. complete 不齐 → 400 带 missing；齐后 → completing→ready
func TestCompleteMissingChunks(t *testing.T) {
	r := newTestRouter(t)
	content := bytes.Repeat([]byte("z"), 2500)
	name := "missing.tar"
	mustInit(t, r, name, int64(len(content)))
	mustChunk(t, r, name, 0, chunkOf(content, 0))

	w := doComplete(t, r, name)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("分片不齐应 400，实际 %d %s", w.Code, w.Body.String())
	}
	var body struct {
		Missing []int `json:"missing"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if len(body.Missing) != 2 || body.Missing[0] != 1 || body.Missing[1] != 2 {
		t.Fatalf("missing 应为 [1 2]，实际 %v", body.Missing)
	}

	mustChunk(t, r, name, 1, chunkOf(content, 1))
	mustChunk(t, r, name, 2, chunkOf(content, 2))
	if w := doComplete(t, r, name); w.Code != http.StatusOK {
		t.Fatalf("complete 失败: %d %s", w.Code, w.Body.String())
	}
	rec := waitRecord(t, name, 5*time.Second)
	if rec.Status != imageStatusReady || rec.Sha256 != hashHex(content) {
		t.Fatalf("最终记录错误: %+v", rec)
	}
}

// 5. 双 complete → 409；chunk 到已 cancel 的上传 → 404
func TestDoubleCompleteAndCancel(t *testing.T) {
	r := newTestRouter(t)
	content := []byte("double complete")
	name := "double.tar"
	mustInit(t, r, name, int64(len(content)))
	mustChunk(t, r, name, 0, content)

	if w := doComplete(t, r, name); w.Code != http.StatusOK {
		t.Fatalf("首次 complete 应 200，实际 %d", w.Code)
	}
	if w := doComplete(t, r, name); w.Code != http.StatusConflict {
		t.Fatalf("重复 complete 应 409，实际 %d %s", w.Code, w.Body.String())
	}
	waitRecord(t, name, 5*time.Second)

	// cancel 后 chunk → 404
	name2 := "cancel.tar"
	tid2 := mustInit(t, r, name2, 10)
	if w := doCancel(t, r, name2); w.Code != http.StatusOK {
		t.Fatalf("cancel 应 200，实际 %d", w.Code)
	}
	if w := doChunk(t, r, name2, 0, make([]byte, 10), hashHex(make([]byte, 10))); w.Code != http.StatusNotFound {
		t.Fatalf("cancel 后 chunk 应 404，实际 %d", w.Code)
	}
	if _, err := os.Stat(taskFinalPath(tid2, name2)); !os.IsNotExist(err) {
		t.Fatalf("cancel 后预分配文件应被删除")
	}
}

// 6. init 冲突：成品 exists / 上传中 in_progress / overwrite 清旧建新
func TestInitConflict(t *testing.T) {
	r := newTestRouter(t)

	// 上传中
	name := "conflict.tar"
	mustInit(t, r, name, 10)
	if w := doInit(t, r, name, 10, "", false); w.Code != http.StatusConflict {
		t.Fatalf("上传中再 init 应 409，实际 %d", w.Code)
	}
	var body map[string]any
	_ = json.Unmarshal(doInit(t, r, name, 10, "", false).Body.Bytes(), &body)
	if body["conflict"] != "in_progress" {
		t.Fatalf("conflict 应为 in_progress，实际 %v", body["conflict"])
	}

	// 成品
	content := []byte("finished")
	name2 := "done.tar"
	mustInit(t, r, name2, int64(len(content)))
	mustChunk(t, r, name2, 0, content)
	if w := doComplete(t, r, name2); w.Code != http.StatusOK {
		t.Fatalf("complete 失败: %d", w.Code)
	}
	waitRecord(t, name2, 5*time.Second)
	_ = json.Unmarshal(doInit(t, r, name2, int64(len(content)), "", false).Body.Bytes(), &body)
	if body["conflict"] != "exists" {
		t.Fatalf("成品再 init conflict 应为 exists，实际 %v", body["conflict"])
	}

	// overwrite 清旧建新
	if w := doInit(t, r, name2, 99, "", true); w.Code != http.StatusOK {
		t.Fatalf("overwrite init 应 200，实际 %d %s", w.Code, w.Body.String())
	}
	if _, err := os.Stat(imageRecordPath(name2)); !os.IsNotExist(err) {
		t.Fatalf("overwrite 应删除旧镜像记录")
	}
	st, err := readUploadState(taskOf(t, name2), name2)
	if err != nil || st.Size != 99 {
		t.Fatalf("overwrite 后状态应为新上传，err=%v", err)
	}
}

// 7. 客户端整文件 sha256 不符 → status failed，文件保留
func TestClientShaMismatch(t *testing.T) {
	r := newTestRouter(t)
	content := []byte("real content")
	name := "badsha.tar"
	wrong := hashHex([]byte("something else"))
	w := doInit(t, r, name, int64(len(content)), wrong, false)
	if w.Code != http.StatusOK {
		t.Fatalf("init 失败: %d %s", w.Code, w.Body.String())
	}
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	tid, _ := body["taskId"].(string)
	if tid == "" {
		t.Fatalf("init 应返回 taskId, body=%v", body)
	}
	mustChunk(t, r, name, 0, content)
	if w := doComplete(t, r, name); w.Code != http.StatusOK {
		t.Fatalf("complete 失败: %d", w.Code)
	}
	rec := waitRecord(t, name, 5*time.Second)
	if rec.Status != imageStatusFailed {
		t.Fatalf("状态应为 failed，实际 %s", rec.Status)
	}
	if _, err := os.Stat(taskFinalPath(tid, name)); err != nil {
		t.Fatalf("校验失败时文件应保留: %v", err)
	}
}

// 8. GC：超时的未完成上传被清；未超时不动
func TestGC(t *testing.T) {
	r := newTestRouter(t)
	tidOld := mustInit(t, r, "old.tar", 10)
	tidFresh := mustInit(t, r, "fresh.tar", 10)

	// 伪造 old.tar 两小时没活动（GC 阈值 1 小时）
	old, err := readUploadState(tidOld, "old.tar")
	if err != nil {
		t.Fatalf("读取状态失败: %v", err)
	}
	old.LastActivity = time.Now().UTC().Add(-2 * time.Hour).Format(time.RFC3339)
	if err := writeJSONFile(taskStatePath(tidOld, "old.tar"), old); err != nil {
		t.Fatalf("改写状态失败: %v", err)
	}

	removed := gcOnce(time.Hour, time.Now())
	if removed != 1 {
		t.Fatalf("应清理 1 个闲置上传，实际 %d", removed)
	}
	if _, err := os.Stat(taskFinalPath(tidOld, "old.tar")); !os.IsNotExist(err) {
		t.Fatalf("旧上传文件应被清理")
	}
	if _, err := os.Stat(taskStatePath(tidOld, "old.tar")); !os.IsNotExist(err) {
		t.Fatalf("旧上传状态应被清理")
	}
	if _, err := os.Stat(taskStatePath(tidFresh, "fresh.tar")); err != nil {
		t.Fatalf("未超时上传不应被清理: %v", err)
	}
}

// 9. 并发：多个不同文件同时 init/chunk/complete 互不串扰
func TestConcurrentUploads(t *testing.T) {
	// 本测试验证多文件互不串扰，需要放开分片并发上限（默认 3 会触发 429）
	oldSlots := uploadSlots
	uploadSlots = make(chan struct{}, 128)
	defer func() { uploadSlots = oldSlots }()
	r := newTestRouter(t)
	type job struct {
		name    string
		content []byte
	}
	jobs := make([]job, 6)
	for i := range jobs {
		content := bytes.Repeat([]byte(fmt.Sprintf("%d", i)), 3000+i*100)
		jobs[i] = job{name: fmt.Sprintf("concurrent-%d.tar", i), content: content}
	}

	errs := make(chan error, len(jobs)*4)
	for _, j := range jobs {
		j := j
		go func() {
			w := doInit(t, r, j.name, int64(len(j.content)), "", false)
			if w.Code != http.StatusOK {
				errs <- fmt.Errorf("init %s: %d", j.name, w.Code)
				return
			}
			for idx := 0; idx*testChunkSize < len(j.content); idx++ {
				w := doChunk(t, r, j.name, idx, chunkOf(j.content, idx), hashHex(chunkOf(j.content, idx)))
				if w.Code != http.StatusOK {
					errs <- fmt.Errorf("chunk %s[%d]: %d %s", j.name, idx, w.Code, w.Body.String())
					return
				}
			}
			if w := doComplete(t, r, j.name); w.Code != http.StatusOK {
				errs <- fmt.Errorf("complete %s: %d", j.name, w.Code)
				return
			}
			rec := waitRecordNoFatal(j.name, 5*time.Second)
			if rec == nil {
				errs <- fmt.Errorf("等待 %s 超时", j.name)
				return
			}
			if rec.Status != imageStatusReady || rec.Sha256 != hashHex(j.content) {
				errs <- fmt.Errorf("记录错误 %s: %+v", j.name, rec)
				return
			}
			errs <- nil
		}()
	}

	deadline := time.After(20 * time.Second)
	for i := 0; i < len(jobs); i++ {
		select {
		case err := <-errs:
			if err != nil {
				t.Fatal(err)
			}
		case <-deadline:
			t.Fatal("并发上传超时")
		}
	}
}

func waitRecordNoFatal(name string, timeout time.Duration) *imageRecord {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		rec, err := readImageRecord(name)
		if err == nil && rec.Status != imageStatusCompleting {
			return rec
		}
		time.Sleep(10 * time.Millisecond)
	}
	return nil
}

// 10. GET/DELETE /images
func TestImagesHandlers(t *testing.T) {
	r := newTestRouter(t)
	content := []byte("images handler")
	name := "images.tar"
	tid := mustInit(t, r, name, int64(len(content)))
	mustChunk(t, r, name, 0, content)
	if w := doComplete(t, r, name); w.Code != http.StatusOK {
		t.Fatalf("complete 失败: %d", w.Code)
	}
	waitRecord(t, name, 5*time.Second)

	req := httptest.NewRequest(http.MethodGet, "/images", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /images 应 200，实际 %d", w.Code)
	}
	var list []imageRecord
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatalf("解析列表失败: %v", err)
	}
	if len(list) != 1 || list[0].Name != name || list[0].Status != imageStatusReady {
		t.Fatalf("列表内容错误: %+v", list)
	}

	req = httptest.NewRequest(http.MethodGet, "/images?name="+name, nil)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /images?name= 应 200，实际 %d", w.Code)
	}

	req = httptest.NewRequest(http.MethodDelete, "/images?name="+name, nil)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("DELETE /images 应 200，实际 %d", w.Code)
	}
	if _, err := os.Stat(taskFinalPath(tid, name)); !os.IsNotExist(err) {
		t.Fatalf("删除记录后文件应被删除")
	}

	req = httptest.NewRequest(http.MethodGet, "/images", nil)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if got := w.Body.String(); got != "[]" {
		t.Fatalf("清空后应返回空数组，实际 %s", got)
	}
}

// 11. GET /api/files：全局拍平三源列表（tasks / local_repo / downloads）
func TestApiFilesFlattened(t *testing.T) {
	r := newTestRouter(t)
	content := []byte("files list content")
	name := "flat.tar"
	mustInit(t, r, name, int64(len(content)))
	mustChunk(t, r, name, 0, content)
	if w := doComplete(t, r, name); w.Code != http.StatusOK {
		t.Fatalf("complete 失败: %d", w.Code)
	}
	waitRecord(t, name, 5*time.Second)

	req := httptest.NewRequest(http.MethodGet, "/api/files", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/files 应 200，实际 %d", w.Code)
	}
	var files []fileEntry
	if err := json.Unmarshal(w.Body.Bytes(), &files); err != nil {
		t.Fatalf("解析 /api/files 失败: %v", err)
	}
	if len(files) != 1 {
		t.Fatalf("应有 1 条文件记录，实际 %d: %+v", len(files), files)
	}
	if files[0].Source != "web" || files[0].DisplayName != name || files[0].Status != imageStatusReady {
		t.Fatalf("文件记录字段错误: %+v", files[0])
	}

	// local_repo 源
	if err := os.MkdirAll(localRepoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(localRepoPath("local-img.tar"), []byte("local"), 0o644); err != nil {
		t.Fatal(err)
	}
	// downloads 源
	if err := os.MkdirAll(filepath.Join(downloadDir, "task-dl"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(downloadTaskPath("task-dl", "dl.tar"), []byte("dl"), 0o644); err != nil {
		t.Fatal(err)
	}
	invalidateFilesCache()

	req = httptest.NewRequest(http.MethodGet, "/api/files", nil)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if err := json.Unmarshal(w.Body.Bytes(), &files); err != nil {
		t.Fatalf("解析 /api/files 失败: %v", err)
	}
	if len(files) != 3 {
		t.Fatalf("应有 3 条文件记录，实际 %d", len(files))
	}
	foundLocal, foundDl := false, false
	for _, f := range files {
		if f.Source == "local" && f.DisplayName == "local-img.tar" {
			foundLocal = true
		}
		if f.Source == "download" && f.DisplayName == "dl.tar" {
			foundDl = true
		}
	}
	if !foundLocal || !foundDl {
		t.Fatalf("local/download 源未正确识别: %+v", files)
	}
}

// 12. GET /api/status：四维队列实时状态
func TestApiStatus(t *testing.T) {
	r := newTestRouter(t)
	req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/status 应 200，实际 %d", w.Code)
	}
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	uploadMap, ok := body["upload"].(map[string]any)
	if !ok {
		t.Fatalf("api/status 应返回 upload 维度: %v", body)
	}
	if got := int(uploadMap["inProgress"].(float64)); got != 0 {
		t.Fatalf("初始 upload inProgress 应为 0，实际 %v", got)
	}
	if got := int(uploadMap["waiting"].(float64)); got != 0 {
		t.Fatalf("初始 upload waiting 应为 0，实际 %v", got)
	}
	if got := int(uploadMap["limit"].(float64)); got != maxUploadConcurrency {
		t.Fatalf("upload limit 应为 %d，实际 %v", maxUploadConcurrency, got)
	}
	pushMap, ok := body["push"].(map[string]any)
	if !ok || int(pushMap["inProgress"].(float64)) != 0 {
		t.Fatalf("api/status push 维度异常: %v", body)
	}
	pullMap, ok := body["pull"].(map[string]any)
	if !ok || int(pullMap["inProgress"].(float64)) != 0 {
		t.Fatalf("api/status pull 维度异常: %v", body)
	}
	dlMap, ok := body["download"].(map[string]any)
	if !ok || int(dlMap["inProgress"].(float64)) != 0 {
		t.Fatalf("api/status download 维度异常: %v", body)
	}
}

// 14. 导出队列满 → 立即 429 并明确报错（避免请求挂起、前端误以为没反应）
func TestPullQueueFull(t *testing.T) {
	r := newTestRouter(t)
	old := pullJobs
	pullJobs = make(chan pullJob) // 无缓冲且无消费者，模拟队列已满
	defer func() { pullJobs = old }()

	req := httptest.NewRequest(http.MethodPost, "/api/pull",
		bytes.NewBufferString(`{"source":"127.0.0.1:5000/library/nginx:latest"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("队列满应返回 429，实际 %d，body=%s", w.Code, w.Body.String())
	}
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if msg, _ := body["error"].(string); msg == "" {
		t.Fatalf("429 响应应包含明确错误信息: %s", w.Body.String())
	}
}

// 13. 上传并发超限 → chunk 返回 429，释放后恢复
func TestUploadConcurrencyLimit(t *testing.T) {
	r := newTestRouter(t)
	content := []byte("concurrency limit test content")
	name := "conlimit.tar"
	mustInit(t, r, name, int64(len(content)))
	uploadSlots = make(chan struct{}, 1) // 本次测试独立并发位：1
	defer func() { uploadSlots = make(chan struct{}, maxUploadConcurrency) }()

	// 占用唯一并发位（模拟进行中的上传流）
	uploadSlots <- struct{}{}
	if w := doChunk(t, r, name, 0, content, hashHex(content)); w.Code != http.StatusTooManyRequests {
		t.Fatalf("并发超限应 429，实际 %d %s", w.Code, w.Body.String())
	}
	<-uploadSlots // 释放

	if w := doChunk(t, r, name, 0, content, hashHex(content)); w.Code != http.StatusOK {
		t.Fatalf("释放后 chunk 应 200，实际 %d %s", w.Code, w.Body.String())
	}
}

// 15. DELETE /api/files：活跃文件拦截 / 单个删除 / 全部跳过活跃
func TestApiDeleteFiles(t *testing.T) {
	r := newTestRouter(t)

	idle := localRepoPath("idle.tar")
	_ = os.MkdirAll(localRepoDir, 0o755)
	if err := os.WriteFile(idle, []byte("idle"), 0o644); err != nil {
		t.Fatal(err)
	}
	active := downloadTaskPath("t-active", "busy.tar")
	_ = os.MkdirAll(filepath.Dir(active), 0o755)
	if err := os.WriteFile(active, []byte("busy"), 0o644); err != nil {
		t.Fatal(err)
	}
	markFileActive(active, "pulling")
	defer markFileIdle(active)

	// 列表应带活跃状态
	var listed []fileEntry
	req := httptest.NewRequest(http.MethodGet, "/api/files", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if err := json.Unmarshal(w.Body.Bytes(), &listed); err != nil {
		t.Fatalf("解析 /api/files 失败: %v", err)
	}
	foundActive := false
	for _, f := range listed {
		if filepath.Base(f.FilePath) == "busy.tar" {
			foundActive = true
			if f.Status != "pulling" {
				t.Fatalf("活跃文件状态应为 pulling，实际 %s", f.Status)
			}
		}
	}
	if !foundActive {
		t.Fatalf("列表应包含活跃文件 busy.tar: %v", listed)
	}

	// 单删活跃文件 → 403
	req = httptest.NewRequest(http.MethodDelete, "/api/files?path="+url.QueryEscape(active), nil)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("删除活跃文件应 403，实际 %d %s", w.Code, w.Body.String())
	}
	if _, err := os.Stat(active); err != nil {
		t.Fatalf("活跃文件不应被删除: %v", err)
	}

	// 单删空闲文件 → 200 且文件消失
	req = httptest.NewRequest(http.MethodDelete, "/api/files?path="+url.QueryEscape(idle), nil)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("删除空闲文件应 200，实际 %d %s", w.Code, w.Body.String())
	}
	if _, err := os.Stat(idle); !os.IsNotExist(err) {
		t.Fatalf("空闲文件应已删除, err=%v", err)
	}

	// 清空：跳过 1 个活跃文件
	req = httptest.NewRequest(http.MethodDelete, "/api/files?all=true", nil)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("清空应 200，实际 %d %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if int(resp["skipped"].(float64)) != 1 {
		t.Fatalf("清空应跳过 1 个活跃文件，实际 %v", resp)
	}
	if _, err := os.Stat(active); err != nil {
		t.Fatalf("清空不应删除活跃文件: %v", err)
	}
}

// 14. BASE_PATH 规整
func TestNormalizeBasePath(t *testing.T) {
	cases := map[string]string{
		"":           "",
		"/":          "",
		"skopeo":     "/skopeo",
		"/skopeo":    "/skopeo",
		"/skopeo/":   "/skopeo",
		" /skopeo/ ": "/skopeo",
		"/a/b/":      "/a/b",
	}
	for in, want := range cases {
		if got := normalizeBasePath(in); got != want {
			t.Errorf("normalizeBasePath(%q) = %q, want %q", in, got, want)
		}
	}
}
