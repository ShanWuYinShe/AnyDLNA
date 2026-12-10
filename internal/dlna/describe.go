package dlna

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
	"golang.org/x/text/encoding/unicode"
	"golang.org/x/text/transform"
)

// maxDLNAResponseSize 是设备描述与 SOAP 响应的读取上限。正常描述只有
// 几 KB～几十 KB，1 MiB 足够；不设上限时，伪造的 SSDP 应答或异常固件可以
// 在 10 秒超时内灌入数百 MB，解码时全部驻留内存。
const maxDLNAResponseSize = 1 << 20

// readLimitedBody 读取响应体并拒绝超过上限的内容（多读 1 字节用于判断超限，
// 避免把超大响应完整读进内存）。
func readLimitedBody(r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxDLNAResponseSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxDLNAResponseSize {
		return nil, fmt.Errorf("响应超过 %d 字节上限", maxDLNAResponseSize)
	}
	return data, nil
}

// descDocument 是设备描述文档中本应用关心的部分。
type descDocument struct {
	URLBase string       `xml:"URLBase"`
	Devices []descDevice `xml:"device"`
}

// Describe 拉取并解析设备描述 XML，构造 Device。
// location 为 SSDP 响应中的 LOCATION URL。
func Describe(ctx context.Context, client *http.Client, location string) (*Device, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, location, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("获取设备描述失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("获取设备描述失败: HTTP %d", resp.StatusCode)
	}

	data, err := readLimitedBody(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("读取设备描述失败: %w", err)
	}
	base, err := url.Parse(location)
	if err != nil {
		return nil, err
	}

	// 部分厂商的描述 XML 缺少编码声明甚至声明错误：按 XML 声明解码失败后，
	// 再用 HTTP Content-Type 里的 charset 兜底重试。
	desc, err := decodeDescription[descDocument](data, resp.Header.Get("Content-Type"))
	if err != nil {
		return nil, fmt.Errorf("解析设备描述失败: %w", err)
	}
	if len(desc.Devices) == 0 {
		return nil, fmt.Errorf("设备描述中没有根设备")
	}
	// UPnP 规范允许用 URLBase 覆盖相对 URL 的基准地址（部分设备描述经过
	// 代理或位于较深路径时会用它），不能只按 LOCATION 的目录解析。
	if raw := strings.TrimSpace(desc.URLBase); raw != "" {
		if u, perr := url.Parse(raw); perr == nil {
			if u.IsAbs() {
				base = u
			} else if resolved := base.ResolveReference(u); resolved != nil {
				base = resolved
			}
		}
	}

	dev := &Device{Location: location}
	for i := range desc.Devices {
		collectDevice(&desc.Devices[i], base, dev)
	}
	if !dev.HasAVTransport() {
		return dev, nil // 不含 AVTransport 的设备（路由器等），由调用方过滤。
	}
	return dev, nil
}

// decodeDescription 解码设备描述：先按 XML 自身声明（Strict=false 容忍常见
// 固件瑕疵），失败后再按 HTTP 头的 charset 转码重试。T 每次都用零值解码，
// 避免第一次失败后的半成品字段污染重试结果。
func decodeDescription[T any](data []byte, contentType string) (T, error) {
	var zero T
	decode := func(b []byte) (T, error) {
		var v T
		dec := xml.NewDecoder(bytes.NewReader(b))
		dec.Strict = false
		dec.CharsetReader = xmlCharsetReader
		err := dec.Decode(&v)
		return v, err
	}
	v, err := decode(data)
	if err == nil {
		return v, nil
	}
	if label := charsetFromContentType(contentType); label != "" {
		if converted, cerr := decodeInCharset(data, label); cerr == nil {
			if v2, derr := decode(converted); derr == nil {
				return v2, nil
			}
		}
	}
	return zero, err
}

// charsetFromContentType 取出 HTTP Content-Type 的 charset 参数（小写）。
func charsetFromContentType(contentType string) string {
	if contentType == "" {
		return ""
	}
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(params["charset"]))
}

