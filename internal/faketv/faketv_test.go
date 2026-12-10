package faketv

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"AnyDLNA/internal/dlna"
)

// TestDiscoverFindsFakeTV 假电视应能被局域网搜索发现（含 AVTransport 校验）。
// SSDP 组播发现强依赖网络环境（多接口机器上接口选择、AP 隔离都会让它收不到
// 响应，与 listen_test.go 的回环组播跳过同源），因此按仓库集成测试惯例做
// 环境变量门控，避免默认 `go test ./...` 在这类环境必红。
func TestDiscoverFindsFakeTV(t *testing.T) {
	if os.Getenv("ANYDLNA_FAKETV_DISCOVER") == "" {
		t.Skip("未设置 ANYDLNA_FAKETV_DISCOVER，跳过组播发现测试")
	}
	tv, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer tv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	devs, err := dlna.DiscoverRenderers(ctx, 6*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range devs {
		if d.FriendlyName == "FakeTV" && d.HasAVTransport() {
			t.Logf("发现假电视: %s", d.Location)
			return
		}
	}
	t.Fatalf("未发现假电视（共 %d 台）", len(devs))
}

// TestControlRoundTrip 下发→播放→暂停→跳转记录→音量→位置轮询→停止全走通。
func TestControlRoundTrip(t *testing.T) {
	tv, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer tv.Close()

	// 静态字节源，模拟流服务。
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	payload := make([]byte, 188*10)
	for i := range payload {
		if i%188 == 0 {
			payload[i] = 0x47
		}
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(payload)
	})}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	streamURL := fmt.Sprintf("http://127.0.0.1:%d/x.ts", ln.Addr().(*net.TCPAddr).Port)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dev, err := dlna.Describe(ctx, http.DefaultClient, tv.DescriptionURL())
	if err != nil {
		t.Fatal(err)
	}
	r := dlna.NewRenderer(dev)
	if err := r.SetAVTransportURI(ctx, streamURL, "meta"); err != nil {
		t.Fatal(err)
	}
	if got := tv.URI(); got != streamURL {
		t.Fatalf("假电视收到的 URI 不对: %q", got)
	}
	if err := r.Play(ctx); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
	if n, p, e := tv.Stats(); n == 0 || p == 0 || e != 0 {
		t.Fatalf("拉流统计不对: bytes=%d packets=%d errors=%d", n, p, e)
	}
	if state, err := r.TransportState(ctx); err != nil || state != "PLAYING" {
		t.Fatalf("状态应为 PLAYING: %q %v", state, err)
	}
	if err := r.Pause(ctx); err != nil {
		t.Fatal(err)
	}
	if got := tv.State(); got != "PAUSED_PLAYBACK" {
		t.Fatalf("暂停后状态不对: %q", got)
	}
	if err := r.Seek(ctx, dlna.SeekUnitABSTime, "0:01:30"); err != nil {
		t.Fatal(err)
	}
	if seeks := tv.Seeks(); len(seeks) != 1 || seeks[0] != "0:01:30" {
		t.Fatalf("跳转记录不对: %v", seeks)
	}
	if _, err := r.GetVolume(ctx); err != nil {
		t.Fatalf("取音量失败: %v", err)
	}
	if err := r.SetVolume(ctx, 42); err != nil {
		t.Fatalf("设音量失败: %v", err)
	}
	if _, _, err := r.PositionInfo(ctx); err != nil {
		t.Fatalf("位置轮询失败: %v", err)
	}
	if err := r.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if got := tv.State(); got != "STOPPED" {
		t.Fatalf("停止后状态不对: %q", got)
	}
}

// TestRecordToFile 录制文件应与收到的流一致。
func TestRecordToFile(t *testing.T) {
	tv, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer tv.Close()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	payload := make([]byte, 188*10)
	for i := range payload {
		if i%188 == 0 {
			payload[i] = 0x47
		}
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(payload)
	})}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	streamURL := fmt.Sprintf("http://127.0.0.1:%d/x.ts", ln.Addr().(*net.TCPAddr).Port)

	path := t.TempDir() + "/rec.ts"
	tv.SetRecordPath(path)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dev, err := dlna.Describe(ctx, http.DefaultClient, tv.DescriptionURL())
	if err != nil {
		t.Fatal(err)
	}
	r := dlna.NewRenderer(dev)
	if err := r.SetAVTransportURI(ctx, streamURL, "meta"); err != nil {
		t.Fatal(err)
	}
	if err := r.Play(ctx); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
	if err := r.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) == 0 || len(got)%len(payload) != 0 {
		t.Fatalf("录制内容不对: %d 字节", len(got))
	}
	for i, b := range got {
		if b != payload[i%len(payload)] {
			t.Fatalf("第 %d 字节不一致", i)
		}
	}
}

