package media

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Transcoder 管理一路投屏会话的转码进程，把源（本地文件或在线视频）转为 MPEG-TS。
// 本地源由 ffmpeg 直接读取；在线源先经 yt-dlp 解析合并为流，再管道交给 ffmpeg。
//
// 同一会话可能被并发拉流：电视端常见做法是先发一个探测连接、再发真正的播放连接，
// 播放过程中也可能重连。因此每次 StreamTo 都启动并登记独立的进程组，
// 互不干扰——早期版本把进程句柄放在单份字段里，后一次拉流会覆盖前一次，
// 导致先前的进程既无法取消、也不在 Stop 的管辖范围内，最终泄漏并持续占用带宽。
//
// directCacheTTL 是直链缓存的有效期。googlevideo 直链带 expire 参数，
// 通常几小时有效；1 小时内复用可避免电视每次重连都重新解析（约 5 秒）。
const directCacheTTL = time.Hour

// pipeExtractors 是必须走管道模式（yt-dlp 下载 → 管道 → ffmpeg）的站点。
//
// 目前为空：B 站曾因「mcdn 对 ffmpeg/curl 返回 403」被列入此表，但真正的
// 原因是请求没带 Referer——CDN 校验的是 Referer 而非客户端类型。Go 原生
// 传输已按直链的 http_headers 回放该头（见 NewUpstreamWithHeaders），
// 实测带 Referer 后 B 站直链返回 206 且可多连接并发拉取。
//
// 为什么必须把 B 站移出管道模式：管道模式要等 yt-dlp 解析页面、取流、
// 攒够首帧才向 ffmpeg 输出，实测首字节 15~22 秒；而电视端等不到数据会在
// 15 秒断开重连，每次重连都重建整条管道，永远卡在「等首字节」的循环里，
// 表现为电视端只有几十 KB/s 甚至 0 字节。Go 原生传输则能立即并发 Range
// 拉取，秒级出首字节。
//
// 保留该机制是因为仍有站点可能拒绝对 ffmpeg 直连；新增时按站点名登记。
var pipeExtractors = map[string]bool{}

// NeedsPipeMode 报告该站点是否必须走管道模式（见 pipeExtractors）。
// 大小写不敏感：yt-dlp 的 extractor_key 大小写不稳定（实测 B 站返回
// "BiliBili"、YouTube 返回 "Youtube"），精确匹配会漏路由。
func NeedsPipeMode(extractor string) bool {
	return pipeExtractors[strings.ToLower(extractor)]
}

// plan 决定输出方式：可直通的轨道用 -c copy 复制，避免不必要的重编码。
type Transcoder struct {
	mu     sync.Mutex
	path   string  // 本地文件路径；为空表示在线源
	srcURL string  // 在线视频页面/流地址（直链模式只用于解析，管道模式用于下载）
	isLive bool    // 直播流（不支持跳转）
	opts   Options // 在线源的代理与 Cookies 配置
	plan   Plan    // 输出方式（换封装 / 转码）
	// caps 是目标设备声明的能力，用于换候选后重算 plan（见 effectivePlanLocked）。
	// 零值表示未查询到，重算时按保守策略处理。
	caps      DeviceCapabilities
	offset    int64         // 转码起始位置（毫秒），供下一次启动使用
	pipe      bool          // 管道模式：yt-dlp 下载经管道喂 ffmpeg；否则 Go 传输模式
	camera    *CameraSource // 非空表示摄像头实时采集源（macOS avfoundation）
	cameraHub *cameraHub    // 摄像头常驻采集分发器（随首次拉流启动，Stop 时关闭）
	streams   map[*stream]struct{}

	// cachedURLs 是已解析的直链（1 条为一体流，2 条为分离音视频），
	// cachedAt 为解析时间，TTL 内复用，过期或跳转失败时重取。仅直链模式用。
	cachedURLs []string
	// cachedVariants 与 cachedURLs 一一对应，是同分辨率下的其它编码变体
	// （见 formatVariants）：主链 CDN 节点不可达时依次尝试，避免因单个
	// 坏节点导致整场投屏失败。
	cachedVariants [][]resolvedVariant
	// cachedHeaders 与 cachedURLs 一一对应，是每条直链必需的 HTTP 请求头
	// （如 B 站 CDN 校验的 Referer），由 NewUpstreamWithHeaders 回放。
	cachedHeaders []map[string]string
	// cachedStreamInfo 与 cachedURLs 一一对应，记录每条直链的编码与分辨率，
	// 供换候选后重算输出方案（见 effectivePlanLocked）。
	cachedStreamInfo []streamInfo
	cachedAt         time.Time

	// resolveURLs 可注入的直链刷新函数（单测用）；nil 时走默认 DirectURLs。
	resolveURLs func(ctx context.Context) ([]string, error)

	// Go 传输模式的本机服务：Upstream 并发拉取上游并缓存，ffmpeg 以
	// 普通 HTTP 输入（含 -ss Range 定位）从回环地址读取。随 Transcoder
	// 创建而惰性启动，随 Stop 关闭；跳转（RestartAt）保留缓存。
	directLn   net.Listener
	directSrv  *http.Server
	directUps  []*Upstream
	directBase string
	// directKey 标识当前传输是根据哪组直链建的（见 urlsKey）。用它而不是
	// 比较片数，才能正确复用「音频降级后只剩视频一路」的传输。
	directKey string
	// audioUnavailable 表示本次会话的音频轨已确认拿不到（实测 B 站音频
	// 常落在持续 403 的 upos 节点上）。置位后重连直接跳过音频探测：
	// 否则电视端每次重连都要再等一遍音频探测失败（403 快速失败前是 6 秒），
	// 期间视频轨已经就绪却不输出，电视端看到的就是「卡着不动」。
	audioUnavailable bool

	// lastStderr 仅用于出错诊断，记录最近一次启动的 stderr 缓冲。
	lastStderr *limitBuffer
}

