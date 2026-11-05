//go:build !windows

package main

import "errors"

// dragFileOut 在非 Windows 平台是空实现。
//
// 拖出靠的是 Windows 的 OLE 拖放（见 dragout_windows.go），本项目实际只在
// Windows 上发布；这里留一个明确的报错，免得在别的平台上编译不过、或者
// 悄悄失败让人以为功能"坏了"。
func dragFileOut(path string) error {
	return errors.New("拖出文件仅支持 Windows")
}

// resetDragLog 在非 Windows 平台是空实现（拖放日志只有 Windows 侧会写）。
func resetDragLog() {}
