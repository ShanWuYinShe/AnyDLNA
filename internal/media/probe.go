// Package media 负责把任意本地视频变成 DLNA 设备可拉取的 HTTP 流：
// 兼容的文件直接供原始字节（支持 Range 拖动），不兼容的用 ffmpeg 实时转码为 MPEG-TS。
package media

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Info 是本地文件探测得到的媒体关键信息。
type Info struct {
	// Path 是媒体文件路径（仅本地文件有值）。
	Path        string  `json:"path"`
	Container   string  `json:"container"`
	VideoCodec  string  `json:"video_codec"`
	AudioCodec  string  `json:"audio_codec"`
	Width       int     `json:"width"`
	Height      int     `json:"height"`
	DurationSec float64 `json:"duration_sec"`
	SizeBytes   int64   `json:"size_bytes"`
	Title       string  `json:"title"` // 不含扩展名的文件名
	// PixFmt 是视频像素格式（如 yuv420p、yuv420p10le）。
	// 10-bit 内容（Hi10P 等）电视普遍无法解码，必须排除在换封装之外。
	PixFmt string `json:"pix_fmt"`
	// FastStart 表示 MP4/MOV 的索引（moov）位于媒体数据（mdat）之前。
	// 只有这样才能边下边播；索引在末尾时播放器需下载完整个文件才能起播，
	// 表现为电视长时间黑屏不播（实测 90 秒内进度始终为 0）。
	// 非 MP4 容器恒为 true（不适用该限制）。
	FastStart bool `json:"fast_start"`
	// SubtitlePath 是同目录下匹配到的外挂字幕文件路径（如有）。
	SubtitlePath string `json:"subtitle_path"`
}

// HasFFmpeg 报告 ffmpeg 是否可用（含自带目录与常见安装目录，见 ResolveTool）。
// 本地换封装与转码都需要它；文件探测已是 Go 原生，不再需要 ffprobe。
func HasFFmpeg() bool {
	_, ok := ResolveTool("ffmpeg")
	return ok
}

// Probe 用 Go 原生解析探测本地媒体文件（MP4/MOV 与 MKV/WebM），
// 不再依赖 ffprobe。未知容器返回无编码的保守结果（调用方判为转码），
// 文件不可读才返回错误。
// 若未找到外挂字幕且 ffmpeg 可用，尝试提取内嵌文本字幕。
func Probe(ctx context.Context, path string) (*Info, error) {
	info, err := goProbeFile(path)
	if err != nil {
		return nil, err
	}
	if info.SubtitlePath == "" && HasFFmpeg() {
		// 探测流信息与真正提取字幕各有自己的超时（3s/10s），父 ctx 需要
		// 覆盖两者，否则提取刚开始就被取消，表现为「内嵌字幕时有时无」。
		subCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		if sub, err := ExtractEmbeddedSubtitle(subCtx, path); err == nil && sub != "" {
			info.SubtitlePath = sub
		}
		cancel()
	}
	return info, nil
}

// probeCacheTTL 是探测结果缓存的存活时间：覆盖「选择视频 → 点投屏」的
// 操作间隔，又不至于在文件被替换后长期使用旧结果。
const probeCacheTTL = 30 * time.Second

type probeCacheEntry struct {
	info  Info
	size  int64
	mtime time.Time
	at    time.Time
}

var (
	probeCacheMu sync.Mutex
	probeCache   = map[string]probeCacheEntry{}
)

// CachedProbe 复用同一文件（路径+大小+修改时间一致）在 probeCacheTTL 内的
// 探测结果：界面「选择视频」已探测过一次，点投屏时再探一次纯属重复。
// 文件被替换（大小或修改时间变化）时立即重新探测，不使用过期数据。
func CachedProbe(ctx context.Context, path string) (*Info, error) {
	return cachedProbe(ctx, path, Probe)
}

func cachedProbe(ctx context.Context, path string, probe func(context.Context, string) (*Info, error)) (*Info, error) {
	key := filepath.Clean(path)
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	probeCacheMu.Lock()
	e, ok := probeCache[key]
	probeCacheMu.Unlock()
	if ok && e.size == st.Size() && e.mtime.Equal(st.ModTime()) && now.Sub(e.at) < probeCacheTTL {
		info := e.info
		return &info, nil
	}
	info, err := probe(ctx, path)
	if err != nil {
		return nil, err
	}
	probeCacheMu.Lock()
	probeCache[key] = probeCacheEntry{info: *info, size: st.Size(), mtime: st.ModTime(), at: now}
	probeCacheMu.Unlock()
	return info, nil
}