// stream 是一次拉流对应的进程组：直链模式只有 ffmpeg；管道模式是
// ffmpeg + 视频路/音频路两个 yt-dlp 进程（各走一根管道，见 StreamTo）。
type stream struct {
	cmd         *exec.Cmd
	srcCmd      *exec.Cmd
	srcAudioCmd *exec.Cmd
	done        chan struct{}
	stderr      *limitBuffer
}

// NewTranscoder 创建针对本地文件的转码器。
// plan 决定是否复制视频/音频轨道；零值 Plan 视为完整转码。
func NewTranscoder(path string, plan Plan) *Transcoder {
	return &Transcoder{path: path, plan: plan.orTranscode()}
}

// NewCameraTranscoder 创建摄像头实时采集会话：avfoundation 采集原始帧，
// 实时转码为 H.264/AAC（原始帧没有已编码轨道，plan 的 copy 项被忽略，
// 容器按设备能力在 TS / 碎片化 MP4 间选择，见 PlanForCamera）。
func NewCameraTranscoder(src *CameraSource, plan Plan) *Transcoder {
	return &Transcoder{camera: src, plan: plan.orTranscode()}
}

// NewURLTranscoder 创建针对在线视频源的转码器。
// plan 决定是否复制视频/音频轨道；零值 Plan 视为完整转码。
// extractor 决定拉流模式：需管道模式的站点（见 NeedsPipeMode）走 yt-dlp
// 下载管道，其余走 Go 原生传输（Upstream 拉取 + ffmpeg 本机 HTTP 输入）。
// urls 是已解析的直链（ResolveDirect 附带返回），为空则首次拉流时回退到
// DirectURLs 再取一次；传入时记为缓存起点，避免重复解析。
func NewURLTranscoder(url string, isLive bool, opts Options, plan Plan, extractor string, urls []string) *Transcoder {
	return NewURLTranscoderWithHeaders(url, isLive, opts, plan, extractor, urls, nil)
}

// NewURLTranscoderWithHeaders 同 NewURLTranscoder，额外接收每条直链必需的
// HTTP 请求头（与 urls 一一对应，见 ResolveDirectWithHeaders）。
func NewURLTranscoderWithHeaders(url string, isLive bool, opts Options, plan Plan, extractor string, urls []string, headers []map[string]string) *Transcoder {
	tc := &Transcoder{srcURL: url, isLive: isLive, opts: opts, plan: plan.orTranscode(), pipe: NeedsPipeMode(extractor)}
	if len(urls) > 0 {
		tc.cachedURLs = append([]string(nil), urls...)
		tc.cachedHeaders = cloneHeaders(headers)
		tc.cachedAt = time.Now()
	}
	return tc
}

// newURLTranscoderFromSource 用完整解析结果创建转码器：首次投屏即带上
// 候选变体与编码信息，节点断流时可以直接切换，不必等直链 TTL 过期后
// 再由传输层重新解析（那会多花 7~30 秒，期间电视端是黑屏/卡住的）。
func newURLTranscoderFromSource(url string, isLive bool, opts Options, plan Plan, extractor string, src *StreamSource, caps DeviceCapabilities) *Transcoder {
	t := &Transcoder{
		srcURL: url,
		isLive: isLive,
		opts:   opts,
		plan:   plan.orTranscode(),
		pipe:   NeedsPipeMode(extractor),
		caps:   caps,
	}
	if src != nil && len(src.urls) > 0 {
		t.cachedURLs = append([]string(nil), src.urls...)
		t.cachedHeaders = cloneHeaders(src.headers)
		t.cachedVariants = src.variants
		t.cachedStreamInfo = src.infos
		t.cachedAt = time.Now()
	}
	return t
}

// orTranscode 把未设定模式的 Plan 归一化为完整转码，避免误用零值导致参数缺失。
func (p Plan) orTranscode() Plan {
	if p.Mode == "" {
		return Plan{Mode: OutputTranscode}
	}
	return p
}

// RestartAt 终止当前进程并记录新的起始位置，等待下一次拉流时重新启动。
func (t *Transcoder) RestartAt(seconds float64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.camera != nil {
		return // 摄像头实时源不支持定位（直播性质），忽略无意义的重启
	}
	if seconds < 0 {
		seconds = 0
	}
	t.offset = int64(seconds * 1000)
	t.stopAllLocked()
}

// Stop 终止全部正在进行的拉流进程，并关闭 Go 传输的本机服务与缓存。
func (t *Transcoder) Stop() {
	t.mu.Lock()
	hub := t.cameraHub
	t.cameraHub = nil
	t.stopAllLocked()
	t.closeDirectLocked()
	t.mu.Unlock()
	// hub.stop 会等采集进程退出：放锁外执行，但必须同步等待。
	// 重投屏时新会话的 ffmpeg 马上就要打开独占的摄像头，若旧进程
	// 还在释放设备，新进程会 hang 在 avfoundation 打开上，电视端
	// 等不到数据而断开（日志里的 0 字节连接即源于此）。
	hub.stop()
}

