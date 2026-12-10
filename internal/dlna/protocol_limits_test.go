package dlna

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"golang.org/x/text/encoding/simplifiedchinese"
)

// TestDescribeUsesURLBase UPnP 允许描述用 URLBase 覆盖相对 URL 的基准地址；
// 只按 LOCATION 目录解析会把 controlURL 拼到错误路径（发现成功、控制失败）。
func TestDescribeUsesURLBase(t *testing.T) {
	desc := `<?xml version="1.0"?>
<root xmlns="urn:schemas-upnp-org:device-1-0">
  <URLBase>http://192.168.1.50:8080/base/</URLBase>
  <device>
    <UDN>uuid:urlbase-test</UDN>
    <friendlyName>URLBase TV</friendlyName>
    <serviceList>
      <service>
        <serviceType>urn:schemas-upnp-org:service:AVTransport:1</serviceType>
        <serviceId>urn:upnp-org:serviceId:AVTransport</serviceId>
        <controlURL>control/avt</controlURL>
      </service>
    </serviceList>
  </device>
</root>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		_, _ = w.Write([]byte(desc))
	}))
	defer srv.Close()

	dev, err := Describe(t.Context(), srv.Client(), srv.URL+"/desc.xml")
	if err != nil {
		t.Fatalf("Describe 失败: %v", err)
	}
	av := dev.Service(AVTransportServiceType)
	if av == nil {
		t.Fatal("缺少 AVTransport 服务")
	}
	if want := "http://192.168.1.50:8080/base/control/avt"; av.ControlURL != want {
		t.Errorf("ControlURL = %q, 期望 %q", av.ControlURL, want)
	}
}

// TestDescribeRejectsOversizedBody 描述响应必须有大小上限：伪造 SSDP 应答
// 或异常固件可以在 10 秒超时内灌入数百 MB。
func TestDescribeRejectsOversizedBody(t *testing.T) {
	chunk := []byte(strings.Repeat("x", 32<<10))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		for i := 0; i < maxDLNAResponseSize/len(chunk)+2; i++ {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	_, err := Describe(context.Background(), srv.Client(), srv.URL+"/desc.xml")
	if err == nil {
		t.Fatal("超大描述应返回错误")
	}
	if !strings.Contains(err.Error(), "上限") {
		t.Fatalf("错误应说明超过上限，实得: %v", err)
	}
}

// TestDescribeDecodesGBKByXMLDeclaration 固件声明 gb2312/gbk 时，描述里的
// 中文必须正确解码，而不是整体解析失败导致设备消失。
func TestDescribeDecodesGBKByXMLDeclaration(t *testing.T) {
	const xmlText = `<?xml version="1.0" encoding="gb2312"?>
<root xmlns="urn:schemas-upnp-org:device-1-0">
  <device>
    <UDN>uuid:gbk-test</UDN>
    <friendlyName>中文电视</friendlyName>
    <serviceList>
      <service>
        <serviceType>urn:schemas-upnp-org:service:AVTransport:1</serviceType>
        <serviceId>urn:upnp-org:serviceId:AVTransport</serviceId>
        <controlURL>/avt</controlURL>
      </service>
    </serviceList>
  </device>
</root>`
	encoded, err := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte(xmlText))
	if err != nil {
		t.Fatalf("构造 GBK 描述失败: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		_, _ = w.Write(encoded)
	}))
	defer srv.Close()

	dev, err := Describe(t.Context(), srv.Client(), srv.URL+"/desc.xml")
	if err != nil {
		t.Fatalf("GBK 描述解析失败: %v", err)
	}
	if dev.FriendlyName != "中文电视" {
		t.Errorf("friendlyName = %q, 期望 中文电视", dev.FriendlyName)
	}
}

// TestDescribeDecodesByHTTPCharset 有些固件不写 XML 编码声明，字节实际是
// GBK；HTTP Content-Type 的 charset 应作为兜底依据。
func TestDescribeDecodesByHTTPCharset(t *testing.T) {
	const xmlText = `<?xml version="1.0"?>
<root xmlns="urn:schemas-upnp-org:device-1-0">
  <device>
    <UDN>uuid:http-charset-test</UDN>
    <friendlyName>客厅电视</friendlyName>
    <serviceList>
      <service>
        <serviceType>urn:schemas-upnp-org:service:AVTransport:1</serviceType>
        <serviceId>urn:upnp-org:serviceId:AVTransport</serviceId>
        <controlURL>/avt</controlURL>
      </service>
    </serviceList>
  </device>
</root>`
	encoded, err := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte(xmlText))
	if err != nil {
		t.Fatalf("构造 GBK 描述失败: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/xml; charset=gbk")
		_, _ = w.Write(encoded)
	}))
	defer srv.Close()

	dev, err := Describe(t.Context(), srv.Client(), srv.URL+"/desc.xml")
	if err != nil {
		t.Fatalf("按 HTTP charset 解析失败: %v", err)
	}
	if dev.FriendlyName != "客厅电视" {
		t.Errorf("friendlyName = %q, 期望 客厅电视", dev.FriendlyName)
	}
}

// TestSOAPResponseOversizeRejected SOAP 响应同样要有上限，避免控制接口被
// 超大响应拖垮内存。
func TestSOAPResponseOversizeRejected(t *testing.T) {
	chunk := []byte(strings.Repeat("x", 32<<10))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		for i := 0; i < maxDLNAResponseSize/len(chunk)+2; i++ {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	_, err := soapCall(context.Background(), srv.Client(), srv.URL,
		"urn:schemas-upnp-org:service:AVTransport:1", "Play", nil)
	if err == nil {
		t.Fatal("超大 SOAP 响应应返回错误")
	}
	if !strings.Contains(err.Error(), "上限") {
		t.Fatalf("错误应说明超过上限，实得: %v", err)
	}
}
