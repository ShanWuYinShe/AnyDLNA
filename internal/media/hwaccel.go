package media

import (
	"context"
	"os/exec"
	"runtime"
	"sync"
	"time"
)

// VideoEncoderConfig 描述一种视频编码器及其参数配置与可用性探测参数。
type VideoEncoderConfig struct {
	Name      string   // 编码器名称（如 "h264_videotoolbox", "h264_nvenc"）
	Args      []string // 实际转码时注入的完整视频编码与码率参数
	ProbeArgs []string // 用于快速测试编码器是否能在本机硬件上正常初始化的最小测试参数
}

const cpuEncoderName = "libx264"

// hwAccelNegativeTTL 是「未探测到硬件编码器」的负缓存有效期。用户可能
// 之后才安装/解锁 ffmpeg 或接入 eGPU，永久缓存会让应用一直用软编。
var hwAccelNegativeTTL = 10 * time.Minute

var (
	hwMu            sync.Mutex
	hwProbeMu       sync.Mutex // 串行化真实探测，探测期间不持有 hwMu
	cachedEncoder   *VideoEncoderConfig
	encoderSelected bool
	encoderProbedAt time.Time

	// customEncoderProber 供单测注入 mock 探测逻辑；为 nil 时执行真实的 probeEncoderCmd
	customEncoderProber func(ctx context.Context, ffmpegPath string, cfg *VideoEncoderConfig) bool
)

// ResetHardwareEncoderCache 重置编码器缓存（供单测使用）。
func ResetHardwareEncoderCache() {
	hwMu.Lock()
	defer hwMu.Unlock()
	cachedEncoder = nil
	encoderSelected = false
	encoderProbedAt = time.Time{}
}

// SetCustomEncoderProber 设置自定义编码器探测器（供单测使用）。
func SetCustomEncoderProber(prober func(ctx context.Context, ffmpegPath string, cfg *VideoEncoderConfig) bool) {
	hwMu.Lock()
	defer hwMu.Unlock()
	customEncoderProber = prober
	cachedEncoder = nil
	encoderSelected = false
	encoderProbedAt = time.Time{}
}

// DefaultCPUEncoderConfig 返回通用的 CPU 软编配置（libx264），在没有硬件加速或自检失败时兜底。
func DefaultCPUEncoderConfig() *VideoEncoderConfig {
	return &VideoEncoderConfig{
		Name: cpuEncoderName,
		Args: []string{
			"-c:v", "libx264", "-preset", "veryfast", "-crf", "23",
			"-maxrate", "4M", "-bufsize", "8M",
			"-g", "60",
			"-pix_fmt", "yuv420p",
		},
		ProbeArgs: []string{"-c:v", "libx264"},
	}
}

// GetCandidateEncodersForOS 返回指定操作系统下按推荐优先级排列的硬件加速编码器候选列表。
func GetCandidateEncodersForOS(goos string) []*VideoEncoderConfig {
	switch goos {
	case "darwin":
		return []*VideoEncoderConfig{
			{
				Name: "h264_videotoolbox",
				Args: []string{
					"-c:v", "h264_videotoolbox",
					"-b:v", "6M", "-maxrate", "10M", "-bufsize", "12M",
					"-g", "60",
					"-pix_fmt", "yuv420p",
				},
				ProbeArgs: []string{"-c:v", "h264_videotoolbox"},
			},
		}
	case "windows":
		return []*VideoEncoderConfig{
			// 1. NVIDIA NVENC (GeForce / Quadro / Tesla)
			{
				Name: "h264_nvenc",
				Args: []string{
					"-c:v", "h264_nvenc",
					"-preset", "p4", "-tune", "ll", "-rc", "vbr", "-cq", "23",
					"-b:v", "6M", "-maxrate", "10M", "-bufsize", "12M",
					"-g", "60",
					"-pix_fmt", "yuv420p",
				},
				ProbeArgs: []string{"-c:v", "h264_nvenc"},
			},
			// 2. Intel QuickSync Video (Core / Xeon iGPU)
			{
				Name: "h264_qsv",
				Args: []string{
					"-c:v", "h264_qsv",
					"-preset", "veryfast", "-global_quality", "23",
					"-b:v", "6M", "-maxrate", "10M", "-bufsize", "12M",
					"-g", "60",
					"-pix_fmt", "yuv420p",
				},
				ProbeArgs: []string{"-c:v", "h264_qsv"},
			},
			// 3. AMD AMF (Radeon GPU / APU)
			{
				Name: "h264_amf",
				Args: []string{
					"-c:v", "h264_amf",
					"-quality", "speed", "-rc", "cbr",
					"-b:v", "6M", "-maxrate", "10M", "-bufsize", "12M",
					"-g", "60",
					"-pix_fmt", "yuv420p",
				},
				ProbeArgs: []string{"-c:v", "h264_amf"},
			},
			// 4. Windows Media Foundation (Direct3D 11 / Media Foundation)
			{
				Name: "h264_mf",
				Args: []string{
					"-c:v", "h264_mf",
					"-b:v", "6M", "-maxrate", "10M", "-bufsize", "12M",
					"-g", "60",
					"-pix_fmt", "yuv420p",
				},
				ProbeArgs: []string{"-c:v", "h264_mf"},
			},
		}
	case "linux":
		return []*VideoEncoderConfig{
			// 1. NVIDIA NVENC (Linux 闭源驱动下广泛使用)
			{
				Name: "h264_nvenc",
				Args: []string{
					"-c:v", "h264_nvenc",
					"-preset", "p4", "-tune", "ll", "-rc", "vbr", "-cq", "23",
					"-b:v", "6M", "-maxrate", "10M", "-bufsize", "12M",
					"-g", "60",
					"-pix_fmt", "yuv420p",
				},
				ProbeArgs: []string{"-c:v", "h264_nvenc"},
			},
			// 2. Intel QuickSync (QSV)
			{
				Name: "h264_qsv",
				Args: []string{
					"-c:v", "h264_qsv",
					"-preset", "veryfast", "-global_quality", "23",
					"-b:v", "6M", "-maxrate", "10M", "-bufsize", "12M",
					"-g", "60",
					"-pix_fmt", "yuv420p",
				},
				ProbeArgs: []string{"-c:v", "h264_qsv"},
			},
			// 3. VA-API (Intel/AMD 开源核显与显卡)
			{
				Name: "h264_vaapi",
				Args: []string{
					"-c:v", "h264_vaapi",
					"-b:v", "6M", "-maxrate", "10M", "-bufsize", "12M",
					"-g", "60",
				},
				ProbeArgs: []string{"-c:v", "h264_vaapi"},
			},
		}
	default:
		return nil
	}
}