// OutputMode 描述一路投屏流的输出方式。
type OutputMode string

const (
	// OutputDirect 直接投递原文件字节：设备可原生解码该容器，且支持 HTTP Range 拖动。
	OutputDirect OutputMode = "direct"
	// OutputRemux 仅把已有轨道重新封装进目标容器，不重编码视频。
	// 无损且几乎不占 CPU（实测 18–29 倍实时），是有 H.264 源时的首选。
	OutputRemux OutputMode = "remux"
	// OutputTranscode 完整转码为 H.264/AAC：兼容性最好但开销最高
	// （实测 1080p 约 2 倍、4K 约 1.4 倍实时），仅在前两者不可行时使用。
	OutputTranscode OutputMode = "transcode"
)

// OutputContainer 是封装输出的目标容器。
type OutputContainer string

const (
	// ContainerMPEGTS 是 DLNA 渲染设备的通用基线容器，几乎所有设备都支持。
	ContainerMPEGTS OutputContainer = "mpegts"
	// ContainerFMP4 是碎片化 MP4：可流式写出，且部分设备只声明支持 MP4 而不支持 TS。
	ContainerFMP4 OutputContainer = "mp4"
)

// MIME 返回该容器对应的媒体类型。
func (c OutputContainer) MIME() string {
	if c == ContainerFMP4 {
		return "video/mp4"
	}
	return "video/mp2t"
}

// DeviceCapabilities 是投屏目标通过 ConnectionManager 声明的接收能力。
// 由调用方从 dlna 层转换而来，media 层不直接依赖 dlna 包。
type DeviceCapabilities struct {
	// Queried 表示是否成功查询到设备能力。
	// 设备未提供 ConnectionManager 服务或查询失败时为 false，
	// 此时一律回退到保守策略（MPEG-TS）。
	Queried bool
	// MIMEs 是设备声明支持的媒体类型（已归一化为小写）。
	MIMEs []string
	// SupportsHEVC 表示设备是否声明支持 HEVC/H.265 硬件视频解码。
	SupportsHEVC bool
	// SupportsAC3 表示设备是否声明支持 AC3/Dolby 音频解码。
	SupportsAC3 bool
}

// Supports 报告设备是否声明支持给定 MIME 类型。
// 未查询到能力时返回 false，调用方据此回退到保守策略。
//
// c.MIMEs 由调用方（app 层）从 dlna 包的解析结果转换而来，已是归一化写法；
// 这里只做大小写无关的精确比较，别名归一化由 dlna 包统一负责，避免两处规则漂移。
func (c DeviceCapabilities) Supports(mime string) bool {
	if !c.Queried {
		return false
	}
	want := canonicalMIME(mime)
	for _, m := range c.MIMEs {
		if canonicalMIME(m) == want {
			return true
		}
	}
	return false
}

// canonicalMIME 把 MIME 归一化为可比较形式（小写、去参数与空白）。
func canonicalMIME(mime string) string {
	mime = strings.ToLower(strings.TrimSpace(mime))
	if i := strings.IndexByte(mime, ';'); i >= 0 {
		mime = mime[:i]
	}
	return strings.TrimSpace(mime)
}

// outputContainerFor 选择设备支持的输出容器：优先 MPEG-TS（通用基线），
// 设备明确不支持 TS 但支持 MP4 时改用碎片化 MP4。
func outputContainerFor(caps DeviceCapabilities) OutputContainer {
	if caps.Queried && !caps.Supports(ContainerMPEGTS.MIME()) && caps.Supports(ContainerFMP4.MIME()) {
		return ContainerFMP4
	}
	return ContainerMPEGTS
}