// closeDirectLocked 关闭 Go 传输的本机服务与上游拉取器；调用方须持有 t.mu。
func (t *Transcoder) closeDirectLocked() {
	if t.directSrv != nil {
		_ = t.directSrv.Close()
		t.directSrv = nil
	}
	if t.directLn != nil {
		_ = t.directLn.Close()
		t.directLn = nil
	}
	for _, up := range t.directUps {
		_ = up.Close()
	}
	t.directUps = nil
	t.directBase = ""
}

// stopAllLocked 终止所有已登记的拉流进程并等待回收；调用方须持有 t.mu。
func (t *Transcoder) stopAllLocked() {
	live := make([]*stream, 0, len(t.streams))
	for s := range t.streams {
		live = append(live, s)
	}
	for _, s := range live {
		t.stopStreamLocked(s)
	}
}

// stopStreamLocked 终止一路拉流进程并等待回收；调用方须持有 t.mu。
func (t *Transcoder) stopStreamLocked(s *stream) {
	// 先杀 ffmpeg。管道模式下再杀两路 yt-dlp：yt-dlp 会拉起自己的 ffmpeg
	// 子进程下载/合并分片，必须整组终止，否则孤儿进程继续占着 CDN 连接，
	// 站点按 IP 限制并发连接，残留连接会让后续投屏被限速。
	killProcGroup(s.cmd)
	killProcGroup(s.srcCmd)
	killProcGroup(s.srcAudioCmd)
	// s.done 由启动时的 goroutine 关闭，是唯一调用 cmd.Wait 的地方；
	// srcCmd 没有后台 goroutine，直接 Wait 回收避免僵尸进程。
	if s.done != nil {
		select {
		case <-s.done:
		case <-time.After(5 * time.Second):
		}
	}
	if s.srcCmd != nil && s.srcCmd.Process != nil {
		_, _ = s.srcCmd.Process.Wait()
	}
	if s.srcAudioCmd != nil && s.srcAudioCmd.Process != nil {
		_, _ = s.srcAudioCmd.Process.Wait()
	}
	delete(t.streams, s)
}

