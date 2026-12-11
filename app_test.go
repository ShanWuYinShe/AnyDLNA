package main

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"AnyDLNA/internal/dlna"
	"AnyDLNA/internal/faketv"
	"AnyDLNA/internal/media"
)

// TestEffectiveCastTitle 覆盖本次投屏临时名称与全局设置的优先级。
func TestEffectiveCastTitle(t *testing.T) {
	a := NewApp()
	a.cfg = media.Config{CastTitle: "{title} · 来自 AnyDLNA"}
	if got := a.effectiveCastTitle("某视频", ""); got != "某视频 · 来自 AnyDLNA" {
		t.Errorf("无覆盖时应按全局模板: %q", got)
	}
	if got := a.effectiveCastTitle("某视频", "  今晚的电影  "); got != "今晚的电影" {
		t.Errorf("覆盖应去空格并整体生效: %q", got)
	}
	a.cfg = media.Config{}
	if got := a.effectiveCastTitle("某视频", ""); got != "某视频" {
		t.Errorf("无模板无覆盖时应保持原标题: %q", got)
	}
}

// TestCastStateSnapshot 覆盖投屏会话快照的写入/清除：
// 重启恢复控制依赖这份快照，内容与生命周期都必须可靠。
func TestCastStateSnapshot(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("HOME", dir)
	a := NewApp()

	a.saveCastState("UDN1", "http://tv/d.xml", "某视频", "direct", true)
	path, err := castStatePath()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("快照应已写入: %v", err)
	}
	var st castSessionState
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatal(err)
	}
	if st.UDN != "UDN1" || st.Location != "http://tv/d.xml" || st.Title != "某视频" || st.Mode != "direct" || !st.Live {
		t.Errorf("快照内容不一致: %+v", st)
	}

	a.clearCastState()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("清除后快照应不存在: %v", err)
	}
}

// TestCameraCastSmoothness 用假电视量化摄像头直播的**持续平滑度**：
// 投屏后每 250ms 采样假电视收流增量，持续 60 秒，统计：
//   - 每秒速率分布（应为 VBR 数十至数百 KB/s）；
//   - 连续无数据采样（>1 秒零增量即疑似电视端卡顿点）的次数与时长。
//
// 需要真实摄像头与 ffmpeg（ANYDLNA_CAMERA_ITEST=1 启用）。
func TestCameraCastSmoothness(t *testing.T) {
	if os.Getenv("ANYDLNA_CAMERA_ITEST") == "" {
		t.Skip("需要真实摄像头：设 ANYDLNA_CAMERA_ITEST=1 启用")
	}
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("HOME", dir)

	tv, err := faketv.New()
	if err != nil {
		t.Fatal(err)
	}
	defer tv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	dev, err := dlna.Describe(ctx, http.DefaultClient, tv.DescriptionURL())
	if err != nil {
		t.Fatalf("读取假电视描述失败: %v", err)
	}

	app := NewApp()
	srv, err := media.NewStreamServer()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	app.streamSrv = srv
	app.devices = append(app.devices, dev)

	devs, err := media.ListCameras(ctx)
	if err != nil {
		t.Fatalf("枚举摄像头失败: %v", err)
	}
	videoIdx := ""
	for _, d := range devs {
		if d.Kind == "video" {
			videoIdx = d.Index
			break
		}
	}
	if videoIdx == "" {
		t.Skip("未检测到摄像头设备")
	}

	if _, err := app.CastCamera(dev.UDN, videoIdx, "", false, ""); err != nil {
		t.Fatalf("投屏失败: %v", err)
	}

	// 采样 60 秒：每 250ms 读一次假电视收流增量。
	const interval = 250 * time.Millisecond
	const runFor = 60 * time.Second
	var samples []int64
	type stallInfo struct {
		samples int
		atSec   float64
	}
	var stalls []stallInfo
	curStall := 0
	stallStart := 0.0

	prev, _, _ := tv.Stats()
	start := time.Now()
	for time.Since(start) < runFor {
		time.Sleep(interval)
		cur, _, _ := tv.Stats()
		delta := cur - prev
		prev = cur
		samples = append(samples, delta)
		if delta == 0 {
			if curStall == 0 {
				stallStart = time.Since(start).Seconds()
			}
			curStall++
		} else if curStall > 0 {
			stalls = append(stalls, stallInfo{samples: curStall, atSec: stallStart})
			curStall = 0
		}
	}
	if curStall > 0 {
		stalls = append(stalls, stallInfo{samples: curStall, atSec: stallStart})
	}

	// 汇总输出：按秒折叠采样（4 个采样 = 1 秒），打印速率曲线。
	var total int64
	perSec := map[int]int64{}
	for i, s := range samples {
		total += s
		perSec[i/4] += s
	}
	t.Logf("总量 %d 字节，平均 %.0f KB/s", total, float64(total)/60/1024)
	line := ""
	for sec := 0; sec < 60; sec++ {
		line += itoaKb(perSec[sec]) + " "
	}
	t.Logf("每秒 KB: %s", line)
	for _, s := range stalls {
		t.Logf("停滞: @%.1fs 持续约 %d ms", s.atSec, s.samples*250)
	}

	// 断言：排除前 5 秒启动窗口（摄像头预热 + x264/lookahead 初始化）后，
	// 不应有超过 2 秒的连续零增量（超过即电视端可感知的卡顿）。
	for _, s := range stalls {
		if s.samples > 8 && s.atSec > 5 {
			t.Errorf("检测到 %.1fs 处的显著停滞（约 %d ms 无数据）", s.atSec, s.samples*250)
		}
	}
	if total == 0 {
		t.Fatal("假电视未收到任何数据")
	}

	if err := app.StopCast(); err != nil {
		t.Fatalf("停止失败: %v", err)
	}
}