// Plan 描述一路投屏应如何输出。
type Plan struct {
	Mode            OutputMode
	Container       OutputContainer // 封装输出的目标容器（直出时无意义）
	CopyVideo       bool            // 视频轨道直接复制（不重编码）
	CopyAudio       bool            // 音频轨道直接复制（不重编码）
	AudioTrackIndex int             // 选用的音频流相对索引（0 为默认首轨）
	// DirectMIME 是直出时使用的媒体类型。
	DirectMIME string
}

// IsDirect 报告是否以原文件直出（支持 Range 拖动）。
func (p Plan) IsDirect() bool { return p.Mode == OutputDirect }

// NeedsVideoEncode 报告是否需要重编码视频，即真正的性能瓶颈所在。
func (p Plan) NeedsVideoEncode() bool { return !p.CopyVideo }

// OutputMIME 返回该输出方案下电视端应看到的媒体类型。
func (p Plan) OutputMIME() string {
	if p.Mode == OutputDirect {
		if p.DirectMIME != "" {
			return p.DirectMIME
		}
		return "application/octet-stream"
	}
	return p.Container.MIME()
}

// PlanForLocal 依据探测结果与设备能力决定本地文件的输出方式。
// caps 为零值（未查询到能力）时回退到保守策略。
func PlanForLocal(info *Info, caps DeviceCapabilities) Plan {
	if info == nil {
		return Plan{Mode: OutputTranscode, Container: ContainerMPEGTS}
	}
	return planFor(planInput{
		container:   info.Container,
		videoCodec:  info.VideoCodec,
		audioCodec:  info.AudioCodec,
		pixFmt:      info.PixFmt,
		fastStart:   info.FastStart,
		sourceMIME:  MimeTypeFor(info.Path),
		allowDirect: true,
	}, caps)
}

// PlanForOnline 依据 yt-dlp 选中的编码与设备能力决定在线视频的输出方式。
// 在线源需经管道送入 ffmpeg，无法原文件直出，因此只在换封装与转码之间选择。
func PlanForOnline(videoCodec, audioCodec string, caps DeviceCapabilities) Plan {
	return planFor(planInput{
		videoCodec: videoCodec,
		audioCodec: audioCodec,
		// 在线源的管道输出无法做 faststart 检查，走换封装或转码即可。
		fastStart: true,
	}, caps)
}

// PlanForCamera 返回摄像头实时采集的输出方案：原始采集帧没有已编码轨道
// 可复制，始终完整转码；容器按设备能力在 MPEG-TS / 碎片化 MP4 间选择。
func PlanForCamera(caps DeviceCapabilities) Plan {
	return Plan{Mode: OutputTranscode, Container: outputContainerFor(caps)}
}

// planInput 汇总决策所需的全部输入。
type planInput struct {
	container   string // 源容器（本地文件）
	videoCodec  string
	audioCodec  string
	pixFmt      string
	fastStart   bool
	sourceMIME  string // 源文件的媒体类型（用于向设备协商直出）
	allowDirect bool   // 是否允许原文件直出（仅本地文件）
}

// planFor 是两种来源共用的决策逻辑。
//
// 决策顺序（能不解码就不解码）：
//  1. 视频编码判断：H.264 8-bit 为通用基线；设备明确支持 HEVC 时，HEVC 也可直通。其余编码必须转码。
//  2. 设备明确声明支持源容器，且音频可直通：投原文件（零开销，还能拖进度）。
//     MP4 额外要求 faststart，否则设备要下载完整个文件才能起播。
//  3. 否则换封装：视频无损直通，音频按需转码。
func planFor(in planInput, caps DeviceCapabilities) Plan {
	out := outputContainerFor(caps)

	normV := normalizeCodec(in.videoCodec)
	normA := normalizeCodec(in.audioCodec)

	isH264V := isH264(normV)
	isHEVCV := isHEVC(normV)

	// 视频编码判断：H.264 8-bit 为通用基线；设备明确支持 HEVC 时，HEVC 也可直通。
	// 10-bit H.264（Hi10P）设备普遍无法硬解，需转码；HEVC 10-bit 现代 4K 电视普遍原生支持。
	supportsVideo := false
	if isH264V && !isHighBitDepth(in.pixFmt) {
		supportsVideo = true
	} else if isHEVCV && caps.SupportsHEVC {
		supportsVideo = true
	}

	if !supportsVideo {
		return Plan{Mode: OutputTranscode, Container: out}
	}

	// 音频能否直通（AAC 始终可直通；MPEG-TS 下若设备支持 AC3/MP3 也可直通）
	copyAudio := isAudioCopyable(normA, out, caps)

	// 设备声明支持源容器，且音频能直通：直接投原文件，无需任何处理。
	if in.allowDirect && copyAudio && in.sourceMIME != "" && caps.Supports(in.sourceMIME) {
		// MP4/MOV 只有在 faststart 时才能边下边播。
		// 非 faststart 时退回换封装——顺带把索引前置，解决起播等待。
		if !isMP4Container(in.container) || in.fastStart {
			return Plan{
				Mode:       OutputDirect,
				CopyVideo:  true,
				CopyAudio:  true,
				DirectMIME: in.sourceMIME,
			}
		}
	}

	// 换封装：视频无损直通，音频按需转码。
	return Plan{Mode: OutputRemux, Container: out, CopyVideo: true, CopyAudio: copyAudio}
}

