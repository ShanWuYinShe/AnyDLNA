package media

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// newTestFile 生成临时视频字节文件供直出测试。
func newTestFile(t *testing.T, content []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sample.mp4")
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestStreamServerDirectWithRange(t *testing.T) {
	srv, err := NewStreamServer()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	content := []byte(strings.Repeat("0123456789", 100)) // 1000 字节
	path := newTestFile(t, content)
	id := srv.AddDirect(path, "video/mp4", "sample")
	url := srv.URL("127.0.0.1", id, true)
	url = url[:strings.LastIndex(url, "/f/")] + "/f/" + id

	// 全量拉取。
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(body) != len(content) {
		t.Fatalf("全量拉取异常: status=%d len=%d", resp.StatusCode, len(body))
	}
	// 校验 DLNA 规范头
	if got := resp.Header.Get("transferMode.dlna.org"); got != "Streaming" {
		t.Errorf("缺少或错误的 transferMode.dlna.org: %q", got)
	}
	if got := resp.Header.Get("contentFeatures.dlna.org"); !strings.Contains(got, "DLNA.ORG_OP=01") {
		t.Errorf("缺少或错误的 contentFeatures.dlna.org: %q", got)
	}

	// Range 拉取：模拟电视端拖动进度。
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Header.Set("Range", "bytes=100-109")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	part, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent || string(part) != string(content[100:110]) {
		t.Fatalf("Range 拉取异常: status=%d body=%q", resp.StatusCode, part)
	}
}

func TestStreamServerSessionIsolation(t *testing.T) {
	srv, err := NewStreamServer()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	path := newTestFile(t, []byte("video-bytes"))
	directID := srv.AddDirect(path, "video/mp4", "sample")

	// 直出会话不能经转码路由访问。
	resp, err := http.Get("http://127.0.0.1:" + strconv.Itoa(srv.Port()) + "/t/" + directID)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("转码路由误命中直出会话: status=%d", resp.StatusCode)
	}

	// 未注册的会话 404。
	resp, err = http.Get("http://127.0.0.1:" + strconv.Itoa(srv.Port()) + "/f/deadbeef")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("未知会话应 404: status=%d", resp.StatusCode)
	}

	// Remove 后同样 404。
	srv.Remove(directID)
	resp, err = http.Get("http://127.0.0.1:" + strconv.Itoa(srv.Port()) + "/f/" + directID)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("会话移除后应 404: status=%d", resp.StatusCode)
	}
}

func TestStreamServerSetTranscodeOffset(t *testing.T) {
	srv, err := NewStreamServer()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	if err := srv.SetTranscodeOffset("no-such", 10); err == nil {
		t.Fatal("不存在的会话应报错")
	}

	path := newTestFile(t, []byte("x"))
	id := srv.AddTranscode(path, "sample", Plan{Mode: OutputTranscode})
	// RestartAt 只记录偏移并终止（未启动的）进程，不应报错。
	srv.SetTranscodeOffset(id, 42.5)
	// 此时无电视拉流，不应有 ffmpeg 残留进程。
	srv.Remove(id)
}

func TestStreamServerSubtitle(t *testing.T) {
	srv, err := NewStreamServer()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	subPath := filepath.Join(t.TempDir(), "test.srt")
	subContent := []byte("1\n00:00:01,000 --> 00:00:02,000\nHello\n")
	if err := os.WriteFile(subPath, subContent, 0o644); err != nil {
		t.Fatal(err)
	}

	vidPath := newTestFile(t, []byte("fake-video"))
	id := srv.AddDirectWithSubtitle(vidPath, "video/mp4", "test", subPath)

	subURL := srv.SubtitleURL("127.0.0.1", id)
	if !strings.Contains(subURL, "/s/"+id+".srt") {
		t.Fatalf("SubtitleURL 格式异常: %s", subURL)
	}

	resp, err := http.Get(subURL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("字幕拉取状态异常: %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/srt") {
		t.Errorf("字幕 Content-Type 异常: %s", ct)
	}
	body, _ := io.ReadAll(resp.Body)
	if string(body) != string(subContent) {
		t.Errorf("字幕内容不符: %s", body)
	}
}

// TestStreamServerIfRange 验证 serveDirect 使用真实 modtime，
// 确保带 If-Range 头的分段请求能够正确匹配并返回 206 Partial Content。
func TestStreamServerIfRange(t *testing.T) {
	srv, err := NewStreamServer()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	vidPath := newTestFile(t, []byte("0123456789abcdef"))
	id := srv.AddDirect(vidPath, "video/mp4", "test")
	defer srv.Remove(id)

	url := "http://127.0.0.1:" + strconv.Itoa(srv.Port()) + "/f/" + id

	// 1. 先发 HEAD 拿到 Last-Modified
	headResp, err := http.Head(url)
	if err != nil {
		t.Fatal(err)
	}
	headResp.Body.Close()
	lastMod := headResp.Header.Get("Last-Modified")
	if lastMod == "" {
		t.Fatal("未返回 Last-Modified 头")
	}

	// 2. 带 Range 和 If-Range 请求部分内容
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=0-3")
	req.Header.Set("If-Range", lastMod)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("带 If-Range 的分段请求应返回 206，实际返回 %d", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "0123" {
		t.Errorf("分段内容不符: %q; 期望 %q", string(body), "0123")
	}
}

// TestAddTranscodeURLWithCapsStoresCapabilities 会话构造时必须把设备能力
// 带进转码器：否则传输层换候选/刷新直链后重算输出方案只能按零值保守处理，
// 设备能解的 HEVC/AC3 会被误判为必须转码，FMP4 会话也可能被改回 MPEG-TS。
func TestAddTranscodeURLWithCapsStoresCapabilities(t *testing.T) {
	payload := make([]byte, upstreamChunkSize)
	for i := range payload {
		payload[i] = byte(i)
	}
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "v.mp4", time.Now(), bytes.NewReader(payload))
	}))
	defer origin.Close()

	ss := &StreamServer{sessions: map[string]*session{}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	caps := DeviceCapabilities{Queried: true, SupportsHEVC: true, SupportsAC3: true}
	plan := Plan{Mode: OutputRemux, Container: ContainerFMP4, CopyVideo: true, CopyAudio: true}
	id, err := ss.AddTranscodeURLWithCaps(ctx, "https://example.com/watch?v=1", "t", false,
		Options{ProxyMode: ProxyModeNone}, plan, "Youtube", []string{origin.URL}, nil, caps)
	if err != nil {
		t.Fatalf("注册会话失败: %v", err)
	}
	defer ss.Remove(id)

	ss.mu.Lock()
	sess := ss.sessions[id]
	ss.mu.Unlock()
	if sess == nil || sess.tc == nil {
		t.Fatal("会话或转码器未注册")
	}
	if !sess.tc.caps.Queried || !sess.tc.caps.SupportsHEVC || !sess.tc.caps.SupportsAC3 {
		t.Fatalf("设备能力未传入转码器: %+v", sess.tc.caps)
	}
}
