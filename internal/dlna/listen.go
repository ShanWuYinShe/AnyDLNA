package dlna

import (
	"context"
	"net"
	"sort"
	"strings"
	"sync"
	"time"
)

// ListenAlive 常驻监听 SSDP NOTIFY ssdp:alive 组播广播，
// 把媒体渲染设备的线索（USN + LOCATION）发到返回的 channel。
//
// 这里刻意不做按 LOCATION 的永久去重：同一台设备会周期性广播，而首次
// 拉取描述可能失败（电视刚开机、描述服务晚于 SSDP 就绪）。若在此丢弃
// 后续广播，只广播、不应答搜索的设备就再也没有重试机会，用户只能重启
// 应用或手动添加。重复抑制交给 WatchRenderers 按「成功/失败」分别用
// TTL 处理（见 shouldDescribeLocked）。
//
// 1900 端口被其他应用占用时返回错误，调用方可降级为仅主动搜索；
// ctx 取消后 channel 关闭，监听结束。
func ListenAlive(ctx context.Context) (<-chan rawDevice, error) {
	conn, err := net.ListenMulticastUDP("udp4", nil, &net.UDPAddr{IP: net.ParseIP(ssdpIP), Port: ssdpPort})
	if err != nil {
		return nil, err
	}
	out := make(chan rawDevice, 16)
	go func() {
		defer close(out)
		defer conn.Close()
		buf := make([]byte, 8192)
		for {
			n, _, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			kind, h := parseSSDPHeaders(buf[:n])
			if kind != "notify" || !strings.EqualFold(h["NTS"], "ssdp:alive") || !isRendererTarget(h["NT"]) {
				continue
			}
			location := h["LOCATION"]
			if location == "" {
				continue
			}
			select {
			case out <- rawDevice{USN: h["USN"], Location: location}:
			case <-ctx.Done():
				return
			}
		}
	}()
	// ctx 取消时关闭 socket 让读循环退出。
	go func() {
		<-ctx.Done()
		conn.Close()
	}()
	return out, nil
}

// descDedupTTL 是同一描述地址「解析成功后」的重复解析抑制窗口。
const descDedupTTL = 10 * time.Minute

// descRetryTTL 是描述解析失败后的重试间隔。设备刚开机时描述服务可能晚于
// SSDP 就绪；失败后短退避重试，既不放弃设备，也不至于每个广播都打一次
// 10 秒超时的 HTTP 请求。
const descRetryTTL = 30 * time.Second

// descAttempt 记录一次描述拉取的时间与结果，用于区分「成功后的长抑制」
// 与「失败后的短退避」。
type descAttempt struct {
	at time.Time
	ok bool
}

// descDedupLimit 是描述地址去重表的条数上限：条目按 LOCATION 无限增长
// 是长驻会话的慢性泄漏（数量随站点/端口变化无上限），超限后淘汰最旧的。
const descDedupLimit = 256

// WatchRenderers 常驻监听设备广播并解析描述，每发现一台新的、
// 具备 AVTransport 的渲染设备就回调一次 onDevice（按 UDN 去重，
// 同一描述地址 descDedupTTL 内不重复解析）。常驻发现与主动搜索互补：
// 部分电视不应答 M-SEARCH，但会周期性广播 alive。
func WatchRenderers(ctx context.Context, onDevice func(*Device)) error {
	alive, err := ListenAlive(ctx)
	if err != nil {
		return err
	}
	client := defaultHTTPClient()
	var (
		mu       sync.Mutex
		seenUDN  = map[string]bool{}
		lastDesc = map[string]descAttempt{}
	)
	go func() {
		for clue := range alive {
			now := time.Now()
			mu.Lock()
			if !shouldDescribeLocked(lastDesc, clue.Location, now) {
				mu.Unlock()
				continue
			}
			pruneLastDescLocked(lastDesc, now, descDedupLimit)
			// 先按「失败」记录：请求期间若又收到同一 LOCATION 的广播，
			// 不会并发发起第二次描述请求。
			lastDesc[clue.Location] = descAttempt{at: now}
			mu.Unlock()

			dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			dev, err := Describe(dctx, client, clue.Location)
			cancel()
			if err != nil {
				continue // 保留短退避，等下一次广播重试
			}
			// 描述成功即按成功记录（含非渲染设备）：避免对路由器等
			// 无关设备每 30 秒重复拉一次描述。
			mu.Lock()
			lastDesc[clue.Location] = descAttempt{at: time.Now(), ok: true}
			if !dev.HasAVTransport() {
				mu.Unlock()
				continue
			}
			isNew := !seenUDN[dev.UDN]
			seenUDN[dev.UDN] = true
			mu.Unlock()
			if isNew && onDevice != nil {
				onDevice(dev)
			}
		}
	}()
	return nil
}

// shouldDescribeLocked 报告给定 LOCATION 现在是否应拉取描述：
// 成功过的地址在 descDedupTTL 内抑制；失败过的地址只等 descRetryTTL，
// 让「SSDP 先到、描述服务后就绪」的设备有机会自动恢复。
// 调用方须持有 mu；now 由调用方传入便于单测。
func shouldDescribeLocked(lastDesc map[string]descAttempt, loc string, now time.Time) bool {
	a, ok := lastDesc[loc]
	if !ok {
		return true
	}
	ttl := descRetryTTL
	if a.ok {
		ttl = descDedupTTL
	}
	return now.Sub(a.at) >= ttl
}

// pruneLastDescLocked 限制描述地址去重表的大小：先删除已过抑制窗口的
// 条目，仍超限时淘汰最旧的，只保留最近 limit 条。调用方须持有表锁；
// 被淘汰的地址最多代价是重复解析一次，无正确性影响。
func pruneLastDescLocked(m map[string]descAttempt, now time.Time, limit int) {
	for loc, a := range m {
		if now.Sub(a.at) >= descDedupTTL {
			delete(m, loc)
		}
	}
	if len(m) <= limit {
		return
	}
	type entry struct {
		loc string
		at  time.Time
	}
	entries := make([]entry, 0, len(m))
	for loc, a := range m {
		entries = append(entries, entry{loc, a.at})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].at.Before(entries[j].at) })
	for _, e := range entries[:len(entries)-limit] {
		delete(m, e.loc)
	}
}
