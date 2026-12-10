package dlna

import (
	"context"
	"net"
	"testing"
	"time"
)

// TestListenAlive 在回环接口上自发自收一条 NOTIFY alive，验证常驻监听链路。
// 真实网络的广播可能同时到达，循环过滤只认测试包；
// 组播回环在部分环境不可用，届时跳过。
func TestListenAlive(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ch, err := ListenAlive(ctx)
	if err != nil {
		t.Skipf("1900 端口不可用（可能被其他应用占用）: %v", err)
	}

	sender, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Skipf("回环 socket 不可用: %v", err)
	}
	defer sender.Close()
	setMulticastIf(sender, net.ParseIP("127.0.0.1"))

	testLoc := "http://127.0.0.1:59999/anydlna-test-dd.xml"
	notify := "NOTIFY * HTTP/1.1\r\n" +
		"HOST: 239.255.255.250:1900\r\n" +
		"NT: urn:schemas-upnp-org:device:MediaRenderer:1\r\n" +
		"NTS: ssdp:alive\r\n" +
		"USN: uuid:anydlna-test-renderer\r\n" +
		"LOCATION: " + testLoc + "\r\n\r\n"
	send := func() {
		_, _ = sender.WriteToUDP([]byte(notify), &net.UDPAddr{IP: net.ParseIP(ssdpIP), Port: ssdpPort})
	}

	// 等待测试包出现（忽略真实网络的广播）。
	recvTest := func(timeout time.Duration) bool {
		deadline := time.After(timeout)
		for {
			select {
			case clue := <-ch:
				if clue.Location == testLoc {
					return true
				}
				continue // 真实网络设备，忽略
			case <-deadline:
				return false
			}
		}
	}
	send()
	if !recvTest(3 * time.Second) {
		t.Skip("回环组播未到达（环境限制），跳过")
	}

	// 同一 LOCATION 的重复广播必须继续投递：永久去重已从 ListenAlive 下移到
	// WatchRenderers（成功/失败分别用 TTL 抑制）。在监听层永久丢弃会让首次
	// 描述失败、只广播不应答搜索的设备再也没有重试机会。
	// 连发 3 次，避免单个组播包丢失把新实现误判成失败；旧实现会全部丢弃。
	for i := 0; i < 3; i++ {
		send()
		time.Sleep(50 * time.Millisecond)
	}
	if !recvTest(3 * time.Second) {
		t.Fatal("重复 LOCATION 被永久去重，设备无法重试描述")
	}
}

// TestPruneLastDescLocked 覆盖描述地址去重表的清理：
// 过期条目直接删除；仍超限时保留最新的 limit 条、淘汰最旧的。
func TestPruneLastDescLocked(t *testing.T) {
	now := time.Now()
	m := map[string]descAttempt{
		"old":     {at: now.Add(-2 * descDedupTTL)}, // 过期：直接删
		"mid":     {at: now.Add(-time.Minute), ok: true},
		"fresh":   {at: now, ok: true},
		"mid-old": {at: now.Add(-2 * time.Minute)},
	}
	pruneLastDescLocked(m, now, 2)
	if _, ok := m["old"]; ok {
		t.Error("过期条目应被删除")
	}
	if len(m) != 2 {
		t.Fatalf("超限后应只保留最新的 2 条，实际 %d: %v", len(m), m)
	}
	if _, ok := m["fresh"]; !ok {
		t.Error("最新条目不应被淘汰")
	}
	if _, ok := m["mid"]; !ok {
		t.Error("次新条目不应被淘汰")
	}
	if _, ok := m["mid-old"]; ok {
		t.Error("最旧条目应被淘汰")
	}

	// 未超限时不淘汰：只有过期清理生效。
	m2 := map[string]descAttempt{"a": {at: now}, "b": {at: now}}
	pruneLastDescLocked(m2, now, 2)
	if len(m2) != 2 {
		t.Errorf("未超限不应淘汰: %v", m2)
	}
}

// TestShouldDescribeLocked 描述成功后的抑制窗口远长于失败后的重试间隔：
// 成功设备 10 分钟内不重复解析，失败设备 30 秒后即可随下一次广播重试。
func TestShouldDescribeLocked(t *testing.T) {
	now := time.Now()
	m := map[string]descAttempt{
		"fresh-ok":   {at: now.Add(-time.Minute), ok: true},
		"stale-ok":   {at: now.Add(-descDedupTTL - time.Second), ok: true},
		"fresh-fail": {at: now.Add(-time.Second)},
		"stale-fail": {at: now.Add(-descRetryTTL - time.Second)},
	}
	cases := []struct {
		loc  string
		want bool
	}{
		{"missing", true},
		{"fresh-ok", false},
		{"stale-ok", true},
		{"fresh-fail", false},
		{"stale-fail", true},
	}
	for _, c := range cases {
		if got := shouldDescribeLocked(m, c.loc, now); got != c.want {
			t.Errorf("%s: 期望 %v，实得 %v", c.loc, c.want, got)
		}
	}
}