// charsetEncoding 返回给定编码名对应的 x/text 编码；UTF-8 系列返回 nil,true
// 表示无需转换。
func charsetEncoding(label string) (encoding.Encoding, bool) {
	switch strings.ToLower(strings.TrimSpace(label)) {
	case "", "utf-8", "utf8", "us-ascii", "ascii":
		return nil, true
	case "gbk", "gb2312", "gb18030", "x-gbk":
		return simplifiedchinese.GB18030, true
	case "big5", "big5-hkscs", "x-big5":
		return traditionalchinese.Big5, true
	case "windows-1252", "cp1252":
		return charmap.Windows1252, true
	case "iso-8859-1", "latin1":
		return charmap.ISO8859_1, true
	case "utf-16":
		return unicode.UTF16(unicode.LittleEndian, unicode.UseBOM), true
	case "utf-16le":
		return unicode.UTF16(unicode.LittleEndian, unicode.IgnoreBOM), true
	case "utf-16be":
		return unicode.UTF16(unicode.BigEndian, unicode.IgnoreBOM), true
	default:
		return nil, false
	}
}

// xmlCharsetReader 供 encoding/xml 处理非 UTF-8 声明。
func xmlCharsetReader(label string, input io.Reader) (io.Reader, error) {
	enc, ok := charsetEncoding(label)
	if !ok {
		return nil, fmt.Errorf("不支持的 XML 编码 %q", label)
	}
	if enc == nil {
		return input, nil
	}
	return enc.NewDecoder().Reader(input), nil
}

// decodeInCharset 按指定编码把整段字节转为 UTF-8。
func decodeInCharset(data []byte, label string) ([]byte, error) {
	enc, ok := charsetEncoding(label)
	if !ok {
		return nil, fmt.Errorf("不支持的编码 %q", label)
	}
	if enc == nil {
		return data, nil
	}
	out, _, err := transform.Bytes(enc.NewDecoder(), data)
	return out, err
}

// descDevice 递归描述设备节点；encoding/xml 按元素局部名匹配，可兼容各厂商命名空间。
type descDevice struct {
	UDN          string `xml:"UDN"`
	FriendlyName string `xml:"friendlyName"`
	Manufacturer string `xml:"manufacturer"`
	ModelName    string `xml:"modelName"`
	Services     []struct {
		Type        string `xml:"serviceType"`
		ID          string `xml:"serviceId"`
		ControlURL  string `xml:"controlURL"`
		EventSubURL string `xml:"eventSubURL"`
	} `xml:"serviceList>service"`
	Children []descDevice `xml:"deviceList>device"`
}

// collectDevice 汇总设备自身及全部内嵌设备的信息与服务端点。
func collectDevice(node *descDevice, base *url.URL, dev *Device) {
	if dev.UDN == "" && node.UDN != "" {
		dev.UDN = strings.TrimSpace(node.UDN)
	}
	if dev.FriendlyName == "" && node.FriendlyName != "" {
		dev.FriendlyName = strings.TrimSpace(node.FriendlyName)
	}
	if dev.Manufacturer == "" && node.Manufacturer != "" {
		dev.Manufacturer = strings.TrimSpace(node.Manufacturer)
	}
	if dev.ModelName == "" && node.ModelName != "" {
		dev.ModelName = strings.TrimSpace(node.ModelName)
	}
	for _, svc := range node.Services {
		if !isKnownServiceType(svc.Type) {
			continue
		}
		if dev.Service(svc.Type) != nil {
			continue
		}
		dev.Services = append(dev.Services, Service{
			Type:        svc.Type,
			ID:          svc.ID,
			ControlURL:  resolveReference(base, svc.ControlURL),
			EventSubURL: resolveReference(base, svc.EventSubURL),
		})
	}
	for i := range node.Children {
		collectDevice(&node.Children[i], base, dev)
	}
}

// isKnownServiceType 报告服务类型是否为本应用需要的服务（支持 v1/v2/v3 版本前缀匹配）。
func isKnownServiceType(serviceType string) bool {
	for _, prefix := range knownServicePrefixes {
		if strings.HasPrefix(serviceType, prefix) {
			return true
		}
	}
	return false
}