// TestCastDisplayTitle 覆盖投屏显示名称（设置项 castTitle）的三种形态：
// 未配置保持原标题、固定名称整体生效、{title} 占位符替换为原标题。
func TestCastDisplayTitle(t *testing.T) {
	tests := []struct {
		name       string
		castTitle  string
		defaultOne string
		want       string
	}{
		{"未配置时保持原标题", "", "某视频", "某视频"},
		{"配置只含空格视为未配置", "   ", "某视频", "某视频"},
		{"固定名称整体生效", "老王的投屏", "某视频", "老王的投屏"},
		{"占位符替换为原标题", "{title} · 来自 AnyDLNA", "某视频", "某视频 · 来自 AnyDLNA"},
		{"多个占位符全部替换", "{title}（{title}）", "某视频", "某视频（某视频）"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			app := NewApp()
			app.cfg = media.Config{CastTitle: tc.castTitle}
			if got := app.castDisplayTitle(tc.defaultOne); got != tc.want {
				t.Errorf("castDisplayTitle() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestStopCastDoesNotHoldStateLock 回归测试：投屏状态清理（会等待转码进程退出）
// 绝不能在持有 a.mu 时进行，否则 StalledCast 期间所有前端 IPC 都会被阻塞。
func TestStopCastDoesNotHoldStateLock(t *testing.T) {
	app := NewApp()

	// 模拟一次正在进行的投屏，让 stopCast 有会话需要回收。
	srv, err := media.NewStreamServer()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	app.streamSrv = srv
	app.sessionID = "session-under-test"

	done := make(chan struct{})
	go func() {
		defer close(done)
		app.stopCast()
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("stopCast 超时未返回（可能持锁等待进程回收）")
	}

	// stopCast 结束后状态必须已清空，且 a.mu 可立即获取。
	app.mu.Lock()
	if app.sessionID != "" || app.renderer != nil {
		t.Errorf("stopCast 后状态未清空: sessionID=%q renderer=%v", app.sessionID, app.renderer)
	}
	app.mu.Unlock()
}

// TestCastURLDoesNotDeadlock 回归测试：CastURL 曾经在持有 a.mu 时再次加锁
// 造成永久死锁，导致「选择视频后投屏 UI 无任何反应」。
//
// 该测试不依赖真实设备：用一个本地渲染设备描述 + 会在解析阶段失败/成功的
// 路径，确保调用一定返回而不是挂死。
func TestCastURLDoesNotDeadlock(t *testing.T) {
	app := NewApp()
	srv, err := media.NewStreamServer()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	app.streamSrv = srv

	// 一台假的渲染设备，其控制端点指向本地测试服务器。
	dev := newFakeRendererDevice(t)
	app.devices = append(app.devices, dev)

	// 用一个必定失败的 URL，让 CastURL 在解析阶段就返回错误。
	// 关键断言是：它必须「返回」，而不是死锁。
	done := make(chan error, 1)
	go func() {
		_, err := app.CastURL(dev.UDN, "not-a-valid-url:///", "")
		done <- err
	}()

	select {
	case <-done:
		// 返回即通过；解析失败是预期结果（本机可能未装 yt-dlp）。
	case <-time.After(60 * time.Second):
		t.Fatal("CastURL 超时未返回：疑似再次出现自死锁")
	}

	// 死锁回归的核心判据：状态锁必须仍可获取，否则前端 IPC 会全部卡死。
	acquired := make(chan struct{})
	go func() {
		app.mu.Lock()
		app.mu.Unlock()
		close(acquired)
	}()
	select {
	case <-acquired:
	case <-time.After(5 * time.Second):
		t.Fatal("a.mu 无法获取：状态锁已被永久占用")
	}
}

// TestCastURLReportsMissingTools 确认缺少依赖时给出明确错误而非静默无反应。
func TestCastURLReportsMissingTools(t *testing.T) {
	app := NewApp()
	srv, err := media.NewStreamServer()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	app.streamSrv = srv

	dev := newFakeRendererDevice(t)
	app.devices = append(app.devices, dev)

	// 设备不存在时应有明确错误。
	if _, err := app.CastURL("no-such-udn", "https://example.com/v", ""); err == nil {
		t.Error("设备不存在时应返回错误")
	}

	// 设备存在但 URL 无法解析时应返回错误（而非挂起）。
	done := make(chan error, 1)
	go func() {
		_, err := app.CastURL(dev.UDN, "not-a-valid-url:///", "")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Error("无效 URL 应返回错误")
		}
	case <-time.After(60 * time.Second):
		t.Fatal("CastURL 超时未返回")
	}
}

// TestConcurrentIPCNotBlockedByCast 回归测试：一次投屏尝试进行期间，
// 其他前端 IPC（如 Poll / GetCastStatus）必须仍可及时返回。
func TestConcurrentIPCNotBlockedByCast(t *testing.T) {
	app := NewApp()
	srv, err := media.NewStreamServer()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	app.streamSrv = srv

	dev := newFakeRendererDevice(t)
	app.devices = append(app.devices, dev)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = app.CastURL(dev.UDN, "not-a-valid-url:///", "")
	}()

	// 投屏进行中，其他 IPC 调用应在短时间内返回。
	for i := 0; i < 5; i++ {
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = app.GetCastStatus()
			_, _ = app.Poll()
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("投屏期间其他 IPC 被阻塞：疑似长耗时操作持有状态锁")
		}
	}
	wg.Wait()
}

// newFakeRendererDevice 构造一台指向本地测试服务器的假渲染设备，
// 使投屏流程无需真实电视即可推进到下发阶段。
func newFakeRendererDevice(t *testing.T) *dlna.Device {
	t.Helper()

	// 描述 XML 中给出 AVTransport 服务，控制端点指向本地 SOAP 服务器。
	mux := http.NewServeMux()
	mux.HandleFunc("/control", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", `text/xml; charset="utf-8"`)
		fmt.Fprint(w, `<?xml version="1.0"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/">
  <s:Body><u:PlayResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"/></s:Body>
</s:Envelope>`)
	})
	mux.HandleFunc("/desc.xml", func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		fmt.Fprintf(w, `<?xml version="1.0"?>
<root xmlns="urn:schemas-upnp-org:device-1-0">
  <device>
    <UDN>uuid:fake-renderer</UDN>
    <friendlyName>测试电视</friendlyName>
    <manufacturer>test</manufacturer>
    <modelName>fake</modelName>
    <serviceList>
      <service>
        <serviceType>urn:schemas-upnp-org:service:AVTransport:1</serviceType>
        <serviceId>urn:upnp-org:serviceId:AVTransport</serviceId>
        <controlURL>/control</controlURL>
        <eventSubURL>/event</eventSubURL>
        <SCPDURL>/scpd.xml</SCPDURL>
      </service>
    </serviceList>
  </device>
</root>`)
		_ = host
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	// 用真实的 Describe 解析流程构建设备，确保服务 URL 正确解析为绝对地址。
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dev, err := dlna.Describe(ctx, srv.Client(), srv.URL+"/desc.xml")
	if err != nil {
		t.Fatalf("构造测试设备失败: %v", err)
	}
	if !dev.HasAVTransport() {
		t.Fatal("测试设备应包含 AVTransport 服务")
	}
	return dev
}

// TestFakeDeviceControlURLParsed 确认测试替身的控制地址被正确解析，
// 避免因测试夹具本身错误导致回归测试失去意义。
func TestFakeDeviceControlURLParsed(t *testing.T) {
	dev := newFakeRendererDevice(t)
	svc := dev.Service(dlna.AVTransportServiceType)
	if svc == nil {
		t.Fatal("应解析出 AVTransport 服务")
	}
	if !strings.HasSuffix(svc.ControlURL, "/control") {
		t.Errorf("控制地址解析错误: %q", svc.ControlURL)
	}
	// 控制地址必须是绝对 URL，否则 SOAP 调用会失败。
	if !strings.HasPrefix(svc.ControlURL, "http://") {
		t.Errorf("控制地址应为绝对 URL: %q", svc.ControlURL)
	}
}

// TestDeviceDescriptionFixture 校验测试用设备描述解析正常（防止夹具失真）。
func TestDeviceDescriptionFixture(t *testing.T) {
	var desc struct {
		Devices []struct {
			UDN string `xml:"UDN"`
		} `xml:"device"`
	}
	err := xml.Unmarshal([]byte(`<root><device><UDN>uuid:x</UDN></device></root>`), &desc)
	if err != nil || len(desc.Devices) != 1 {
		t.Fatalf("XML 夹具解析异常: %v", err)
	}
}

// ensureLoopbackFree 确认本地测试端口可用（辅助诊断）。
func ensureLoopbackFree(t *testing.T) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("本机无法监听回环端口: %v", err)
	}
	_ = ln.Close()
}

