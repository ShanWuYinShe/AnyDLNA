package dlna

import (
	"strings"
	"testing"
)

// FuzzParseProtocolInfo 协议能力串来自任意局域网设备，必须对畸形输入保持健壮。
func FuzzParseProtocolInfo(f *testing.F) {
	for _, seed := range []string{
		"http-get:*:video/mp4:DLNA.ORG_PN=AVC_MP4_MP_HD_1080i_AAC",
		"http-get:*:video/mp2t:*",
		"rtsp:*:video/mpeg:*",
		"",
		"::::",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		for _, in := range ParseProtocolInfo(raw) {
			_ = in.MatchesMIME("video/mp4")
			_ = in.UsableForHTTPGet()
		}
	})
}

// FuzzParseSSDPHeaders SSDP 报文来自局域网任意主机，解析不能 panic。
func FuzzParseSSDPHeaders(f *testing.F) {
	f.Add([]byte("HTTP/1.1 200 OK\r\nLOCATION: http://1.2.3.4/d.xml\r\n\r\n"))
	f.Add([]byte("NOTIFY * HTTP/1.1\nNT: urn:schemas-upnp-org:device:MediaRenderer:1\n\n"))
	f.Add([]byte("HTTP/\n :")) // 曾解析出空头字段名
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		_, headers := parseSSDPHeaders(data)
		for k := range headers {
			if strings.TrimSpace(k) == "" {
				t.Errorf("解析出空头字段名")
			}
		}
	})
}

// FuzzParseSOAPFault SOAP 错误体来自设备，解析不能 panic。
func FuzzParseSOAPFault(f *testing.F) {
	f.Add("<s:Fault><faultcode>s:Client</faultcode><faultstring>Invalid Action</faultstring></s:Fault>")
	f.Add("")
	f.Add("not xml")
	f.Fuzz(func(t *testing.T, body string) {
		_, _, _ = parseSOAPFault(strings.NewReader(body))
	})
}