// isHEVC 报告编码是否为 HEVC/H.265。
func isHEVC(codec string) bool {
	return codec == "hevc" || codec == "h265" || strings.HasPrefix(codec, "hev1") || strings.HasPrefix(codec, "hvc1")
}

// isAudioCopyable 报告音频在目标容器与设备能力下能否免转码直通。
func isAudioCopyable(codec string, container OutputContainer, caps DeviceCapabilities) bool {
	if isAAC(codec) {
		return true
	}
	if container == ContainerMPEGTS {
		if codec == "mp3" {
			return true
		}
		if (codec == "ac3" || codec == "eac3") && caps.SupportsAC3 {
			return true
		}
	}
	return false
}

// normalizeCodec 归一化 ffprobe / yt-dlp 给出的编码名。
func normalizeCodec(codec string) string {
	return strings.ToLower(strings.TrimSpace(codec))
}

// isH264 报告编码是否为 H.264；ffprobe 用 "h264"，yt-dlp 用 "avc1.640028" 这类写法。
func isH264(codec string) bool {
	return codec == "h264" || strings.HasPrefix(codec, "avc1")
}

// isAAC 报告编码是否为 AAC。
// mp4a.40.* 表示 MPEG-4 音频；其中 mp4a.40.34（以及 mp4a.69/6b）实为 MP3，
// 不能当作 AAC 直接复制进 MPEG-TS。
func isAAC(codec string) bool {
	if codec == "aac" {
		return true
	}
	if !strings.HasPrefix(codec, "mp4a.40.") {
		return false
	}
	objectType := strings.TrimPrefix(codec, "mp4a.40.")
	// 只取对象类型编号，忽略可能存在的后续字段。
	if i := strings.IndexByte(objectType, '.'); i >= 0 {
		objectType = objectType[:i]
	}
	return objectType != "34" // 34 = MP3
}

// isMP4Container 报告容器是否可由电视直接解码原文件。
func isMP4Container(container string) bool {
	container = strings.ToLower(container)
	return strings.Contains(container, "mp4") || strings.Contains(container, "mov")
}

// isHighBitDepth 报告像素格式是否为高比特深度（9/10/12/16-bit）。
// 这类内容（典型为动漫的 Hi10P）绝大多数电视无法解码，必须重编码。
// pixFmt 为空（探测未提供，或在线源无此信息）时按 8-bit 处理，
// 避免把信息缺失误判成不支持。
//
// 注意不能简单匹配 "10"/"12" 等子串：nv12 是 8-bit 格式却含 "12"，
// 因此这里只匹配 ffmpeg 像素格式命名中的规范后缀与已知的 10-bit 格式。
func isHighBitDepth(pixFmt string) bool {
	pixFmt = normalizeCodec(pixFmt)
	if pixFmt == "" {
		return false
	}
	// 高比特深度在 ffmpeg 命名中体现为 le/be 后缀（如 yuv420p10le）。
	if strings.HasSuffix(pixFmt, "le") || strings.HasSuffix(pixFmt, "be") {
		return true
	}
	// 已知的显式高比特深度格式。
	switch pixFmt {
	case "p010", "p012", "p016", "xyz12le", "xyz12be":
		return true
	}
	return false
}