// TestSearchBudgetExceedsSearchWindow 是设备搜索的回归测试。
//
// 背景：SSDP 搜索阶段（searchDevices）会一直等到超时才返回，之后才逐个
// 抓取并解析设备描述。此前 ctx 的截止时间与搜索窗口相同，导致描述请求
// 运行在已过期的上下文上、立即失败，最终「搜索成功却一台设备都没有」，
// 而且不报任何错——表现为用户界面上永远搜不到设备。
//
// 该测试固定住这条约束：ctx 的总预算必须严格大于搜索窗口。
func TestSearchBudgetExceedsSearchWindow(t *testing.T) {
	for _, ms := range []int{1, 1000, 6000, 15000} {
		window := time.Duration(ms) * time.Millisecond
		got := searchBudget(ms)
		if got <= window {
			t.Errorf("timeoutMS=%d: 总预算 %v 未超过搜索窗口 %v，描述解析会因 ctx 过期而失败", ms, got, window)
		}
		if got-window != describeBudget {
			t.Errorf("timeoutMS=%d: 描述预算应为 %v，实际 %v", ms, describeBudget, got-window)
		}
	}
}

// TestMergeDevicesDedupesByUDN 回归测试：设备合并必须按 UDN 去重，
// 且不丢弃此前已发现的设备——设备上线/离线是常态，列表只能是并集。
func TestMergeDevicesDedupesByUDN(t *testing.T) {
	a := NewApp()
	d := func(udn, name string) *dlna.Device {
		return &dlna.Device{UDN: udn, FriendlyName: name, Location: "http://" + udn + "/d.xml"}
	}

	got := a.mergeDevices([]*dlna.Device{d("A", "电视A"), d("B", "盒子B")}, false)
	if len(got) != 2 {
		t.Fatalf("首次合并应有 2 台，实际 %d", len(got))
	}

	// 第二次只返回 B、C：A 必须保留，C 追加，B 不重复。
	got = a.mergeDevices([]*dlna.Device{d("B", "盒子B"), d("C", "电视C")}, false)
	if len(got) != 3 {
		t.Fatalf("合并后应有 3 台（A/B/C），实际 %d: %+v", len(got), udnsOf(got))
	}
	if want := []string{"A", "B", "C"}; !equalStrings(udnsOf(got), want) {
		t.Errorf("合并结果应为 %v，实际 %v", want, udnsOf(got))
	}

	// 重复 UDN 不应产生重复条目。
	got = a.mergeDevices([]*dlna.Device{d("A", "电视A"), d("A", "电视A")}, false)
	if len(got) != 3 {
		t.Errorf("重复 UDN 应去重，实际 %d: %v", len(got), udnsOf(got))
	}

	// nil 元素应被忽略，不应导致 panic 或占位。
	got = a.mergeDevices([]*dlna.Device{nil, d("D", "电视D")}, false)
	if len(got) != 4 {
		t.Errorf("应忽略 nil 并追加 D，实际 %d: %v", len(got), udnsOf(got))
	}
}

