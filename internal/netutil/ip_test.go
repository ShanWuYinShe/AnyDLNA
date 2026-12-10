package netutil

import (
	"net"
	"testing"
)

// TestLANIP 校验 LANIP 的返回值契约。
//
// LANIP 没有入参：它对 8.8.8.8:80 发起 UDP 拨接（UDP 不会实际发包，离线
// 安全，只需路由表可用），由内核选择默认路由出口地址并返回。因此「正常值 /
// 边界值」体现为对返回值的约束，而非输入用例：
//   - 成功时：非空串、可被 net.ParseIP 解析、是 IPv4 而非 IPv6（拨的是
//     IPv4 字面量，IPv6 即违背函数语义）、不是未指定/回环地址（否则局域网
//     设备不可达，等于返回了无效地址）；
//   - 失败时：地址必须为空串，供调用方据 err 判定，不允许半有效返回值。
func TestLANIP(t *testing.T) {
	got, err := LANIP()
	if err != nil {
		// 失败契约：出错时地址必须为空串。
		if got != "" {
			t.Fatalf("LANIP() error = %v 时返回了非空地址 %q，应为空串", err, got)
		}
		// 完全断网（无任何对外路由）的环境该函数必然失败：跳过而非失败，
		// 保持默认套件离线可运行；有常规网络时以下断言全部真实执行。
		t.Skipf("本机无可用对外路由（UDP 拨接失败: %v），跳过成功路径断言", err)
	}

	ip := net.ParseIP(got)
	tests := []struct {
		name string
		ok   bool
	}{
		{"非空串", got != ""},
		{"是合法 IP 文本", ip != nil},
		{"是 IPv4 而非 IPv6", ip != nil && ip.To4() != nil},
		{"不是未指定地址（0.0.0.0）", ip != nil && !ip.IsUnspecified()},
		{"不是回环地址", ip != nil && !ip.IsLoopback()},
	}
	for _, tt := range tests {
		if !tt.ok {
			t.Errorf("LANIP() = %q，不满足约束：%s", got, tt.name)
		}
	}
}

// TestLANIPFor 校验针对目标地址选择 IP 的逻辑。
func TestLANIPFor(t *testing.T) {
	defaultIP, err := LANIP()
	if err != nil {
		t.Skip("无可用网络，跳过")
	}

	// 空主机应回退默认 LANIP
	ipEmpty, err := LANIPFor("")
	if err != nil || ipEmpty != defaultIP {
		t.Errorf("LANIPFor(\"\") = %q, err = %v; 期望 %q", ipEmpty, err, defaultIP)
	}

	// 拨 8.8.8.8 也应得到合法非回环 IP
	ipPublic, err := LANIPFor("8.8.8.8:8080")
	if err != nil || ipPublic == "" {
		t.Errorf("LANIPFor(\"8.8.8.8:8080\") 失败: %v", err)
	}

	// 回环地址应被检测并回退为默认局域网 IP
	ipLoopback, err := LANIPFor("127.0.0.1")
	if err != nil || ipLoopback != defaultIP {
		t.Errorf("LANIPFor(\"127.0.0.1\") = %q; 期望回退到默认 %q", ipLoopback, defaultIP)
	}
}

// TestIsTunnelLikeIP 隧道/代理虚拟网段判定：这些地址不能下发给电视。
func TestIsTunnelLikeIP(t *testing.T) {
	cases := []struct {
		ip   string
		want bool
	}{
		{"198.18.0.1", true}, // Clash/Surge fake-IP
		{"198.19.255.255", true},
		{"198.20.0.1", false},  // 不在 198.18/15
		{"100.64.0.1", true},   // CGNAT
		{"100.100.1.1", true},  // Tailscale 常用
		{"100.128.0.1", false}, // 不在 100.64/10
		{"192.168.1.10", false},
		{"8.8.8.8", false},
	}
	for _, c := range cases {
		if got := isTunnelLikeIP(net.ParseIP(c.ip)); got != c.want {
			t.Errorf("isTunnelLikeIP(%s) = %v，期望 %v", c.ip, got, c.want)
		}
	}
}

// TestIsVirtualInterface 虚拟网卡命名识别（仅影响排序，不排除）。
func TestIsVirtualInterface(t *testing.T) {
	for _, name := range []string{"utun3", "tun0", "wg0", "tailscale0", "docker0", "veth12a", "br-abc", "vmnet8", "vboxnet0"} {
		if !isVirtualInterface(name) {
			t.Errorf("%s 应识别为虚拟网卡", name)
		}
	}
	for _, name := range []string{"en0", "eth0", "wlan0", "en1"} {
		if isVirtualInterface(name) {
			t.Errorf("%s 不应识别为虚拟网卡", name)
		}
	}
}