// StreamTo 启动一路转码进程，把 MPEG-TS 流写入 w。
//
// 每次调用都会启动独立的进程组并登记；返回的 cancel 只终止本次启动的进程，
// 因此多个连接可以并存，任何一方断开都不会影响其他连接。
// cancel 必须在连接关闭时调用；done 在本次转码进程退出（流结束）时关闭。
func (t *Transcoder) StreamTo(w io.Writer) (cancel func(), done <-chan struct{}, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	ssSec := float64(t.offset) / 1000
	t.offset = 0

	stderr := new(limitBuffer)
	args := []string{"-hide_banner", "-loglevel", "error"}

	if t.camera != nil {
		// 摄像头源：常驻采集进程 + hub 实时分发。电视端连接/断开/重连
		// 只是消费者增减，完全不触碰采集进程——摄像头是独占设备，且
		// DLNA 直播流的并存连接（先探测后播放、播放中重连）是常态。
		return t.streamCameraLocked(w)
	}

	if t.srcURL == "" {
		// 本地文件源：ffmpeg 直接读取，支持输入级快速定位。
		if !t.plan.CopyVideo {
			args = append(args, HwaccelDecoderArgs()...)
		}
		if ssSec > 0 {
			args = append(args, "-ss", strconv.FormatFloat(ssSec, 'f', 2, 64))
		}
		args = append(args, "-i", t.path)
	} else if t.pipe {
		// 管道模式（部分站点 CDN 拒绝 ffmpeg 直连，见 pipeExtractors）：
		// 音视频分开取，各走一根管道，再由 ffmpeg 双输入合并。
		// 不能合用一根管道：native 下载器在多路格式同时输出到同一 stdout
		// 时会跳过合并、把音视频混写在一起，下游解析不出音频轨。
		// seek 由两路各自的 --download-sections 完成（管道不可 seek）。
		videoCmd := toolCmd("yt-dlp", ytDlpSingleStreamArgs(t.srcURL, videoOnlySelector, ssSec, t.isLive, t.opts)...)
		videoCmd.Stderr = stderr
		// 自成进程组：终止时才能连同 yt-dlp 拉起的 ffmpeg 子进程一起回收。
		setProcGroup(videoCmd)
		videoOut, pipeErr := videoCmd.StdoutPipe()
		if pipeErr != nil {
			return func() {}, nil, fmt.Errorf("创建视频管道失败: %w", pipeErr)
		}
		if startErr := videoCmd.Start(); startErr != nil {
			return func() {}, nil, fmt.Errorf("启动视频拉流失败: %w", startErr)
		}
		audioCmd := toolCmd("yt-dlp", ytDlpSingleStreamArgs(t.srcURL, audioOnlySelector, ssSec, t.isLive, t.opts)...)
		audioCmd.Stderr = stderr
		setProcGroup(audioCmd)
		audioOut, pipeErr := audioCmd.StdoutPipe()
		if pipeErr != nil {
			killProcGroup(videoCmd)
			_, _ = videoCmd.Process.Wait()
			return func() {}, nil, fmt.Errorf("创建音频管道失败: %w", pipeErr)
		}
		if startErr := audioCmd.Start(); startErr != nil {
			killProcGroup(videoCmd)
			_, _ = videoCmd.Process.Wait()
			return func() {}, nil, fmt.Errorf("启动音频拉流失败: %w", startErr)
		}
		if !t.plan.CopyVideo {
			args = append(args, HwaccelDecoderArgs()...)
		}
		args = append(args, "-i", "pipe:0", "-i", "pipe:3")
		cmd := toolCmd("ffmpeg", append(args, outputArgs(t.plan, 1)...)...)
		setProcGroup(cmd)
		cmd.Stdin = videoOut
		// 音频管道以 fd 3 传给 ffmpeg（对应 pipe:3）。
		if f, ok := audioOut.(*os.File); ok {
			cmd.ExtraFiles = []*os.File{f}
		} else {
			killProcGroup(videoCmd)
			_, _ = videoCmd.Process.Wait()
			killProcGroup(audioCmd)
			_, _ = audioCmd.Process.Wait()
			return func() {}, nil, fmt.Errorf("音频管道不是文件句柄")
		}
		return t.launchLocked(cmd, videoCmd, audioCmd, w, stderr)
	} else {
		// Go 传输模式：Upstream（Go 原生，代理/并发/重试可控）拉取直链并
		// 在本机回环服务，ffmpeg 以普通 HTTP 输入读取，只做合并/remux。
		// 跳转 = 同一缓存 + 新的 -ss，Upstream 按需优先拉取跳转位置，
		// 电视重拉即跳转，不再杀进程重下。
		inputs, audioIdx, fallback, err := t.ensureDirectLocked()
		if err != nil {
			return func() {}, nil, err
		}
		if fallback {
			// 播放列表（直播 m3u8 等）：相对分片地址无法经 Go 中转，
			// 回退到 ffmpeg 直连。直链已由 ensureDirectLocked 解析并缓存。
			urls := t.cachedURLs
			var ss string
			if ssSec > 0 && !t.isLive {
				ss = strconv.FormatFloat(ssSec, 'f', 2, 64)
			}
			for i, u := range urls {
				if ss != "" {
					args = append(args, "-ss", ss)
				}
				// 网络抖动自动重连，防止直播瞬时卡顿导致流进程退出
				args = append(args, "-reconnect", "1", "-reconnect_at_eof", "1", "-reconnect_streamed", "1", "-reconnect_delay_max", "5")
				if !t.plan.CopyVideo {
					args = append(args, HwaccelDecoderArgs()...)
				}
				// 携带防盗链必需的请求头（Referer/UA/Origin 等）
				if i < len(t.cachedHeaders) && len(t.cachedHeaders[i]) > 0 {
					var hsb strings.Builder
					for k, v := range t.cachedHeaders[i] {
						hsb.WriteString(k + ": " + v + "\r\n")
					}
					if hsb.Len() > 0 {
						args = append(args, "-headers", hsb.String())
					}
				}
				args = append(args, "-i", u)
			}
			cmd := toolCmd("ffmpeg", append(args, outputArgs(t.plan, audioIdx)...)...)
			setProcGroup(cmd)
			if proxy := EffectiveProxy(t.opts); IsHTTPProxy(proxy) {
				cmd.Env = EnvWithHTTPProxy(cmd.Env, proxy)
			}
			return t.launchLocked(cmd, nil, nil, w, stderr)
		}
		// -ss 紧贴每个 -i 之前才是输入级定位（对本机 HTTP 走 Range）；
		// 回环地址无需代理，ffmpeg 不再直连 CDN。
		var ss string
		if ssSec > 0 && !t.isLive {
			ss = strconv.FormatFloat(ssSec, 'f', 2, 64)
		}
		// 用**实际在用**的流重算输出方案：候选可能因节点不可达而换成
		// 别的分辨率/编码，沿用投屏时的 plan 会导致直通设备解不了的编码。
		plan := t.effectivePlanLocked()
		for _, u := range inputs {
			if ss != "" {
				args = append(args, "-ss", ss)
			}
			if !plan.CopyVideo {
				args = append(args, HwaccelDecoderArgs()...)
			}
			args = append(args, "-i", u)
		}
		cmd := toolCmd("ffmpeg", append(args, outputArgs(plan, audioIdx)...)...)
		setProcGroup(cmd)
		return t.launchLocked(cmd, nil, nil, w, stderr)
	}

	cmd := toolCmd("ffmpeg", append(args, outputArgs(t.plan, 0)...)...)
	setProcGroup(cmd)
	return t.launchLocked(cmd, nil, nil, w, stderr)
}

// streamCameraLocked 从常驻采集 hub 的环形缓冲读取实时流写入本次连接。
// 首次调用（或上次采集异常退出后）启动采集进程；其后的连接/断开只是
// 游标读取者的增减，绝不触碰独占的摄像头设备。
// 返回的 cancel 为空操作（电视端断开由 Write 错误感知，采集进程随会话
// Stop 回收）；done 在流结束（电视端断开后无新数据、或 hub 关闭）时关闭。
// 调用方须持有 t.mu。
func (t *Transcoder) streamCameraLocked(w io.Writer) (func(), <-chan struct{}, error) {
	if t.cameraHub == nil || t.cameraHub.finished() {
		hub := newCameraHub(t.camera, t.plan)
		if err := hub.start(); err != nil {
			return func() {}, nil, fmt.Errorf("启动摄像头采集失败（首次使用请在系统弹窗中授权摄像头/麦克风）: %w", err)
		}
		t.cameraHub = hub
		Diagf("摄像头采集启动 %s", CameraLabel(t.camera.VideoDevice, t.camera.AudioDevice))
	}
	// hub 必须先捕获到局部变量：goroutine 与 Stop() 并发时，直接读
	// t.cameraHub 会遇到 Stop 刚把它置 nil，造成 nil 解引用 panic
	// （Go panic 走 exit(2) 正常退出，不产生系统崩溃报告，表现就是应用直接消失）。
	hub := t.cameraHub
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := hub.streamTo(w); err != nil && !errors.Is(err, io.ErrClosedPipe) && !errors.Is(err, cameraErrLagged) {
			Diagf("摄像头分发结束: %v", err)
		}
	}()
	return func() {}, done, nil
}