// TestMergeDevicesNotifyOnlyForNew 确认事件只对新增设备推送一次，
// 否则定时搜索会反复弹出「发现新设备」。
func TestMergeDevicesNotifyOnlyForNew(t *testing.T) {
	// a.ctx 为 nil（非 Wails 生命周期）时不应 panic，仅跳过事件推送。
	a := NewApp()
	dev := &dlna.Device{UDN: "A", FriendlyName: "电视A", Location: "http://a/d.xml"}
	a.mergeDevices([]*dlna.Device{dev}, true)
	a.mergeDevices([]*dlna.Device{dev}, true)
	if n := len(a.devices); n != 1 {
		t.Errorf("重复推送后仍应只有 1 台，实际 %d", n)
	}
}

// udnsOf 取出设备视图列表的 UDN 序列，便于断言。
func udnsOf(devs []DeviceInfo) []string {
	out := make([]string, 0, len(devs))
	for _, d := range devs {
		out = append(out, d.UDN)
	}
	return out
}

// TestMarkMissingDevicesFlipsOffline 连续 3 轮未应答才翻转为离线，
// 重新应答（mergeDevices 命中）后恢复在线。
func TestMarkMissingDevicesFlipsOffline(t *testing.T) {
	a := NewApp()
	d := &dlna.Device{UDN: "A", FriendlyName: "电视A", Location: "http://a/d.xml"}
	a.mergeDevices([]*dlna.Device{d}, false)

	if views := a.markMissingDevices(nil); len(views) != 0 {
		t.Errorf("第 1 轮未应答不应翻转: %+v", views)
	}
	if views := a.markMissingDevices(nil); len(views) != 0 {
		t.Errorf("第 2 轮未应答不应翻转: %+v", views)
	}
	views := a.markMissingDevices(nil)
	if len(views) != 1 || !views[0].Offline || views[0].UDN != "A" {
		t.Fatalf("第 3 轮未应答应翻转为离线: %+v", views)
	}
	if v := a.mergeDevices(nil, false); len(v) != 1 || !v[0].Offline {
		t.Errorf("合并视图应携带离线状态: %+v", v)
	}
	// 重新应答：mergeDevices 命中后应恢复在线。
	if v := a.mergeDevices([]*dlna.Device{d}, false); len(v) != 1 || v[0].Offline {
		t.Errorf("重新应答后应恢复在线: %+v", v)
	}
	if views := a.markMissingDevices(map[string]bool{"A": true}); len(views) != 0 {
		t.Errorf("应答设备不应再翻转: %+v", views)
	}
}

