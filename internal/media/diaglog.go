package media

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// 应用诊断文件日志：GUI 程序的 stdout 用户看不见，关键链路的耗时与报错
// 必须落盘，出问题直接看文件，不用复现猜测。
//
// 位置：DataDir()/logs/anydlna.log（与 config.json 同一数据目录）；
// 轮转：超过 2MB 则改名为 .1（只留一份旧文件），都是投屏诊断用的近期日志。
// 未初始化（单测等）时 Diagf 退化为标准 log，保证任何环境都不丢信息。
const (
	diagLogName    = "anydlna.log"
	diagLogMaxSize = 2 << 20
)

var diagMu sync.Mutex
var diagOut *diagWriter

// DiagLogPath 返回诊断日志路径（初始化失败时返回空串与错误）。
func DiagLogPath() (string, error) {
	dir, err := DataDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "logs", diagLogName), nil
}

// InitDiagLog 初始化文件日志：后续 Diagf 与标准 log 全部写入文件。
// 重复调用返回已初始化的路径。失败不阻塞启动（调用方记一笔即可）。
func InitDiagLog() (string, error) {
	return initDiagLogTo("")
}

// initDiagLogTo 供单测指定路径；空串表示用默认位置。
func initDiagLogTo(path string) (string, error) {
	diagMu.Lock()
	defer diagMu.Unlock()
	if diagOut != nil {
		return diagOut.path, nil
	}
	if path == "" {
		var err error
		path, err = DiagLogPath()
		if err != nil {
			return "", err
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	w, err := newDiagWriter(path, diagLogMaxSize)
	if err != nil {
		return "", err
	}
	diagOut = w
	log.SetOutput(w)
	log.SetFlags(log.Ldate | log.Ltime | log.Lmicroseconds)
	return path, nil
}

// diagWriter 是带按大小轮转的文件写入器。标准 log 与 Diagf 共用它，
// 写入时检查大小，超限就把当前文件改名为 .1 再重开；旧实现只在启动时
// 检查一次，长期运行的应用会无限增长。
type diagWriter struct {
	mu   sync.Mutex
	path string
	max  int64
	file *os.File
	size int64
}

// newDiagWriter 打开日志文件；启动时已超限则先轮转一次（保留旧行为）。
func newDiagWriter(path string, max int64) (*diagWriter, error) {
	w := &diagWriter{path: path, max: max}
	if st, err := os.Stat(path); err == nil && st.Size() >= max {
		_ = os.Remove(path + ".1")
		_ = os.Rename(path, path+".1")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	w.file = f
	if st, err := f.Stat(); err == nil {
		w.size = st.Size()
	}
	return w, nil
}

// Write 实现 io.Writer；单条写入超过上限时先轮转，避免一次大日志把
// 文件顶过 max 后长期不再检查。
func (w *diagWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return 0, os.ErrClosed
	}
	if w.size+int64(len(p)) > w.max {
		if err := w.rotateLocked(); err != nil {
			return 0, err
		}
	}
	n, err := w.file.Write(p)
	w.size += int64(n)
	return n, err
}

// rotateLocked 关闭当前文件并改名为 .1；调用方须持有 w.mu。
func (w *diagWriter) rotateLocked() error {
	if w.file != nil {
		_ = w.file.Sync()
		_ = w.file.Close()
		w.file = nil
	}
	_ = os.Remove(w.path + ".1")
	if err := os.Rename(w.path, w.path+".1"); err != nil && !os.IsNotExist(err) {
		return err
	}
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	w.file = f
	w.size = 0
	return nil
}

// Close 关闭日志文件；测试与退出前使用。
func (w *diagWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return nil
	}
	_ = w.file.Sync()
	err := w.file.Close()
	w.file = nil
	return err
}

// Diagf 写一条诊断日志（未初始化时走标准 log）。
func Diagf(format string, args ...any) {
	diagMu.Lock()
	w := diagOut
	diagMu.Unlock()
	msg := fmt.Sprintf(format, args...)
	if w == nil {
		log.Printf("%s", msg)
		return
	}
	_, _ = fmt.Fprintf(w, "%s %s\n", time.Now().Format("2006-01-02 15:04:05.000"), msg)
}
