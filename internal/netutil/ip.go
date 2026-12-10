// Package netutil 提供网络相关的小工具函数。
package netutil

import (
	"net"
	"strings"
)

// LANIP 返回本机在局域网中的 IPv4 地址。
// 优先通过对公共地址发起 UDP 拨接（不实际发包）让内核选择默认路由的出口地址；
// 若无公网路由（离线/纯局域网/防火墙阻止），则自动扫描本机非回环网卡选取活跃的局域网 IPv4。
//
// 默认路由的出口地址可能是 VPN/TUN 的虚拟网段（Clash/Surge 的 fake-IP
// 198.18/15、Tailscale 的 100.64/10 等）：电视端永远够不到这类地址，因此
// 命中隧道网段时改为枚举物理网卡。
func LANIP() (string, error) {
	conn, err := net.Dial("udp", "8.8.8.8:80")
	if err == nil {
		defer conn.Close()
		if addr, ok := conn.LocalAddr().(*net.UDPAddr); ok && usableDefaultRouteIP(addr.IP) {
			return addr.IP.String(), nil
		}
	}
	return fallbackLANIP()
}

// isUsableLANIP 报告地址是否可作为下发给局域网设备的源地址：
// 必须是 IPv4，且不能是回环/未指定/链路本地地址。
func isUsableLANIP(ip net.IP) bool {
	ip4 := ip.To4()
	if ip4 == nil {
		return false
	}
	return !ip4.IsLoopback() && !ip4.IsUnspecified() && !ip4.IsLinkLocalUnicast()
}

// isTunnelLikeIP 报告地址是否属于 VPN/TUN 常见网段：
//   - 198.18.0.0/15：Clash/Surge 等 fake-IP 与基准测试网段；
//   - 100.64.0.0/10：运营商级 NAT（CGNAT），Tailscale 等覆盖网络常用。
//
// 这类地址只能作为最后兜底：优先返回物理网卡的私有地址。
func isTunnelLikeIP(ip net.IP) bool {
	ip4 := ip.To4()
	if ip4 == nil {
		return false
	}
	if _, fakeIP, _ := net.ParseCIDR("198.18.0.0/15"); fakeIP.Contains(ip4) {
		return true
	}
	if _, cgnat, _ := net.ParseCIDR("100.64.0.0/10"); cgnat.Contains(ip4) {
		return true
	}
	return false
}

// usableDefaultRouteIP 报告默认路由出口地址是否可直接下发：可用 IPv4 且
// 不属于 VPN/TUN 虚拟网段（命中时由 fallbackLANIP 改选物理网卡）。
func usableDefaultRouteIP(ip net.IP) bool {
	return isUsableLANIP(ip) && !isTunnelLikeIP(ip)
}

// lanIPCandidate 是 fallbackLANIP 收集到的候选地址。
type lanIPCandidate struct {
	ip    net.IP
	iface string
}

// pickBestLANIP 从候选里选择打分最低的地址；空列表返回空串。
func pickBestLANIP(candidates []lanIPCandidate) string {
	best := ""
	bestScore := int(^uint(0) >> 1)
	for _, c := range candidates {
		if !isUsableLANIP(c.ip) {
			continue
		}
		if score := lanIPCandidateScore(c.ip, c.iface); score < bestScore {
			best, bestScore = c.ip.String(), score
		}
	}
	return best
}

// isVirtualInterface 报告网卡名是否像本机虚拟网卡（Docker/VM/VPN 隧道等）。
// 仅用于排序，不做排除：虚拟网卡仍可能承载唯一可用地址。
func isVirtualInterface(name string) bool {
	n := strings.ToLower(name)
	for _, prefix := range []string{
		"utun", "tun", "tap", "wg", "tailscale", "docker", "veth",
		"br-", "vmnet", "vboxnet", "zt", "ham",
	} {
		if strings.HasPrefix(n, prefix) {
			return true
		}
	}
	return false
}

// lanIPCandidateScore 给候选地址打分（越小越优先）：
// 私有网段 > 公网地址；非隧道网段 > 隧道网段；物理网卡 > 虚拟网卡。
func lanIPCandidateScore(ip net.IP, ifaceName string) int {
	score := 0
	if !ip.IsPrivate() {
		score += 3
	}
	if isTunnelLikeIP(ip) {
		score += 2
	}
	if isVirtualInterface(ifaceName) {
		score += 1
	}
	return score
}

// fallbackLANIP 扫描本机物理/局域网网络接口，选出处于运行状态的私有 IPv4 地址。
func fallbackLANIP() (string, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return "", err
	}
	var candidates []lanIPCandidate
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipnet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			if ip4 := ipnet.IP.To4(); ip4 != nil {
				// 不再「第一个私有地址直接返回」：多网卡（Wi-Fi + 以太网 +
				// Docker/VM/VPN 虚拟网卡）时枚举顺序不可控，要按可用性排序。
				candidates = append(candidates, lanIPCandidate{ip: ip4, iface: iface.Name})
			}
		}
	}
	if candidate := pickBestLANIP(candidates); candidate != "" {
		return candidate, nil
	}
	return "", &net.OpError{Op: "dial", Net: "udp", Err: net.UnknownNetworkError("未找到有效的局域网 IPv4 地址")}
}

// LANIPFor 返回本机与 targetHost 通信时使用的局域网 IPv4 地址。
// targetHost 可以是 IP 或 host:port；若为空或拨接失败，回退到默认的 LANIP()。
//
// 为什么需要按目标设备选择 IP：当本机开启 VPN / TUN（如 Surge、Clash、Tailscale 等）
// 或存在多块物理/虚拟网卡（Wi-Fi、以太网、Docker 桥接网卡）时，默认网关 (8.8.8.8)
// 往往指向虚拟网卡（如 198.18.0.1 或 10.x.x.x），电视端无法访问此虚拟地址。
// 通过针对电视的实际 IP 探测内核路由，内核会精确返回与电视处于同一物理局域网的本机网卡 IP。
func LANIPFor(targetHost string) (string, error) {
	host := strings.TrimSpace(targetHost)
	if host == "" {
		return LANIP()
	}
	if h, _, err := net.SplitHostPort(host); err == nil && h != "" {
		host = h
	}
	// 对目标设备发起 UDP 拨接探测（端口 80 仅用于构建套接字，UDP 不发包）
	conn, err := net.Dial("udp", net.JoinHostPort(host, "80"))
	if err != nil {
		return LANIP()
	}
	defer conn.Close()

	addr, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok || !usableDefaultRouteIP(addr.IP) {
		return LANIP()
	}
	return addr.IP.String(), nil
}