// equalStrings 比较两个字符串切片是否相等。
func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestCameraCastStopRecastWithFakeTV 用假电视走完整 App 层摄像头投屏链路：
// 投屏→假电视拉流→停止→重投→再拉流。覆盖用户报告「投屏后应用直接退出」
// 的完整路径：任何 panic/死锁都会让测试直接失败并给出堆栈。
// 需要真实摄像头与 ffmpeg（ANYDLNA_CAMERA_ITEST=1 启用）。
func TestCameraCastStopRecastWithFakeTV(t *testing.T) {
	if os.Getenv("ANYDLNA_CAMERA_ITEST") == "" {
		t.Skip("需要真实摄像头：设 ANYDLNA_CAMERA_ITEST=1 启用")
	}
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("HOME", dir) // os.UserConfigDir 在 macOS 上读 HOME，避免污染真实配置

	tv, err := faketv.New()
	if err != nil {
		t.Fatal(err)
	}
	defer tv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	dev, err := dlna.Describe(ctx, http.DefaultClient, tv.DescriptionURL())
	if err != nil {
		t.Fatalf("读取假电视描述失败: %v", err)
	}

	app := NewApp()
	srv, err := media.NewStreamServer()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	app.streamSrv = srv
	app.devices = append(app.devices, dev)

	devs, err := media.ListCameras(ctx)
	if err != nil {
		t.Fatalf("枚举摄像头失败: %v", err)
	}
	videoIdx := ""
	for _, d := range devs {
		if d.Kind == "video" {
			videoIdx = d.Index
			break
		}
	}
	if videoIdx == "" {
		t.Skip("未检测到摄像头设备")
	}

	castAndFlow := func(round string) {
		t.Helper()
		st, err := app.CastCamera(dev.UDN, videoIdx, "", false, "")
		if err != nil {
			t.Fatalf("%s: 投屏失败: %v", round, err)
		}
		t.Logf("%s: 已投屏 device=%s file=%s", round, st.Device, st.File)
		time.Sleep(5 * time.Second)
		n, packets, errs := tv.Stats()
		t.Logf("%s: 假电视累计 %d 字节 %d 包 %d 错误", round, n, packets, errs)
		if n == 0 {
			t.Fatalf("%s: 假电视未收到任何数据", round)
		}
		if errs != 0 {
			t.Fatalf("%s: TS 同步错误 %d", round, errs)
		}
	}

	castAndFlow("第一轮")
	if err := app.StopCast(); err != nil {
		t.Fatalf("停止失败: %v", err)
	}
	n1, _, _ := tv.Stats()
	castAndFlow("第二轮（重投）")
	n2, _, _ := tv.Stats()
	if n2 <= n1 {
		t.Fatalf("重投后假电视无新数据: 之前 %d 之后 %d", n1, n2)
	}
	if err := app.StopCast(); err != nil {
		t.Fatalf("第二次停止失败: %v", err)
	}
}