// probeEncoderCmd 实际执行短帧测试，验证编码器是否能在本机硬件上正常编码。
func probeEncoderCmd(ctx context.Context, ffmpegPath string, cfg *VideoEncoderConfig) bool {
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	// 使用 lavfi 生成极小虚拟帧 (64x64, 0.04秒，约1-2帧)，测试硬件上下文创建与帧编码
	args := []string{
		"-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "nullsrc=s=64x64:d=0.04",
	}
	args = append(args, cfg.ProbeArgs...)
	args = append(args, "-f", "null", "-")

	cmd := exec.CommandContext(probeCtx, ffmpegPath, args...)
	return cmd.Run() == nil
}

// SelectVideoEncoder 探测并返回最适合当前系统的视频编码器配置。
// 检测结果在进程生命周期内缓存，避免每次投屏重复探测引起延迟。
func SelectVideoEncoder(goos string) *VideoEncoderConfig {
	if enc := cachedVideoEncoder(); enc != nil {
		return enc
	}

	// 探测会拉起 ffmpeg（每个候选一次），不能持 hwMu：否则并发的日志/
	// 状态读取会被阻塞，探测内部的回调再访问 hwMu 还会死锁。
	hwProbeMu.Lock()
	defer hwProbeMu.Unlock()

	// 等锁期间可能已被其它 goroutine 探好。
	if enc := cachedVideoEncoder(); enc != nil {
		return enc
	}
	enc := probeVideoEncoder(goos)

	hwMu.Lock()
	cachedEncoder = enc
	encoderSelected = true
	encoderProbedAt = time.Now()
	hwMu.Unlock()
	return enc
}

// cachedVideoEncoder 返回仍有效的缓存：硬件编码器选中后永久有效；CPU
// 兜底只在负缓存 TTL 内有效，过期后重新探测。
func cachedVideoEncoder() *VideoEncoderConfig {
	hwMu.Lock()
	defer hwMu.Unlock()
	if !encoderSelected {
		return nil
	}
	if cachedEncoder != nil && cachedEncoder.Name != cpuEncoderName {
		return cachedEncoder
	}
	if time.Since(encoderProbedAt) < hwAccelNegativeTTL {
		return cachedEncoder
	}
	return nil
}

// probeVideoEncoder 依次探测候选硬件编码器；调用方须持有 hwProbeMu。
func probeVideoEncoder(goos string) *VideoEncoderConfig {
	hwMu.Lock()
	prober := customEncoderProber
	hwMu.Unlock()

	ffmpegPath, ok := ResolveTool("ffmpeg")
	if !ok && prober == nil {
		Diagf("未找到 ffmpeg，暂用 CPU 软件编码 (%s)", cpuEncoderName)
		return DefaultCPUEncoderConfig()
	}

	candidates := GetCandidateEncodersForOS(goos)
	ctx := context.Background()
	for _, cand := range candidates {
		var passed bool
		if prober != nil {
			passed = prober(ctx, ffmpegPath, cand)
		} else {
			passed = probeEncoderCmd(ctx, ffmpegPath, cand)
		}
		if passed {
			Diagf("启用硬件加速转码: %s", cand.Name)
			return cand
		}
	}

	Diagf("未检测到可用硬件加速编码器，回退至 CPU 软件编码 (%s)", cpuEncoderName)
	return DefaultCPUEncoderConfig()
}

// GetVideoEncoderArgs 返回当前最佳视频编码参数列表（硬件加速优先，安全降级软解软编）。
// 设置 -g 60 确保每 2 秒至少一个关键帧，电视端起播与跳转（Seek）后无需长时间等待 IDR 帧即可解码画面。
func GetVideoEncoderArgs() []string {
	enc := SelectVideoEncoder(runtime.GOOS)
	if enc == nil {
		return DefaultCPUEncoderConfig().Args
	}
	return enc.Args
}

// HwaccelDecoderArgs 返回输入端自适应硬件加速解码参数。
// 在视频需要转码（非 -c:v copy）时置于 ffmpeg 输入参数 -i 之前。
// ffmpeg 的 -hwaccel auto 会在 GPU 硬件及驱动支持当前视频源封装与像素格式时自动激活硬件解码；
// 若不支持或遇到特殊流，自动无缝降级为 CPU 软件解码，安全可靠。
func HwaccelDecoderArgs() []string {
	return []string{"-hwaccel", "auto"}
}
