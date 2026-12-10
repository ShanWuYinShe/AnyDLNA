package dlna

import (
	"testing"
)

// TestParseSSDPHeadersLFOnly 兼容只发 LF 的嵌入式固件：按 CRLF 切分会把
// 整个报文当成一行，LOCATION 丢失、设备被静默丢弃。
func TestParseSSDPHeadersLFOnly(t *testing.T) {
	msg := "HTTP/1.1 200 OK\nLOCATION: http://192.168.1.20:8080/dd.xml\nUSN: uuid:lf-only\nST: urn:schemas-upnp-org:device:MediaRenderer:1\n\n"
	kind, h := parseSSDPHeaders([]byte(msg))
	if kind != "search-response" {
		t.Fatalf("LF 报文类型错误: %q", kind)
	}
	if h["LOCATION"] != "http://192.168.1.20:8080/dd.xml" {
		t.Fatalf("LF 报文 LOCATION 丢失: %q", h["LOCATION"])
	}
}

// TestParseSSDPHeadersMixedLineEndings 兼容 CRLF/LF 混用的报文。
func TestParseSSDPHeadersMixedLineEndings(t *testing.T) {
	msg := "NOTIFY * HTTP/1.1\r\nHOST: 239.255.255.250:1900\nNTS: ssdp:alive\r\nNT: urn:schemas-upnp-org:device:MediaRenderer:1\r\nLOCATION: http://10.0.0.2/d.xml\r\nUSN: uuid:mixed\r\n\r\n"
	kind, h := parseSSDPHeaders([]byte(msg))
	if kind != "notify" {
		t.Fatalf("混合换行报文类型错误: %q", kind)
	}
	if h["LOCATION"] != "http://10.0.0.2/d.xml" || h["NTS"] != "ssdp:alive" {
		t.Fatalf("混合换行报文头解析错误: %+v", h)
	}
}

// TestProtocolInfoRequiresHTTPGet 只声明 rtsp 的 Sink 条目不能算作
// 「HTTP 可播放」：应用下发的是 HTTP URL，按 rtsp 能力做直出决策必然起播失败。
func TestProtocolInfoRequiresHTTPGet(t *testing.T) {
	caps := ProtocolCapabilities{Queried: true, Sink: []ProtocolInfo{
		{Protocol: "rtsp", MIME: "video/mp4"},
		{Protocol: "rtsp", MIME: "video/hevc"},
		{Protocol: "rtsp", MIME: "audio/ac3"},
		{Protocol: "http-get", MIME: "video/mp2t"},
		{Protocol: "http-get", MIME: "audio/aac"},
	}}
	if caps.SupportsMIME("video/mp4") {
		t.Error("rtsp 的 video/mp4 不应算作 HTTP 可播放")
	}
	if caps.SupportsHEVC() {
		t.Error("rtsp 的 HEVC 不应算作 HTTP 可播放")
	}
	if caps.SupportsAC3() {
		t.Error("rtsp 的 AC3 不应算作 HTTP 可播放")
	}
	if !caps.SupportsMIME("video/mp2t") {
		t.Error("http-get 的 video/mp2t 应算作可播放")
	}
	if got := caps.VideoMIMEs(); len(got) != 1 || got[0] != "video/mp2t" {
		t.Errorf("VideoMIMEs 应只含 http-get 条目，实得 %v", got)
	}
}

// TestProtocolInfoWildcardMIME 规范允许用 * / video/* 声明可接收任意/整类格式。
func TestProtocolInfoWildcardMIME(t *testing.T) {
	cases := []struct {
		info ProtocolInfo
		mime string
		want bool
	}{
		{ProtocolInfo{Protocol: "http-get", MIME: "video/*"}, "video/mp4", true},
		{ProtocolInfo{Protocol: "http-get", MIME: "video/*"}, "audio/aac", false},
		{ProtocolInfo{Protocol: "http-get", MIME: "*"}, "audio/flac", true},
		{ProtocolInfo{Protocol: "http-get", MIME: "*/*"}, "video/mp2t", true},
		{ProtocolInfo{Protocol: "http-get", MIME: "video/mp4"}, "video/mp2t", false},
		{ProtocolInfo{Protocol: "http-get", MIME: "video/x-mp4"}, "video/mp4", true},
	}
	for _, c := range cases {
		if got := c.info.MatchesMIME(c.mime); got != c.want {
			t.Errorf("MatchesMIME(%q, %q) = %v，期望 %v", c.info.MIME, c.mime, got, c.want)
		}
	}
}