// TestEnablePlayerNoFFplay 无 ffplay 时应明确报错。
func TestEnablePlayerNoFFplay(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // 空目录，必然没有 ffplay
	tv, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer tv.Close()
	if err := tv.EnablePlayer(); err == nil {
		t.Fatal("无 ffplay 时应报错")
	}
}

func newDescribedTV(t *testing.T) (*TV, *dlna.Device) {
	t.Helper()
	tv, err := New()
	if err != nil {
		t.Fatalf("启动假电视失败: %v", err)
	}
	t.Cleanup(tv.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	dev, err := dlna.Describe(ctx, http.DefaultClient, tv.DescriptionURL())
	if err != nil {
		t.Fatalf("读取假电视描述失败: %v", err)
	}
	return tv, dev
}

// TestConnectionManagerProtocolInfo 假电视必须像真实电视一样暴露
// ConnectionManager 与 GetProtocolInfo，否则应用能力协商路径在 E2E 中
// 永远走「未查询到能力」的保守分支。
func TestConnectionManagerProtocolInfo(t *testing.T) {
	_, dev := newDescribedTV(t)
	if !dev.HasConnectionManager() {
		t.Fatal("假电视描述缺少 ConnectionManager 服务")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	caps, err := dlna.NewRenderer(dev).QueryProtocolInfo(ctx)
	if err != nil {
		t.Fatalf("查询假电视能力失败: %v", err)
	}
	if !caps.Queried {
		t.Fatal("Queried 应为 true")
	}
	for _, mime := range []string{"video/mp4", "video/mp2t", "audio/mp4"} {
		if !caps.SupportsMIME(mime) {
			t.Errorf("假电视应声明支持 %s，实际 Sink=%+v", mime, caps.Sink)
		}
	}
	// 默认假电视刻意不声明 HEVC/AC3，应用应据此选择保守方案。
	if caps.SupportsHEVC() {
		t.Error("默认假电视不应声明 HEVC")
	}
	if caps.SupportsAC3() {
		t.Error("默认假电视不应声明 AC3")
	}
	videos := caps.VideoMIMEs()
	if len(videos) != 2 || videos[0] != "video/mp2t" || videos[1] != "video/mp4" {
		t.Fatalf("VideoMIMEs 应按排序返回 mp2t/mp4，实得 %v", videos)
	}
}

// TestConnectionManagerResponseNamespace 响应 Envelope 的命名空间必须与
// 请求的服务一致；写成 AVTransport 时真实客户端可能按命名空间解析失败。
func TestConnectionManagerResponseNamespace(t *testing.T) {
	_, dev := newDescribedTV(t)
	svc := dev.Service(dlna.ConnectionManagerServiceType)
	if svc == nil {
		t.Fatal("缺少 ConnectionManager 服务")
	}
	body := "<?xml version=\"1.0\"?><s:Envelope xmlns:s=\"http://schemas.xmlsoap.org/soap/envelope/\"><s:Body><u:GetProtocolInfo xmlns:u=\"urn:schemas-upnp-org:service:ConnectionManager:1\"/></s:Body></s:Envelope>"
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, svc.ControlURL, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "text/xml; charset=utf-8")
	req.Header.Set("SOAPACTION", "\"urn:schemas-upnp-org:service:ConnectionManager:1#GetProtocolInfo\"")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	text := string(data)
	if !strings.Contains(text, "xmlns:u=\"urn:schemas-upnp-org:service:ConnectionManager:1\"") {
		t.Fatalf("响应命名空间不是 ConnectionManager: %s", text)
	}
	if !strings.Contains(text, "<Sink>") {
		t.Fatalf("响应缺少 Sink: %s", text)
	}
}

// TestControlRoutesAVTransportAfterCM 加入 ConnectionManager 后，原有
// AVTransport 动作的路由与响应解析不能被破坏。
func TestControlRoutesAVTransportAfterCM(t *testing.T) {
	_, dev := newDescribedTV(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	state, err := dlna.NewRenderer(dev).TransportState(ctx)
	if err != nil {
		t.Fatalf("GetTransportInfo 失败: %v", err)
	}
	if state != "STOPPED" {
		t.Fatalf("初始状态应为 STOPPED，实得 %q", state)
	}
}