// directURLsLocked 返回本次拉流可用的直链（1 条一体流或 2 条分离音视频），
// 优先复用 TTL 内的缓存，否则刷新；调用方须持有 t.mu。
func (t *Transcoder) directURLsLocked(ctx context.Context) ([]string, error) {
	urls, _, err := t.directURLsAndHeadersLocked(ctx)
	return urls, err
}

// directURLsAndHeadersLocked 同 directURLsLocked，并返回与直链一一对应的
// HTTP 请求头；调用方须持有 t.mu。
func (t *Transcoder) directURLsAndHeadersLocked(ctx context.Context) ([]string, []map[string]string, error) {
	if len(t.cachedURLs) > 0 && time.Since(t.cachedAt) < directCacheTTL {
		return t.cachedURLs, t.cachedHeaders, nil
	}
	urls, headers, variants, infos, err := t.refreshURLsWithHeaders(ctx)
	if err != nil {
		// 缓存过期但重取失败时，若有旧链（刚过期）仍可一试；
		// 直链 expire 通常数小时，刚过 TTL 大概率仍有效。
		if len(t.cachedURLs) > 0 {
			return t.cachedURLs, t.cachedHeaders, nil
		}
		return nil, nil, err
	}
	t.cachedURLs = urls
	t.cachedHeaders = headers
	t.cachedVariants = variants
	t.cachedStreamInfo = infos
	t.cachedAt = time.Now()
	return urls, headers, nil
}

// refreshURLs 刷新直链：默认调 DirectURLs。
func (t *Transcoder) refreshURLs(ctx context.Context) ([]string, error) {
	urls, _, _, _, err := t.refreshURLsWithHeaders(ctx)
	return urls, err
}

// refreshURLsWithHeaders 刷新直链、必需的请求头、候选与编码信息。
func (t *Transcoder) refreshURLsWithHeaders(ctx context.Context) ([]string, []map[string]string, [][]resolvedVariant, []streamInfo, error) {
	if t.resolveURLs != nil {
		urls, err := t.resolveURLs(ctx)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		return urls, nil, nil, nil, nil
	}
	return resolveURLsWithVariants(ctx, t.srcURL, t.opts)
}

// isPlaylistURL 报告直链是否为播放列表（m3u8 等）：这类地址指向的相对分片
// 无法经 Go 中转（分片基准地址会错乱），必须由 ffmpeg 直连。
func isPlaylistURL(u string) bool {
	lower := strings.ToLower(u)
	return strings.Contains(lower, ".m3u8")
}

// prefetchBackoffs 是预热失败换新直链重试前的等待（googlevideo 的瞬时
// 403/限流通常几秒内恢复；等待时释放锁，不阻塞其他拉流）。
var prefetchBackoffs = []time.Duration{2 * time.Second, 5 * time.Second}

// ensureDirectLocked 建好 Go 传输的本机服务，返回 ffmpeg 可用的输入地址与
// 音频输入序号。fallback 为 true 时表示播放列表，调用方回退到 ffmpeg 直连。
// 建传输失败时换一组新直链再试一次（直链可能被上游瞬时拒绝，如 403）。
// 调用方须持有 t.mu（StreamTo 持锁调用）。
func (t *Transcoder) ensureDirectLocked() (inputs []string, audioIdx int, fallback bool, err error) {
	urls, headers, err := t.directURLsAndHeadersLocked(context.Background())
	if err != nil {
		return nil, 0, false, err
	}
	if inputs, audioIdx, fallback, err := t.buildDirectLocked(urls, headers); err == nil || fallback {
		return inputs, audioIdx, fallback, err
	} else {
		Diagf("传输搭建失败，换新直链再试: %v", err)
	}
	// 刷新直链再建一次；仍失败则如实返回。
	t.cachedURLs = nil
	t.cachedHeaders = nil
	if urls, headers, err = t.directURLsAndHeadersLocked(context.Background()); err != nil {
		return nil, 0, false, err
	}
	return t.buildDirectLocked(urls, headers)
}

