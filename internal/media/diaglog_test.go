package media

import (
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestDiagLogWriteAndRotate 写入落盘、超限轮转、路径可用。
func TestDiagLogWriteAndRotate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "anydlna.log")
	got, err := initDiagLogTo(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != path {
		t.Fatalf("路径不对: %q", got)
	}
	// 用完即关并恢复，避免影响其他测试的标准 log 输出。
	defer func() {
		diagMu.Lock()
		if diagOut != nil {
			_ = diagOut.Close()
			diagOut = nil
		}
		diagMu.Unlock()
		log.SetOutput(os.Stderr)
	}()
	Diagf("投屏解析 url=%s", "https://example.com/v")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "投屏解析") {
		t.Fatalf("日志未落盘: %q", data)
	}

	// 造超限文件再初始化一次，应轮转为 .1。
	diagMu.Lock()
	_ = diagOut.Close()
	diagOut = nil
	diagMu.Unlock()
	big := make([]byte, diagLogMaxSize+1)
	if err := os.WriteFile(path, big, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := initDiagLogTo(path); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(path + ".1"); err != nil || st.Size() != int64(len(big)) {
		t.Fatalf("轮转失败: %v", err)
	}
}

// TestDiagWriterRotatesMidRun 运行中写入超限必须轮转，而不是只在启动时
// 检查一次：长期运行的应用日志会无限增长。
func TestDiagWriterRotatesMidRun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run.log")
	w, err := newDiagWriter(path, 32)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	first := strings.Repeat("a", 20)
	second := strings.Repeat("b", 20)
	if _, err := w.Write([]byte(first)); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(second)); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path + ".1")
	if err != nil {
		t.Fatalf("应生成 .1: %v", err)
	}
	if string(data) != first {
		t.Fatalf(".1 内容错误: %q", data)
	}
	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != second {
		t.Fatalf("当前日志内容错误: %q", data)
	}

	// 再写一次跨过上限：只保留一份 .1，不产生 .2/.3。
	if _, err := w.Write([]byte(strings.Repeat("c", 20))); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + ".2"); !os.IsNotExist(err) {
		t.Fatalf("不应生成 .2: %v", err)
	}
	data, _ = os.ReadFile(path + ".1")
	if string(data) != second {
		t.Fatalf("第二次轮转后 .1 应为上一份内容，实得 %q", data)
	}
}

// TestDiagLogPath 数据目录下路径拼接正确。
func TestDiagLogPath(t *testing.T) {
	path, err := DiagLogPath()
	if err != nil {
		t.Skipf("无数据目录: %v", err)
	}
	if !strings.HasSuffix(path, filepath.Join("logs", diagLogName)) {
		t.Fatalf("路径不对: %q", path)
	}
}