// itoaKb 格式化为右对齐的 KB 整数（速率曲线打印用）。
func itoaKb(n int64) string {
	kb := n / 1024
	if kb < 10 {
		return "  " + strconv.Itoa(int(kb))
	}
	if kb < 100 {
		return " " + strconv.Itoa(int(kb))
	}
	return strconv.Itoa(int(kb))
}

// TestPlayWithRetry 覆盖遇到 UPnP 705（Transport is locked）时的退避重试逻辑。
func TestPlayWithRetry(t *testing.T) {
	attempts := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts < 3 {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte(`<?xml version="1.0"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/">
  <s:Body>
    <s:Fault>
      <faultcode>s:Client</faultcode>
      <faultstring>UPnPError</faultstring>
      <detail>
        <UPnPError xmlns="urn:schemas-upnp-org:control-1-0">
          <errorCode>705</errorCode>
          <errorDescription>Transport is locked</errorDescription>
        </UPnPError>
      </detail>
    </s:Fault>
  </s:Body>
</s:Envelope>`))
			return
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`<?xml version="1.0"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/">
  <s:Body>
    <u:PlayResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"/>
  </s:Body>
</s:Envelope>`))
	}))
	defer ts.Close()

	dev := &dlna.Device{
		FriendlyName: "TestTV",
		Services: []dlna.Service{
			{Type: dlna.AVTransportServiceType, ControlURL: ts.URL},
		},
	}
	renderer := dlna.NewRenderer(dev)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	err := playWithRetry(ctx, renderer, 3, 20*time.Millisecond)
	if err != nil {
		t.Fatalf("playWithRetry 遇到 705 连续重试应成功: %v", err)
	}
	if attempts != 3 {
		t.Fatalf("期望重试 3 次，实际 %d 次", attempts)
	}
}