// buildDirectLocked 用给定直链建上游与本机服务；调用方须持有 t.mu。
// headers 与 urls 一一对应，是每条直链必需的 HTTP 请求头（可为 nil）。
func (t *Transcoder) buildDirectLocked(urls []string, headers []map[string]string) (inputs []string, audioIdx int, fallback bool, err error) {
	for _, u := range urls {
		if isPlaylistURL(u) {
			return nil, len(urls) - 1, true, nil
		}
	}
	// key 必须按**原始直链集**计算（截断前）：它标识的是「这台传输对应哪次
	// 解析结果」。若用截断后的直链算，首次建（2 条）与后续重连（1 条）会
	// 得到不同 key，永远不匹配、永远重建——正是要修的那个 bug。
	key := urlsKey(urls)
	// 复用已建好的传输：判据是「同一组直链」，不能用
	// len(directUps) == len(urls) —— 音频降级后 directUps 只剩 1 个，与
	// 原始直链条数永远不等，于是电视端每次重连都重建整台上游：实测连续
	// 4 次重连每次重跑探测、每次又因音频 403 失败，电视端始终 0 字节。
	if t.directSrv != nil && t.directKey == key {
		return t.directInputsLocked(), len(t.directUps) - 1, false, nil
	}
	// 已知音频不可用（本会话内已确认 403）时只建视频一路，省掉一次注定
	// 失败的探测。
	if t.audioUnavailable && len(urls) > 1 {
		Diagf("音频此前已确认不可用，本次只建视频传输")
		urls = urls[:1]
		if len(headers) > 1 {
			headers = headers[:1]
		}
	}
	// 直链变化或首次建：重建上游与服务。
	// 多路探测并行（视频/音频各需 1 次 RTT 往返，串行直接翻倍）。
	t.closeDirectLocked()
	ups := make([]*Upstream, len(urls))
	uerrs := make([]error, len(urls))
	var wg sync.WaitGroup
	for i, u := range urls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var h map[string]string
			if i < len(headers) {
				h = headers[i]
			}
			var vs []resolvedVariant
			if i < len(t.cachedVariants) {
				vs = t.cachedVariants[i]
			}
			up, uerr := newUpstreamWithVariants(u, h, vs, t.opts)
			// 记录主链编码：候选可能换成别的分辨率/编码，之后要靠这里
			// 判断「实际在用的流」是否需要重算输出方案。
			if uerr == nil && up != nil && i < len(t.cachedStreamInfo) {
				si := t.cachedStreamInfo[i]
				up.SetStreamInfo(si.videoCodec, si.audioCodec, si.height)
			}
			ups[i], uerrs[i] = up, uerr
		}()
	}
	wg.Wait()
	for i, uerr := range uerrs {
		if uerr == nil {
			continue
		}
		// 音视频是两条独立直链、落在不同 CDN 节点上，某条节点不可达很常见
		// （B 站音频常落在只对特定 UA/Referer 放行的 upos 节点上，实测持续
		// 403）。音频失败时降级为「只播画面」——声音缺失远比整场投屏失败
		// 可接受，而且视频轨通常才是用户要看的。视频轨失败则无可降级。
		if i > 0 {
			Diagf("音频上游失败，本次降级为无声音播放: %v", uerr)
			if ups[i] != nil {
				_ = ups[i].Close()
			}
			ups = ups[:1]
			uerrs = uerrs[:1]
			t.audioUnavailable = true
			continue
		}
		for _, up := range ups {
			if up != nil {
				_ = up.Close()
			}
		}
		return nil, 0, false, fmt.Errorf("第%d路上游失败: %w", i, uerr)
	}
	ln, lerr := net.Listen("tcp", "127.0.0.1:0")
	if lerr != nil {
		for _, up := range ups {
			_ = up.Close()
		}
		return nil, 0, false, fmt.Errorf("启动本机传输服务失败: %w", lerr)
	}
	// 建好即预热头部 1MB（moov 索引区）：ffmpeg 首读命中缓存。
	// 只 warm 1MB：限流中的上游经不起 8 并发齐射，温和一点。
	for _, up := range ups {
		up.WarmHead(upstreamChunkSize)
	}
	mux := http.NewServeMux()
	mux.Handle("/v", ups[0])
	if len(ups) == 2 {
		mux.Handle("/a", ups[1])
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	t.directLn, t.directSrv, t.directUps = ln, srv, ups
	t.directKey = key
	t.directBase = "http://" + ln.Addr().String()
	go func() { _ = srv.Serve(ln) }()
	return t.directInputsLocked(), len(urls) - 1, false, nil
}

// newUpstreamWithVariants 在所有候选里挑一个真正可用的上游。
//
// 策略：主链与候选**并发探测**，取第一个成功者；失败的继续在后台探测，
// 一旦发现更优（更靠前）的候选可用就记录日志便于排查。
//
// 为什么并发而不是串行：实测 B 站节点约有半数直接 Connection refused，
// 串行探测每个失败要等满超时（每个 15 秒级别），用户投屏前要干等几十秒。
// 并发探测把「等待所有失败」变成「等第一个成功」，起播时间从数十秒降到
// 数秒。实测连续 6 次解析全落同一坏节点，串行重试完全无法自救。
func newUpstreamWithVariants(primary string, headers map[string]string, variants []resolvedVariant, opts Options) (*Upstream, error) {
	type candidate struct {
		url     string
		headers map[string]string
		label   string
	}
	cands := []candidate{{url: primary, headers: headers, label: "主链"}}
	for _, v := range variants {
		cands = append(cands, candidate{url: v.URL, headers: v.Headers, label: v.Codec})
	}
	if len(cands) == 1 {
		up, err := NewUpstreamWithHeaders(primary, opts, headers)
		if err != nil {
			return nil, err
		}
		// 探测通过不代表分片拉得到：B 站 PCDN 节点常在探测后立刻 EOF。
		// 变体为空，断流时只能靠重试。
		return up, nil
	}

	// 缓冲区足够大，保证所有 goroutine 都能写入而不泄漏。
	ch := make(chan probeResult, len(cands))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	for i, c := range cands {
		go func(i int, c candidate) {
			up, err := NewUpstreamWithHeaders(c.url, opts, c.headers)
			ch <- probeResult{idx: i, up: up, err: err}
		}(i, c)
	}

	var firstErr error
	for done := 0; done < len(cands); done++ {
		select {
		case <-ctx.Done():
			// 已经拿到可用上游，回收剩余结果里的成功者即可。
			continue
		case r := <-ch:
			if r.err != nil {
				if firstErr == nil {
					firstErr = r.err
				}
				continue
			}
			if r.idx > 0 {
				Diagf("已换用候选节点 %s host=%s（共 %d 个候选）",
					cands[r.idx].label, shortHost(cands[r.idx].url), len(cands))
			}
			// 其余候选挂为备用：播放中途断流时切换续拉。
			for j := r.idx + 1; j < len(cands); j++ {
				r.up.variants = append(r.up.variants, resolvedVariant{
					URL: cands[j].url, Headers: cands[j].headers,
				})
			}
			// 已经拿到能用的，立即返回；后台探测结果由 defer cancel 收尾。
			go drainResults(ch, done+1, len(cands))
			return r.up, nil
		}
	}
	if firstErr != nil {
		return nil, fmt.Errorf("全部 %d 个候选节点均不可达: %w", len(cands), firstErr)
	}
	return nil, errors.New("没有可用的上游候选")
}

