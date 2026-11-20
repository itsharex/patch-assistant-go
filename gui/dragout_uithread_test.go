//go:build windows

package main

// UI 线程调度的"接线"测试。
//
// 拖放这条路真正难测的是两段：① 请求能不能从绑定 goroutine 送到 UI 线程
// （换窗口过程 + PostMessage + 回报），② OLE 的拖放循环能不能拿到鼠标——
// 后者只能人手动拖，前者可以在这里钉死。
//
// 做法：在本进程里真建一个**类名为 wailsWindow** 的窗口（和 Wails 主窗口同名，
// installDragHook 就是按这个类名找的），在同一线程上跑标准消息循环；然后把
// dragRunHook 换成记录线程号的桩，调 dragOnUIThread，断言桩跑在那个线程上。

import (
	"runtime"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

const (
	wmQuit  = 0x0012
	wsPopup = 0x80000000
)

// kernel32dll / procGetCurrentThreadID 由 dragout_windows.go 声明，测试里复用。
var (
	procRegisterClassExW   = user32dll.NewProc("RegisterClassExW")
	procCreateWindowExW    = user32dll.NewProc("CreateWindowExW")
	procDefWindowProcW     = user32dll.NewProc("DefWindowProcW")
	procGetMessageW        = user32dll.NewProc("GetMessageW")
	procTranslateMessage   = user32dll.NewProc("TranslateMessage")
	procDispatchMessageW   = user32dll.NewProc("DispatchMessageW")
	procPostThreadMessageW = user32dll.NewProc("PostThreadMessageW")
	procGetModuleHandleW   = kernel32dll.NewProc("GetModuleHandleW")
)

// wndClassExW 对应 WNDCLASSEXW（cbSize 必须是 80 = 结构体大小）。
type wndClassExW struct {
	cbSize        uint32
	style         uint32
	lpfnWndProc   uintptr
	cbClsExtra    int32
	cbWndExtra    int32
	hInstance     uintptr
	hIcon         uintptr
	hCursor       uintptr
	hbrBackground uintptr
	lpszMenuName  *uint16
	lpszClassName *uint16
	hIconSm       uintptr
}

// msgW 对应 MSG（x64 下 48 字节）。
type msgW struct {
	hwnd    uintptr
	message uint32
	wParam  uintptr
	lParam  uintptr
	time    uint32
	pt      struct{ x, y int32 }
}

var testWndProc = syscall.NewCallback(func(h, msg, wp, lp uintptr) uintptr {
	r, _, _ := procDefWindowProcW.Call(h, msg, wp, lp)
	return r
})

// createTestWindow 建一个不可见的一级窗口（FindWindowW 只找一级窗口）。
func createTestWindow() uintptr {
	mod, _, _ := procGetModuleHandleW.Call(0)
	cls, _ := syscall.UTF16PtrFromString("wailsWindow")
	title, _ := syscall.UTF16PtrFromString("dragout-test")
	wc := wndClassExW{
		style:         0,
		lpfnWndProc:   testWndProc,
		hInstance:     mod,
		lpszClassName: cls,
	}
	wc.cbSize = uint32(unsafe.Sizeof(wc))
	// 注册失败也算继续：类已存在（上一次测试留下的）同样是可用的。
	procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
	hwnd, _, _ := procCreateWindowExW.Call(
		0, uintptr(unsafe.Pointer(cls)), uintptr(unsafe.Pointer(title)),
		wsPopup, 0, 0, 200, 100, 0, 0, mod, 0,
	)
	return hwnd
}

// runMessageLoop 是最朴素的 GetMessage + DispatchMessage 循环（与 Wails 同款）。
func runMessageLoop() {
	var msg msgW
	for {
		r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if int32(r) <= 0 { // 0 = WM_QUIT，-1 = 出错
			return
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}
}

type testUIInfo struct {
	hwnd     uintptr
	threadID uint32
}

// startTestUI 起一个"UI 线程"：建窗口 + 跑消息循环。
func startTestUI(t *testing.T) (*testUIInfo, <-chan struct{}) {
	t.Helper()
	info := make(chan testUIInfo, 1)
	done := make(chan struct{})
	go func() {
		runtime.LockOSThread()
		defer close(done)
		tid, _, _ := procGetCurrentThreadID.Call()
		hwnd := createTestWindow()
		info <- testUIInfo{hwnd: hwnd, threadID: uint32(tid)}
		if hwnd == 0 {
			return
		}
		runMessageLoop()
	}()

	select {
	case i := <-info:
		if i.hwnd == 0 {
			t.Fatal("创建测试窗口失败")
		}
		return &i, done
	case <-time.After(5 * time.Second):
		t.Fatal("测试窗口没能在 5 秒内建起来")
		return nil, nil
	}
}

func TestDragRequestRunsOnUILoop(t *testing.T) {
	ui, done := startTestUI(t)
	defer func() {
		procPostThreadMessageW.Call(uintptr(ui.threadID), wmQuit, 0, 0)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("消息循环没退出")
		}
	}()

	// 把真正的拖放换成"记录自己跑在哪个线程"，避免真的进 OLE 循环等鼠标。
	ran := make(chan uint32, 1)
	oldHook := dragRunHook
	dragRunHook = func(path string) error {
		tid, _, _ := procGetCurrentThreadID.Call()
		ran <- uint32(tid)
		return nil
	}
	defer func() { dragRunHook = oldHook }()

	if err := dragOnUIThread(`C:\tmp\probe.class`); err != nil {
		t.Fatalf("dragOnUIThread 失败: %v", err)
	}

	select {
	case tid := <-ran:
		if tid != ui.threadID {
			t.Errorf("拖放跑在线程 %d 上，期望 UI 线程 %d", tid, ui.threadID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("请求没有被消息循环处理（PostMessage 或窗口过程钩子没生效）")
	}
}