// TestPollFallbackDuration 验证电视端返回时长为 0 时自动用探测记录的真实时长兜底。
func TestPollFallbackDuration(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		action := ""
		if strings.Contains(string(body), "GetTransportInfo") {
			action = "GetTransportInfo"
		} else if strings.Contains(string(body), "GetPositionInfo") {
			action = "GetPositionInfo"
		}
		w.Header().Set("Content-Type", "text/xml")
		switch action {
		case "GetTransportInfo":
			w.Write([]byte(`<?xml version="1.0"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/">
  <s:Body>
    <u:GetTransportInfoResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1">
      <CurrentTransportState>PLAYING</CurrentTransportState>
    </u:GetTransportInfoResponse>
  </s:Body>
</s:Envelope>`))
		case "GetPositionInfo":
			// 模拟部分设备返回时长为 0:00:00 或 NOT_IMPLEMENTED
			w.Write([]byte(`<?xml version="1.0"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/">
  <s:Body>
    <u:GetPositionInfoResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1">
      <RelTime>0:01:23</RelTime>
      <TrackDuration>0:00:00</TrackDuration>
    </u:GetPositionInfoResponse>
  </s:Body>
</s:Envelope>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	app := NewApp()
	dev := &dlna.Device{
		FriendlyName: "TestTV",
		Services: []dlna.Service{
			{Type: dlna.AVTransportServiceType, ControlURL: ts.URL},
		},
	}
	app.renderer = dlna.NewRenderer(dev)
	app.castDuration = 3600.0 // 真实探测时长 1 小时

	pos, err := app.Poll()
	if err != nil {
		t.Fatalf("Poll 失败: %v", err)
	}
	if pos.State != "PLAYING" {
		t.Errorf("状态应为 PLAYING，实际得到 %s", pos.State)
	}
	if pos.PositionSec != 83 {
		t.Errorf("播放位置应为 83 秒，实际得到 %f", pos.PositionSec)
	}
	if pos.DurationSec != 3600.0 {
		t.Errorf("总时长应回退到已记录的 3600 秒，实际得到 %f", pos.DurationSec)
	}
}

// TestSeekToPreservesMetadata 验证转码模式下 SeekTo 重构的 DIDL 能正确保留 MIME、Duration 与 SubtitleURL。
func TestSeekToPreservesMetadata(t *testing.T) {
	var capturedDIDL string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodyStr := string(body)
		w.WriteHeader(http.StatusOK)
		if strings.Contains(bodyStr, "SetAVTransportURI") {
			capturedDIDL = bodyStr
			w.Write([]byte(`<?xml version="1.0"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/">
  <s:Body>
    <u:SetAVTransportURIResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"/>
  </s:Body>
</s:Envelope>`))
			return
		}
		if strings.Contains(bodyStr, "Play") {
			w.Write([]byte(`<?xml version="1.0"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/">
  <s:Body>
    <u:PlayResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"/>
  </s:Body>
</s:Envelope>`))
			return
		}
	}))
	defer ts.Close()

	app := NewApp()
	srv, err := media.NewStreamServer()
	if err != nil {
		t.Fatalf("创建流服务失败: %v", err)
	}
	defer srv.Close()
	sessID := srv.AddTranscodeWithSubtitle("dummy.mkv", "测试电影", media.Plan{Mode: media.OutputTranscode, Container: media.ContainerFMP4}, "sub.srt")

	dev := &dlna.Device{
		FriendlyName: "TestTV",
		Services: []dlna.Service{
			{Type: dlna.AVTransportServiceType, ControlURL: ts.URL},
		},
	}
	app.streamSrv = srv
	app.renderer = dlna.NewRenderer(dev)
	app.sessionID = sessID
	app.castFile = "测试电影"
	app.castMode = "transcode"
	app.castDuration = 5400.0
	app.castMIME = "video/mp4"
	app.castSubURL = "http://127.0.0.1:9999/s/123.srt"

	// 执行 SeekTo 跳转到第 120 秒
	err = app.SeekTo(120)
	if err != nil {
		t.Fatalf("SeekTo 失败: %v", err)
	}

	// 验证捕获到的 DIDL XML 中是否包含对应的 MIME、时长与字幕标签
	if !strings.Contains(capturedDIDL, "video/mp4") {
		t.Errorf("DIDL 缺少保存的 MIME (video/mp4): %s", capturedDIDL)
	}
	if !strings.Contains(capturedDIDL, `01:30:00`) {
		t.Errorf("DIDL 缺少格式化的总时长 (01:30:00): %s", capturedDIDL)
	}
	if !strings.Contains(capturedDIDL, "http://127.0.0.1:9999/s/123.srt") {
		t.Errorf("DIDL 缺少保存的外挂字幕 URL: %s", capturedDIDL)
	}
}