// streamInfo 是一路直链的编码与分辨率。
type streamInfo struct {
	videoCodec string
	audioCodec string
	height     int
}

// probeResult 是一次候选探测的结果。
type probeResult struct {
	idx int
	up  *Upstream
	err error
}

// drainResults 收尾后台探测：把迟到成功者的上游关闭，避免缓存文件泄漏。
func drainResults(ch <-chan probeResult, done, total int) {
	for ; done < total; done++ {
		if r, ok := <-ch; ok && r.up != nil {
			_ = r.up.Close()
		}
	}
}

// urlsKey 把一组直链压成可比较的标识，用于判断传输能否复用。
// 直链很长（上千字符），这里取各条的长度与首尾片段即可唯一区分
// （同一次解析出的直链内容稳定，换直链时签名/expire 必然变化）。
func urlsKey(urls []string) string {
	var b strings.Builder
	for _, u := range urls {
		n := len(u)
		head, tail := u, u
		if n > 32 {
			head, tail = u[:16], u[n-16:]
		}
		fmt.Fprintf(&b, "%d|%s|%s;", n, head, tail)
	}
	return b.String()
}

// directInputsLocked 返回本机服务的输入地址；调用方须持有 t.mu 且服务已建好。
func (t *Transcoder) directInputsLocked() []string {
	inputs := []string{t.directBase + "/v"}
	if len(t.directUps) == 2 {
		inputs = append(inputs, t.directBase+"/a")
	}
	return inputs
}

// PrefetchDirect 预热 Go 传输（直链 + 上游探测 + 本机服务），让投屏点击时
// 就能发现解析/连通失败，而不是等电视拉流时才转圈。失败时返回错误，
// 由调用方展示给用户。管道模式不需要直链，直接返回 nil。
//
// 上游可能瞬时拒绝直链（如 googlevideo 限流时的 403）：失败后换一组新直链
// 最多重试 len(prefetchBackoffs) 次，每次等待递增（等待时释放锁）。
func (t *Transcoder) PrefetchDirect(ctx context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.srcURL == "" || t.pipe {
		return nil
	}
	var lastErr error
	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			backoff := prefetchBackoffs[attempt-1]
			t.mu.Unlock()
			select {
			case <-ctx.Done():
				t.mu.Lock()
				return ctx.Err()
			case <-time.After(backoff):
			}
			t.mu.Lock()
			// 换新直链：清缓存迫使 directURLsLocked 重新解析。
			t.cachedURLs = nil
		}
		urls, headers, err := t.directURLsAndHeadersLocked(ctx)
		if err != nil {
			lastErr = err
		} else if _, _, _, berr := t.buildDirectLocked(urls, headers); berr != nil {
			lastErr = berr
		} else {
			return nil
		}
		Diagf("传输预热第%d次失败: %v", attempt+1, lastErr)
		if attempt >= len(prefetchBackoffs) {
			return lastErr
		}
	}
}

// effectivePlanLocked 返回本次实际应使用的输出方案。
//
// plan 是投屏时按「yt-dlp 选中的那一条」算出来的；但传输层可能因该节点
// 不可达而换用其它候选（分辨率或编码不同），此时必须按**实际在用的流**
// 重算，否则会把设备解不了的编码硬塞过去（黑屏/花屏），或对已能直通的
// 流做多余转码（白耗 CPU、反而卡）。
// 调用方须持有 t.mu。
func (t *Transcoder) effectivePlanLocked() Plan {
	if t.srcURL == "" || len(t.directUps) == 0 {
		return t.plan // 本地文件/摄像头/管道模式：plan 与候选无关
	}
	vcodec, acodec, _ := t.directUps[0].CurrentStream()
	if vcodec == "" {
		return t.plan
	}
	actual := PlanForOnline(vcodec, acodec, t.caps)
	// 容器是投屏时按设备能力确定的决策，并且已经写进会话 MIME；重算只负责
	// 选择编码策略（是否 copy / 转码）。若把 FMP4 会话改成 MPEG-TS，响应头
	// 仍声明 video/mp4、码流却是 TS，电视端直接黑屏。
	actual.Container = t.plan.Container
	if actual.Mode != t.plan.Mode || actual.CopyVideo != t.plan.CopyVideo || actual.CopyAudio != t.plan.CopyAudio {
		Diagf("按实际流重算输出方案: %s→%s 编码=%s/%s", t.plan.Mode, actual.Mode, vcodec, acodec)
	}
	return actual
}

// outputArgs 构造输出直播流的 ffmpeg 参数。
//
// 关键性能考量：视频重编码是整条链路唯一的瓶颈（实测 1080p 约 2 倍、
// 4K 约 1.4 倍实时），而视频轨道复制（-c copy）可达 18–29 倍实时且画质无损。
// 因此只要源视频是设备可解码的编码（H.264），就一律复制直通；
// 音频按 plan 决定，不兼容时才重编码为 AAC（开销相对视频可忽略）。
// audioInput 是音频所在输入的序号：单输入（本地文件/旧链路）为 0，
// 在线双管道拉流时视频在 pipe:0、音频在 pipe:3 对应的第 1 个输入。
func outputArgs(plan Plan, audioInput int) []string {
	return append(codecArgs(plan, audioInput), containerArgs(plan.Container)...)
}

