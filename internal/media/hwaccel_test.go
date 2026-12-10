package media

import (
	"context"
	"testing"
	"time"
)

func TestGetCandidateEncodersForOS(t *testing.T) {
	darwinCands := GetCandidateEncodersForOS("darwin")
	if len(darwinCands) != 1 || darwinCands[0].Name != "h264_videotoolbox" {
		t.Fatalf("darwin 候选配置不符合预期: %+v", darwinCands)
	}

	winCands := GetCandidateEncodersForOS("windows")
	if len(winCands) < 4 {
		t.Fatalf("windows 候选配置数量过少: %d", len(winCands))
	}
	expectedWin := []string{"h264_nvenc", "h264_qsv", "h264_amf", "h264_mf"}
	for i, name := range expectedWin {
		if winCands[i].Name != name {
			t.Errorf("windows 候选顺序不一致: got %s, want %s", winCands[i].Name, name)
		}
	}

	linuxCands := GetCandidateEncodersForOS("linux")
	if len(linuxCands) < 3 {
		t.Fatalf("linux 候选配置数量过少: %d", len(linuxCands))
	}
	expectedLinux := []string{"h264_nvenc", "h264_qsv", "h264_vaapi"}
	for i, name := range expectedLinux {
		if linuxCands[i].Name != name {
			t.Errorf("linux 候选顺序不一致: got %s, want %s", linuxCands[i].Name, name)
		}
	}

	otherCands := GetCandidateEncodersForOS("freebsd")
	if len(otherCands) != 0 {
		t.Errorf("未知平台应返回 nil: %+v", otherCands)
	}
}

func TestSelectVideoEncoderWithMock(t *testing.T) {
	defer ResetHardwareEncoderCache()
	defer SetCustomEncoderProber(nil)

	// 1. Windows: nvenc 失败，qsv 成功
	ResetHardwareEncoderCache()
	SetCustomEncoderProber(func(ctx context.Context, ffmpegPath string, cfg *VideoEncoderConfig) bool {
		return cfg.Name == "h264_qsv"
	})
	enc := SelectVideoEncoder("windows")
	if enc.Name != "h264_qsv" {
		t.Errorf("Windows 预期选择 h264_qsv, 实际得到: %s", enc.Name)
	}

	// 2. 全部失败时降级到 libx264
	ResetHardwareEncoderCache()
	SetCustomEncoderProber(func(ctx context.Context, ffmpegPath string, cfg *VideoEncoderConfig) bool {
		return false
	})
	enc = SelectVideoEncoder("windows")
	if enc.Name != "libx264" {
		t.Errorf("所有硬件编码器失败时预期回退 libx264, 实际得到: %s", enc.Name)
	}

	// 3. Linux: nvenc 成功
	ResetHardwareEncoderCache()
	SetCustomEncoderProber(func(ctx context.Context, ffmpegPath string, cfg *VideoEncoderConfig) bool {
		return cfg.Name == "h264_nvenc"
	})
	enc = SelectVideoEncoder("linux")
	if enc.Name != "h264_nvenc" {
		t.Errorf("Linux 预期选择 h264_nvenc, 实际得到: %s", enc.Name)
	}

	// 4. Darwin: videotoolbox 成功
	ResetHardwareEncoderCache()
	SetCustomEncoderProber(func(ctx context.Context, ffmpegPath string, cfg *VideoEncoderConfig) bool {
		return cfg.Name == "h264_videotoolbox"
	})
	enc = SelectVideoEncoder("darwin")
	if enc.Name != "h264_videotoolbox" {
		t.Errorf("Darwin 预期选择 h264_videotoolbox, 实际得到: %s", enc.Name)
	}
}

// TestSelectVideoEncoderCachesPositive 硬件编码器一旦探测成功应长期复用，
// 不能每次起流都重新拉起 ffmpeg 探测。
func TestSelectVideoEncoderCachesPositive(t *testing.T) {
	ResetHardwareEncoderCache()
	defer SetCustomEncoderProber(nil)
	defer ResetHardwareEncoderCache()

	calls := 0
	SetCustomEncoderProber(func(ctx context.Context, ffmpegPath string, cfg *VideoEncoderConfig) bool {
		calls++
		return true
	})
	first := SelectVideoEncoder("darwin")
	second := SelectVideoEncoder("darwin")
	if calls != 1 {
		t.Fatalf("硬件编码器应缓存，探测次数 = %d，期望 1", calls)
	}
	if first == nil || first.Name != "h264_videotoolbox" || second == nil || second.Name != "h264_videotoolbox" {
		t.Fatalf("选择结果不符: first=%+v second=%+v", first, second)
	}
}

// TestSelectVideoEncoderRetriesNegative CPU 兜底只应缓存一个 TTL：用户后装
// ffmpeg / 接入 eGPU 后应能重新探测到硬件编码器。
func TestSelectVideoEncoderRetriesNegative(t *testing.T) {
	oldTTL := hwAccelNegativeTTL
	hwAccelNegativeTTL = 0
	defer func() {
		hwAccelNegativeTTL = oldTTL
		ResetHardwareEncoderCache()
		SetCustomEncoderProber(nil)
	}()

	calls := 0
	pass := false
	SetCustomEncoderProber(func(ctx context.Context, ffmpegPath string, cfg *VideoEncoderConfig) bool {
		calls++
		return pass
	})
	if enc := SelectVideoEncoder("darwin"); enc == nil || enc.Name != cpuEncoderName {
		t.Fatalf("首次探测失败应回退 CPU，实得 %+v", enc)
	}
	pass = true
	if enc := SelectVideoEncoder("darwin"); enc == nil || enc.Name != "h264_videotoolbox" {
		t.Fatalf("负缓存过期后应重新探测到硬件编码器，实得 %+v", enc)
	}
	if calls != 2 {
		t.Fatalf("探测次数 = %d，期望 2（负缓存过期后重试）", calls)
	}
}

// TestSelectVideoEncoderProbeWithoutHardwareLock 探测期间不能持有 hwMu：
// 旧实现持锁调用探测回调，回调里访问 hwMu 会死锁。
func TestSelectVideoEncoderProbeWithoutHardwareLock(t *testing.T) {
	ResetHardwareEncoderCache()
	defer SetCustomEncoderProber(nil)
	defer ResetHardwareEncoderCache()

	SetCustomEncoderProber(func(ctx context.Context, ffmpegPath string, cfg *VideoEncoderConfig) bool {
		ResetHardwareEncoderCache() // 需要 hwMu；旧实现此处死锁
		return true
	})
	done := make(chan struct{})
	go func() {
		_ = SelectVideoEncoder("darwin")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("探测期间持有 hwMu，导致 ResetHardwareEncoderCache 死锁")
	}
}

func TestHwaccelDecoderArgs(t *testing.T) {
	args := HwaccelDecoderArgs()
	if len(args) != 2 || args[0] != "-hwaccel" || args[1] != "auto" {
		t.Fatalf("HwaccelDecoderArgs 返回异常: %v", args)
	}
}

func TestGetVideoEncoderArgs(t *testing.T) {
	defer ResetHardwareEncoderCache()
	defer SetCustomEncoderProber(nil)

	ResetHardwareEncoderCache()
	SetCustomEncoderProber(func(ctx context.Context, ffmpegPath string, cfg *VideoEncoderConfig) bool {
		return false // 强制回退软编测试参数
	})
	args := GetVideoEncoderArgs()
	if !containsAll(args, []string{"-c:v", "libx264", "-g", "60", "-pix_fmt", "yuv420p"}) {
		t.Errorf("GetVideoEncoderArgs 参数缺失核心字段: %v", args)
	}
}
