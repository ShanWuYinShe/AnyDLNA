package media

import (
	"errors"
	"io"
	"testing"
	"time"
)

// TestCameraHubReadUnblocksOnPumpExit 采集结束后，阻塞在 read 的消费者必须
// 立即返回，而不是永久停在 cond.Wait 上：否则摄像头被拔/采集进程崩溃后，
// 电视端连接会一直黑屏挂死，每路连接还泄漏一个 goroutine。
func TestCameraHubReadUnblocksOnPumpExit(t *testing.T) {
	h := newCameraHub(&CameraSource{VideoDevice: "0"}, Plan{})
	errCh := make(chan error, 1)
	go func() {
		_, _, err := h.read(0, make([]byte, 16))
		errCh <- err
	}()

	time.Sleep(50 * time.Millisecond) // 让读者进入等待
	h.markClosed()

	select {
	case err := <-errCh:
		if !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("应返回 io.ErrClosedPipe，实得 %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("采集结束后 read 仍阻塞（消费者会永久挂死）")
	}
}

// TestCameraHubPumpMarksClosedOnEOF pump 读到 EOF 时必须置 closed 并广播，
// 这是「采集进程异常退出 → 存量连接结束」的实际触发点。
func TestCameraHubPumpMarksClosedOnEOF(t *testing.T) {
	h := newCameraHub(&CameraSource{VideoDevice: "0"}, Plan{})
	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() {
		h.pump(pr)
		close(done)
	}()

	if err := pw.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("pump 未在 EOF 后退出")
	}
	h.mu.Lock()
	closed := h.closed
	h.mu.Unlock()
	if !closed {
		t.Fatal("pump 退出后未标记 closed，等待中的消费者将无法恢复")
	}
}
