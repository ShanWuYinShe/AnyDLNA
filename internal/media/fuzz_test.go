package media

import "testing"

// FuzzParseResolveDetail yt-dlp 输出可能随站点/版本变化，解析器必须不 panic。
func FuzzParseResolveDetail(f *testing.F) {
	f.Add([]byte(`{"title":"视频","url":"https://example.com/v","formats":[{"url":"https://cdn/1","vcodec":"avc1","acodec":"mp4a","height":1080}]}`))
	f.Add([]byte("{}"))
	f.Add([]byte("not json"))
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _, _, _ = parseResolveDetail(data)
	})
}

// FuzzFormatVariants 同一份 -J 输出可能含任意 URL/编码字段。
func FuzzFormatVariants(f *testing.F) {
	f.Add([]byte(`{"url":"https://primary","formats":[{"url":"https://alt","vcodec":"hev1","acodec":"mp4a","height":1080}]}`), "https://primary")
	f.Add([]byte("{}"), "")
	f.Fuzz(func(t *testing.T, data []byte, primary string) {
		_ = formatVariants(data, primary)
	})
}

// FuzzNormalizeSubtitleEncoding 外挂字幕字节来自用户文件。
func FuzzNormalizeSubtitleEncoding(f *testing.F) {
	f.Add([]byte("1\n00:00:01,000 --> 00:00:02,000\n你好\n"))
	f.Add([]byte{0xff, 0xfe, 0, 0})
	f.Fuzz(func(t *testing.T, data []byte) {
		_ = NormalizeSubtitleEncoding(data)
	})
}