// TestLANIPCandidateScore 排序优先级：私有 > 公网、非隧道 > 隧道、物理 > 虚拟。
func TestLANIPCandidateScore(t *testing.T) {
	privatePhysical := lanIPCandidateScore(net.ParseIP("192.168.1.10"), "en0")
	privateVirtual := lanIPCandidateScore(net.ParseIP("192.168.1.10"), "docker0")
	tunnel := lanIPCandidateScore(net.ParseIP("198.18.0.1"), "en0")
	public := lanIPCandidateScore(net.ParseIP("8.8.8.8"), "en0")

	if privatePhysical != 0 {
		t.Errorf("私有物理地址应得 0 分，实得 %d", privatePhysical)
	}
	// 198.18/15 这类 fake-IP 永远不可达，排在公网地址之后也属预期；
	// 关键是它必须排在私有物理/虚拟地址之后。
	if !(privatePhysical < privateVirtual && privateVirtual < public && public < tunnel) {
		t.Errorf("排序不符合预期: privatePhysical=%d privateVirtual=%d public=%d tunnel=%d",
			privatePhysical, privateVirtual, public, tunnel)
	}
}

// TestIsUsableLANIP 可用性判定：排除回环/未指定/链路本地/IPv6。
func TestIsUsableLANIP(t *testing.T) {
	for _, ip := range []string{"192.168.1.10", "10.0.0.2", "100.64.0.1"} {
		if !isUsableLANIP(net.ParseIP(ip)) {
			t.Errorf("%s 应判定为可用", ip)
		}
	}
	for _, ip := range []string{"127.0.0.1", "0.0.0.0", "169.254.1.1", "::1"} {
		if isUsableLANIP(net.ParseIP(ip)) {
			t.Errorf("%s 不应判定为可用", ip)
		}
	}
}

// TestUsableDefaultRouteIP 默认路由出口地址的可用性：隧道网段必须拒绝，
// 交由 fallbackLANIP 改选物理网卡。
func TestUsableDefaultRouteIP(t *testing.T) {
	cases := []struct {
		ip   string
		want bool
	}{
		{"192.168.1.10", true},
		{"10.0.0.2", true},
		{"198.18.0.1", false},
		{"100.100.1.1", false},
		{"127.0.0.1", false},
		{"169.254.1.1", false},
	}
	for _, c := range cases {
		if got := usableDefaultRouteIP(net.ParseIP(c.ip)); got != c.want {
			t.Errorf("usableDefaultRouteIP(%s) = %v，期望 %v", c.ip, got, c.want)
		}
	}
}

// TestPickBestLANIP 多网卡候选必须按「私有物理 > 私有虚拟 > 公网 > 隧道」排序，
// 而不是按枚举顺序返回第一项。
func TestPickBestLANIP(t *testing.T) {
	got := pickBestLANIP([]lanIPCandidate{
		{ip: net.ParseIP("198.18.0.1"), iface: "utun3"},
		{ip: net.ParseIP("172.17.0.1"), iface: "docker0"},
		{ip: net.ParseIP("192.168.1.10"), iface: "en0"},
		{ip: net.ParseIP("203.0.113.9"), iface: "en1"},
	})
	if got != "192.168.1.10" {
		t.Fatalf("应选择私有物理地址，实得 %q", got)
	}
	if got := pickBestLANIP([]lanIPCandidate{{ip: net.ParseIP("198.18.0.1"), iface: "utun3"}}); got != "198.18.0.1" {
		t.Errorf("仅有隧道地址时应作为最后兜底返回，实得 %q", got)
	}
	if got := pickBestLANIP(nil); got != "" {
		t.Errorf("空候选应返回空串，实得 %q", got)
	}
}

// TestFallbackLANIP 校验网卡枚举回退逻辑。
func TestFallbackLANIP(t *testing.T) {
	ip, err := fallbackLANIP()
	if err != nil {
		t.Skipf("本机无可用局域网网卡，跳过: %v", err)
	}
	parsed := net.ParseIP(ip)
	if parsed == nil || parsed.To4() == nil || parsed.IsLoopback() || parsed.IsUnspecified() {
		t.Fatalf("fallbackLANIP 返回非法 IP: %q", ip)
	}
}
