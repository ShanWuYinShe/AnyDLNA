//go:build !darwin && !linux && !windows

package browser

// platformBrowserPaths 其他平台暂不内置已知路径，仅依赖 PATH 查找。
func platformBrowserPaths() []string { return nil }
