package main

import (
	"encoding/json"
	"strings"
	"testing"

	"AnyDLNA/internal/dlna"
)

// TestGetCastStatusIncludesLive 直播/实时采集投屏必须在状态快照里带上 live，
// 前端据此在应用重启恢复控制时禁用进度条。
func TestGetCastStatusIncludesLive(t *testing.T) {
	a := &App{
		renderer: dlna.NewRenderer(&dlna.Device{FriendlyName: "FakeTV"}),
		castFile: "live",
		castMode: "transcode",
		castLive: true,
	}
	st := a.GetCastStatus()
	if !st.Active || !st.Live {
		t.Fatalf("直播投屏状态应 Active+Live: %+v", st)
	}
	a.castLive = false
	if a.GetCastStatus().Live {
		t.Fatal("非直播投屏不应报告 Live")
	}
}

// TestCastSessionStatePersistsLive 会话快照必须持久化 live，重启恢复后才
// 知道这是直播投屏而不是普通 VOD。
func TestCastSessionStatePersistsLive(t *testing.T) {
	data, err := json.Marshal(castSessionState{UDN: "u", Location: "l", Title: "t", Mode: "m", Live: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"live":true`) {
		t.Fatalf("会话快照未持久化 live: %s", data)
	}
	var got castSessionState
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if !got.Live {
		t.Fatal("反序列化后 live 丢失")
	}
}