// DescribeByHost 在 SSDP 失效时手动发现设备：并发尝试常见 UPnP 描述地址，
// 返回第一台具备 AVTransport 的设备。host 可以带端口（如 192.168.1.100:49152）。
func DescribeByHost(ctx context.Context, host string) (*Device, error) {
	client := defaultHTTPClient()
	host = strings.TrimSpace(host)
	host = strings.TrimPrefix(strings.TrimPrefix(host, "http://"), "https://")
	host = strings.TrimSuffix(host, "/")

	var candidates []string
	if !strings.Contains(host, ":") {
		// 未指定端口：轮询常见 UPnP 端口。
		for _, port := range []string{"49152", "49153", "49154", "8080", "7676", "36669", "55000", "51423"} {
			for _, path := range []string{"/dd.xml", "/description.xml", "/"} {
				candidates = append(candidates, "http://"+host+":"+port+path)
			}
		}
	} else {
		for _, path := range []string{"/dd.xml", "/description.xml", "/device.xml", "/"} {
			candidates = append(candidates, "http://"+host+path)
		}
	}

	type result struct {
		dev *Device
		err error
	}
	// 命中后中止其余探测：候选地址可达 24 个，先命中的结果已经足够，
	// 不让慢地址的请求在后台继续占用连接直到自身超时。
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch := make(chan result, len(candidates))
	for _, raw := range candidates {
		go func(u string) {
			dev, err := Describe(ctx, client, u)
			if err == nil && dev.HasAVTransport() {
				ch <- result{dev: dev}
				return
			}
			ch <- result{err: fmt.Errorf("%s: %v", u, err)}
		}(raw)
	}
	var lastErr error
	for range candidates {
		r := <-ch
		if r.dev != nil {
			cancel()
			return r.dev, nil
		}
		lastErr = r.err
	}
	return nil, fmt.Errorf("在 %s 上未发现 DLNA 渲染设备（请确认地址与端口）: %v", host, lastErr)
}

// resolveReference 将描述中的相对 URL 基于 LOCATION 解析为绝对 URL。
//
// 需要兼容两类不规范的设备写法：
//   - 部分设备把 controlURL 写成 "_urn:schemas-upnp-org:service:AVTransport_control"。
//     按 RFC 3986，相对引用的首个路径段不能含冒号，url.Parse 会直接报错
//     （"first path segment in URL cannot contain colon"）。
//   - 部分设备写成 "urn:schemas-upnp-org:service:AVTransport" 这类伪 scheme
//     形式，url.Parse 会成功但得到的引用没有主机，无法用于 HTTP 请求。
//
// 两种情况的处理方式一致：补前导 "/" 使其成为合法的相对根路径引用。
// 正常的相对路径（含以 "/" 开头的）保持原有语义不变，不做多余改写。
func resolveReference(base *url.URL, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}

	ref, err := url.Parse(raw)
	switch {
	case err == nil && ref.Host != "" && ref.Scheme != "":
		// 带协议的绝对 URL，直接采用。
		return ref.String()
	case err == nil && ref.Host != "":
		// 协议相对形式（//host/path）：补上与 LOCATION 相同的协议。
		ref.Scheme = base.Scheme
		return ref.String()
	case err == nil && ref.Scheme == "" && ref.Opaque == "":
		// 常规相对路径：交由标准库按 RFC 3986 解析（保留目录相对语义）。
		return base.ResolveReference(ref).String()
	}

	// 解析失败，或形如 "urn:..." 的无主机伪 scheme：按相对根路径处理。
	path := raw
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return base.ResolveReference(&url.URL{Path: path}).String()
}

// defaultHTTPClient 供控制点复用；DLNA 设备都在局域网，超时从严，
// 且显式禁用代理——即使环境变量配置了 HTTP_PROXY 也不影响局域网控制。
func defaultHTTPClient() *http.Client {
	return &http.Client{
		Timeout:   10 * time.Second,
		Transport: &http.Transport{Proxy: nil},
	}
}