// codecArgs 构造输出流编解码相关的 ffmpeg 参数（不含容器封装与输出文件名）。
// 单独拆出的原因：容器参数以「-f mpegts pipe:1」（即输出文件名）结尾，
// ffmpeg 会忽略输出文件名之后出现的全部选项——摄像头直播的 GOP/CBR 等
// 额外编码参数必须插在它之前才能生效（实测被忽略过，见 cameraOutputArgs）。
func codecArgs(plan Plan, audioInput int) []string {
	audioTrack := 0
	if plan.AudioTrackIndex > 0 {
		audioTrack = plan.AudioTrackIndex
	}
	args := []string{"-map", "0:v:0", "-map", fmt.Sprintf("%d:a:%d?", audioInput, audioTrack), "-sn", "-dn"}

	if plan.CopyVideo {
		args = append(args, "-c:v", "copy")
	} else {
		args = append(args, selectVideoEncoderArgs()...)
	}

	if plan.CopyAudio {
		args = append(args, "-c:a", "copy")
	} else {
		args = append(args, "-c:a", "aac", "-b:a", "192k", "-ac", "2", "-ar", "48000")
	}

	return args
}

// selectVideoEncoderArgs 优先选用平台硬件加速编码器，未提供时平滑回退到 libx264 软编。
// 委托给跨平台硬件加速选择器 GetVideoEncoderArgs。
func selectVideoEncoderArgs() []string {
	return GetVideoEncoderArgs()
}

// hasVideoToolbox 检测本机 ffmpeg 是否支持 Apple VideoToolbox 硬件加速。
func hasVideoToolbox() bool {
	if runtime.GOOS != "darwin" {
		return false
	}
	enc := SelectVideoEncoder("darwin")
	return enc != nil && enc.Name == "h264_videotoolbox"
}

// containerArgs 返回目标容器的封装参数。
//
// MPEG-TS 是 DLNA 的通用基线，绝大多数设备都能直接播放；
// 碎片化 MP4 用于设备只声明支持 MP4、不支持 TS 的场景：
// frag_keyframe + empty_moov 让索引前置并按关键帧分片，
// 从而可以边生成边推流（普通 MP4 需要回写索引，无法流式输出）。
//
// 注入 -avoid_negative_ts make_zero 与 -fflags +genpts：校准时间戳从 0 起步，
// 消除源视频时间戳跳变引发的 Non-monotonous DTS 与电视端画面冻结；
// 对 TS 注入 -muxdelay 0 -muxpreload 0 实现低延迟平滑包流输出。
func containerArgs(container OutputContainer) []string {
	if container == ContainerFMP4 {
		return []string{
			"-movflags", "frag_keyframe+empty_moov+default_base_moof",
			"-avoid_negative_ts", "make_zero", "-fflags", "+genpts",
			"-f", "mp4", "pipe:1",
		}
	}
	return []string{
		"-avoid_negative_ts", "make_zero", "-fflags", "+genpts",
		"-muxdelay", "0", "-muxpreload", "0",
		"-f", "mpegts", "pipe:1",
	}
}

// launchLocked 启动 ffmpeg 并登记进程组；src/srcAudio 为管道模式的上游
// yt-dlp 进程（直链与本地模式为 nil），启动失败时一并回收。
//
// 每次调用产生独立的 stream，并把它记入 t.streams，使 Stop/RestartAt 能覆盖
// 全部并发拉流。返回的 cancel 只作用于本次的进程组。
// 调用方须持有 t.mu（StreamTo 持锁调用，launchLocked 内不得再加锁）。
func (t *Transcoder) launchLocked(cmd, src, srcAudio *exec.Cmd, w io.Writer, stderr *limitBuffer) (func(), <-chan struct{}, error) {
	cmd.Stdout = w
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		for _, c := range []*exec.Cmd{src, srcAudio} {
			if c != nil && c.Process != nil {
				_ = c.Process.Kill()
				_, _ = c.Process.Wait()
			}
		}
		return func() {}, nil, fmt.Errorf("启动 ffmpeg 失败: %w", err)
	}

	s := &stream{cmd: cmd, srcCmd: src, srcAudioCmd: srcAudio, stderr: stderr, done: make(chan struct{})}
	t.lastStderr = stderr
	if t.streams == nil {
		t.streams = map[*stream]struct{}{}
	}
	t.streams[s] = struct{}{}
	go func() {
		_ = cmd.Wait()
		close(s.done)
	}()

	cancel := func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		// 已经被 Stop/RestartAt 回收过就无需重复处理。
		if _, ok := t.streams[s]; !ok {
			return
		}
		t.stopStreamLocked(s)
	}
	return cancel, s.done, nil
}

// limitBuffer 截断保存进程 stderr，仅用于出错诊断。
type limitBuffer struct {
	buf []byte
}

func (b *limitBuffer) Write(p []byte) (int, error) {
	const max = 8 * 1024
	if room := max - len(b.buf); room > 0 {
		if len(p) > room {
			p = p[:room]
		}
		b.buf = append(b.buf, p...)
	}
	return len(p), nil
}

func (b *limitBuffer) String() string { return string(b.buf) }

func (b *limitBuffer) Len() int { return len(b.buf) }

// LastStderr 返回最近一次启动的转码进程 stderr 内容（诊断用，可能为空）。
// 并发拉流时以最后一次启动的为准，仅用于出错时打印线索。
func (t *Transcoder) LastStderr() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.lastStderr == nil {
		return ""
	}
	return t.lastStderr.String()
}
