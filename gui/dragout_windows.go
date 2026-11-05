//go:build windows

package main

// 原生侧的文件拖出：自己发一次 OLE 拖放，数据对象里放 CF_HDROP。
//
// 为什么非得自己发：WebView2 的 HTML5 拖拽到不了资源管理器 —— Chromium 只在
// 数据本身来自磁盘（拖入的文件、file input）时才往系统数据对象里塞 CF_HDROP，
// 页面上 new File() 或 setData 都不会变成磁盘文件。要让"拖到桌面就得到这个
// 文件"，只能由宿主进程调 DoDragDrop。
//
// 调用时机很关键：前端在 dragstart 里 preventDefault，然后才调 StartDragOut。
// 不 preventDefault 的话 Chromium 会在同一个手势里自己再起一次拖放循环，两个
// DoDragDrop 抢同一次鼠标按下。取消掉它之后，系统里只有我们这一个拖放源。
//
// **必须跑在 UI 线程（主窗口所在的那个线程）上**，这是踩过的坑：DoDragDrop 的
// 循环靠 SetCapture 收鼠标消息，而捕获只给前台窗口所在的线程 / 同一输入队列里
// 的线程。最初在 Wails 的绑定 goroutine 上发起，初始化是成功的（OleInitialize
// 返回 S_OK），但循环进去后一个鼠标消息都收不到 —— 用户看到的就是"按住拖，
// 毫无反应，也不报错"。现在把请求 PostMessage 到主窗口，由挂在主窗口 WndProc
// 上的钩子在 UI 线程里执行，和 Electron / Tauri 的做法一致（它们也在主线程调
// DoDragDrop）。

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

// Win32 / OLE 常量。名字按宏改写，值不能改。
const (
	coinitApartmentThreaded    = 0x2
	vkLButton                  = 0x01
	dropeffectCopy             = 0x1
	dragdropSDrop              = 0x00040100
	dragdropSCancel            = 0x00040101
	dragdropSUseDefaultCursors = 0x00040102
	mkLButton                  = 0x0001

	// wmAppDragOut 是"请在这个线程上发起一次拖放"的自定义消息。
	// 取 WM_APP 之后的号段，不会和系统消息、Wails 自己的消息撞。
	wmAppDragOut = 0x8000 + 0x51

	// gwlpWndProc 是 SetWindowLongPtr 里"换窗口过程"的索引（= -4）。
	gwlpWndProc = ^uintptr(3)

	// dragWaitLimit 是等 UI 线程回报的上限。拖放本身可以持续很久（用户可能
	// 拖到一半停下想事情），所以给得很宽 —— 这里只是防止"消息丢了"把调用方
	// 永久挂住。
	dragWaitLimit = 5 * time.Minute
)

const (
	sOK          uintptr = 0
	eNoInterface uintptr = 0x80004002
	// rpcEChangedMode：线程已经被初始化成别的套间模型（RPC_E_CHANGED_MODE）
	rpcEChangedMode uint32 = 0x80010106
)

// errNoUIThread 表示"这次无法把请求送到 UI 线程"，调用方据此决定要不要退回
// 在本线程上试一次。拖放本身失败**不会**用它，避免一次手势里拖两遍。
var errNoUIThread = errors.New("拿不到主窗口，无法在 UI 线程发起拖放")

// guid 对应 Windows 的 GUID（16 字节，不能加对齐填充）。
type guid struct {
	Data1 uint32
	Data2 uint16
	Data3 uint16
	Data4 [8]byte
}

var (
	iidIUnknown    = guid{0x00000000, 0x0000, 0x0000, [8]byte{0xC0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x46}}
	iidIDataObject = guid{0x0000010E, 0x0000, 0x0000, [8]byte{0xC0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x46}}
	iidIDropSource = guid{0x00000121, 0x0000, 0x0000, [8]byte{0xC0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x46}}
)

var (
	ole32dll    = syscall.NewLazyDLL("ole32.dll")
	shell32dll  = syscall.NewLazyDLL("shell32.dll")
	user32dll   = syscall.NewLazyDLL("user32.dll")
	kernel32dll = syscall.NewLazyDLL("kernel32.dll")

	procOleInitialize      = ole32dll.NewProc("OleInitialize")
	procOleUninitialize    = ole32dll.NewProc("OleUninitialize")
	procCoInitializeEx     = ole32dll.NewProc("CoInitializeEx")
	procCoUninitialize     = ole32dll.NewProc("CoUninitialize")
	procCoTaskMemFree      = ole32dll.NewProc("CoTaskMemFree")
	procDoDragDrop         = ole32dll.NewProc("DoDragDrop")
	procGetAsyncKeyState   = user32dll.NewProc("GetAsyncKeyState")
	procFindWindowExW      = user32dll.NewProc("FindWindowExW")
	procSetWindowLongPtrW  = user32dll.NewProc("SetWindowLongPtrW")
	procGetWindowLongPtrW  = user32dll.NewProc("GetWindowLongPtrW")
	procCallWindowProcW    = user32dll.NewProc("CallWindowProcW")
	procPostMessageW       = user32dll.NewProc("PostMessageW")
	procGetWindowProcessID = user32dll.NewProc("GetWindowThreadProcessId")
	procGetCurrentThreadID = kernel32dll.NewProc("GetCurrentThreadId")
	procSHParseDisplayName = shell32dll.NewProc("SHParseDisplayName")
	procILClone            = shell32dll.NewProc("ILClone")
	procILFindLastID       = shell32dll.NewProc("ILFindLastID")
	procILRemoveLastID     = shell32dll.NewProc("ILRemoveLastID")
	procSHCreateDataObject = shell32dll.NewProc("SHCreateDataObject")
)

// dragSourceKeepAlive 在拖放期间持有 IDropSource 对象，防止被 GC 回收
// （COM 那边只拿着一个裸指针，Go 的 GC 看不到这条引用）。
var dragSourceKeepAlive atomic.Pointer[comDropSource]

// dragFileOut 用系统拖放把一个磁盘文件交给落点程序。
//
// 返回 nil 只代表"这次拖放正常结束"，不代表用户真的放下了 —— 用户按 Esc
// 同样会正常返回（那条路走 cancelled 分支，不报错）。
func dragFileOut(path string) error {
	dragLog("---- 拖出请求: %s", path)

	if !leftButtonDown() {
		// 进循环之前先确认左键真的按着。DoDragDrop 收到请求后会**等输入**才做
		// 后续判断，进来时键已经松了的话它会一直等下去。宁可直接报错。
		dragLog("左键已松开，放弃")
		return fmt.Errorf("发起拖放失败：鼠标左键已松开（请在按住左键的状态下拖出）")
	}

	err := dragOnUIThread(path)
	if err == nil {
		dragLog("UI 线程拖放结束")
		return nil
	}
	if !errors.Is(err, errNoUIThread) {
		dragLog("UI 线程拖放失败: %v", err)
		return err
	}

	// 兜底：拿不到主窗口就把请求退回本线程（老行为，能拖成的场合依然能拖成）。
	dragLog("退回当前线程: %v", err)
	return dragOnCurrentThread(path)
}

// leftButtonDown 查全局左键状态。
//
// 用 GetAsyncKeyState 而不是 GetKeyState：后者只反映"发给本线程队列的消息里"
// 的键状态，绑定 goroutine 所在线程没有窗口、收不到鼠标消息，永远是 0。
func leftButtonDown() bool {
	v, _, _ := procGetAsyncKeyState.Call(vkLButton)
	return v&0x8000 != 0
}

// ---------------------------------------------------------------------------
// UI 线程调度：把"发起拖放"Post 到主窗口，由 WndProc 钩子执行。
// ---------------------------------------------------------------------------

type dragJob struct {
	path   string
	result chan error
}

var (
	dragHookOnce sync.Once
	dragHookErr  error
	dragOldProc  uintptr
	dragMainHWND uintptr

	dragJobMu sync.Mutex
	dragPend  *dragJob
)

// dragRunHook 是"真正发起拖放"的那一步。单独拎出来是为了可测：测试里把它换成
// 记录线程号的桩，就能证明"请求确实跑到了 UI 线程上"，而不必真的用鼠标拖一次。
var dragRunHook = func(path string) error { return runDragHere(path) }

// dragWndProc 是挂在主窗口上的窗口过程。
//
// 只截我们自己那条消息，其余一律原样转给原来的过程 —— 漏转一条都可能让窗口
// 失去响应，所以这里必须"什么都不做，只转发"。
var dragWndProc = syscall.NewCallback(func(h, msg, wp, lp uintptr) uintptr {
	if uint32(msg) == uint32(wmAppDragOut) {
		dragJobMu.Lock()
		job := dragPend
		dragPend = nil
		dragJobMu.Unlock()
		if job != nil {
			job.result <- dragRunHook(job.path)
		}
		return 0
	}
	return callWindowProc(dragOldProc, h, msg, wp, lp)
})

func callWindowProc(proc, h, msg, wp, lp uintptr) uintptr {
	if proc == 0 {
		return 0
	}
	r, _, _ := procCallWindowProcW.Call(proc, h, msg, wp, lp)
	return r
}

// findMainWindow 找本进程的 Wails 主窗口。
//
// 不能直接 FindWindowW：它只返回**第一个**同类窗口，而用户很可能同时开着
// 一两个旧实例（改一版就跑一次，旧的忘了关），那样会拿到别人的窗口 ——
// 换窗口过程换到别的进程上必然失败，拖放就静默退回坏的那条路。
// 所以按类名遍历，只认进程号对得上的那个。
func findMainWindow() uintptr {
	cls, err := syscall.UTF16PtrFromString("wailsWindow")
	if err != nil {
		return 0
	}
	var after uintptr
	for i := 0; i < 64; i++ {
		h, _, _ := procFindWindowExW.Call(0, after, uintptr(unsafe.Pointer(cls)), 0)
		if h == 0 {
			return 0
		}
		if windowBelongsToMe(h) {
			return h
		}
		after = h
	}
	return 0
}

// installDragHook 找到主窗口并把窗口过程换成 dragWndProc（只做一次）。
//
// 找窗口靠类名 "wailsWindow"（Wails v2 注册的就是这个名字，见
// internal/frontend/desktop/windows/window.go），再核一次进程号，
// 免得把同机另一个实例的窗口认成自己的。
func installDragHook() (uintptr, error) {
	dragHookOnce.Do(func() {
		hwnd := findMainWindow()
		if hwnd == 0 {
			dragHookErr = errors.New("找不到本进程的主窗口")
			return
		}
		old, _, errno := procSetWindowLongPtrW.Call(hwnd, gwlpWndProc, dragWndProc)
		// 不靠返回值断成败（窗口过程若是类过程，返回 0 也可能是正常的），
		// 直接回读一次验证钩子真的生效了。
		if now, _, _ := procGetWindowLongPtrW.Call(hwnd, gwlpWndProc); now != dragWndProc {
			dragHookErr = fmt.Errorf("替换窗口过程失败（回读 0x%X）: %v", now, errno)
			return
		}
		dragOldProc = old
		dragMainHWND = hwnd
		dragLog("已挂上主窗口钩子 hwnd=0x%X oldProc=0x%X", hwnd, old)
	})
	if dragHookErr != nil {
		return 0, dragHookErr
	}
	return dragMainHWND, nil
}

func windowBelongsToMe(hwnd uintptr) bool {
	var pid uint32
	procGetWindowProcessID.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	return pid == uint32(os.Getpid())
}

// dragOnUIThread 把拖放请求送到 UI 线程并等它结束。
func dragOnUIThread(path string) error {
	hwnd, err := installDragHook()
	if err != nil {
		return fmt.Errorf("%w: %v", errNoUIThread, err)
	}

	job := &dragJob{path: path, result: make(chan error, 1)}
	dragJobMu.Lock()
	if dragPend != nil {
		dragJobMu.Unlock()
		return fmt.Errorf("上一次拖放还没有结束")
	}
	dragPend = job
	dragJobMu.Unlock()

	ok, _, errno := procPostMessageW.Call(hwnd, wmAppDragOut, 0, 0)
	if ok == 0 {
		dragJobMu.Lock()
		dragPend = nil
		dragJobMu.Unlock()
		return fmt.Errorf("%w: 投递消息失败: %v", errNoUIThread, errno)
	}

	select {
	case err := <-job.result:
		return err
	case <-time.After(dragWaitLimit):
		return fmt.Errorf("拖放没有在预期时间内结束")
	}
}

// dragOnCurrentThread 是兜底路径：在本 goroutine 绑定的线程上发起拖放。
//
// 只有拿不到主窗口时才会走到这里，正常路径是 dragOnUIThread。
func dragOnCurrentThread(path string) error {
	// DoDragDrop 是模态的：它自己跑一个消息循环。必须锁线程 —— 这个循环要求
	// "初始化 COM 的线程"和"跑消息循环的线程"是同一个。
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	return runDragHere(path)
}

// currentThreadID 只给日志用：出事时能一眼看出"拖放到底跑在哪个线程上"，
// 不用再靠猜（UI 线程的 tid 在 Wails 里不好从外面看）。
func currentThreadID() uint32 {
	id, _, _ := procGetCurrentThreadID.Call()
	return uint32(id)
}

// oleInitialize 在"当前线程"上做 OLE 初始化。
//
// 必须是 OleInitialize，不能只 CoInitializeEx：只调 CoInitializeEx(STA) 时 COM
// 是初始化了（返回 S_OK），但 DoDragDrop 仍会立刻返回 CO_E_NOTINITIALIZED
// (0x800401F0) —— 它检查的是 **OLE** 那套按线程的初始化标记，而 OleInitialize
// = CoInitializeEx(STA) + OLE 拖放/剪贴板子系统的登记。对照测试见
// dragout_windows_test.go 的 TestDoDragDropNeedsOleInitialize。
func oleInitialize() error {
	hr, _, _ := procOleInitialize.Call(0)
	dragLog("OleInitialize hr=0x%08X", uint32(hr))
	switch {
	case hr == 0 || hr == 1: // S_OK / S_FALSE（这个线程早就 OLE 初始化过）
		return nil
	case uint32(hr) == rpcEChangedMode:
		return fmt.Errorf("当前线程已被初始化为多线程套间(MTA)，无法接收拖放手势")
	default:
		return fmt.Errorf("初始化 OLE 失败: 0x%08X", uint32(hr))
	}
}

// runDragHere 在当前线程上真正发起一次拖放。
//
// **OLE 初始化放在这里，而不是交给调用方**：进 DoDragDrop 的只有这一个入口，
// 把"必须先 OleInitialize"这个前提锁在自己身上，才不会有哪条调用路径漏掉 ——
// 这里正好漏过一次：改成"把请求 Post 到主窗口"之后，钩子里直接调了本函数，
// 而 UI 线程（Wails 建窗口、跑消息循环的那个）从来没做过 OLE 初始化，于是
// 一进 DoDragDrop 就返回 CO_E_NOTINITIALIZED(0x800401F0)。日志里就是
// "钩子挂上了 → DoDragDrop 返回 0x800401F0"，看着像初始化没生效，其实是没调。
//
// 每个线程第一次拖之前都会走一次；同一线程再拖时 OleInitialize 返回 S_FALSE
// （已初始化），仍然配对 OleUninitialize 减引用，计数是平的。
func runDragHere(path string) error {
	if err := oleInitialize(); err != nil {
		return err
	}
	defer procOleUninitialize.Call()
	dragLog("OLE 就绪 tid=%d", currentThreadID())

	pdo, err := createFileDataObject(path)
	if err != nil {
		dragLog("造数据对象失败: %v", err)
		return err
	}
	defer comRelease(pdo)

	src := &comDropSource{vtbl: dropSourceVtable}
	src.ref.Store(1)
	dragSourceKeepAlive.Store(src)
	defer dragSourceKeepAlive.Store(nil)

	effect := uint32(dropeffectCopy)
	hr, _, _ := procDoDragDrop.Call(
		uintptr(pdo),
		uintptr(unsafe.Pointer(src)),
		dropeffectCopy,
		uintptr(unsafe.Pointer(&effect)),
	)
	cancelled := src.cancelled.Load()
	dragLog("DoDragDrop 返回 hr=0x%08X effect=0x%X cancelled=%v", uint32(hr), effect, cancelled)
	if int32(hr) < 0 {
		return fmt.Errorf("发起拖放失败: 0x%08X", uint32(hr))
	}
	if effect == 0 && !cancelled {
		// 松手了但没人接：多半是拖到了不接受文件的窗口上。
		return fmt.Errorf("拖放没有生效：松手的位置不接受文件，请拖到桌面或资源管理器")
	}
	return nil
}

// dragLog 把关键节点追加进 %TEMP%\PatchAssistant2J-dragout.log。
//
// 拖放"没反应"时几乎没法从界面判断卡在哪一步（初始化？投递？循环？落点不接？），
// 所以留一行痕迹。只在拖出时写，量很小。
func dragLog(format string, args ...any) {
	f, err := os.OpenFile(dragLogPath(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = fmt.Fprintf(f, "%s %s\n", time.Now().Format("15:04:05.000"), fmt.Sprintf(format, args...))
}

func dragLogPath() string {
	return filepath.Join(os.TempDir(), "PatchAssistant2J-dragout.log")
}

// resetDragLog 清掉上一次运行留下的日志（启动时调一次）。
func resetDragLog() {
	_ = os.Remove(dragLogPath())
}

// createFileDataObject 造一个"里面装着这个文件"的 shell 数据对象。
//
// 用 SHCreateDataObject 而不是自己实现 IDataObject：它给出来的就是资源管理器
// 拖文件时那一套（CF_HDROP + 文件描述符），落点复制完还会保留时间戳、属性，
// 自己拼 CF_HDROP 很容易在这些细节上翻车。
func createFileDataObject(path string) (unsafe.Pointer, error) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, fmt.Errorf("路径非法: %w", err)
	}

	var pidlFull unsafe.Pointer
	var attrs uint32
	hr, _, _ := procSHParseDisplayName.Call(
		uintptr(unsafe.Pointer(p)), 0,
		uintptr(unsafe.Pointer(&pidlFull)), 0,
		uintptr(unsafe.Pointer(&attrs)),
	)
	if int32(hr) < 0 || pidlFull == nil {
		return nil, fmt.Errorf("解析路径失败: 0x%08X", uint32(hr))
	}
	defer procCoTaskMemFree.Call(uintptr(pidlFull))

	// SHCreateDataObject 要的是"父目录 + 相对子项"，所以把完整 pidl 拆成两半：
	// 克隆一份去掉末项当父目录，末项自己当子项。
	pidlFolder, _, _ := procILClone.Call(uintptr(pidlFull))
	if pidlFolder != 0 {
		defer procCoTaskMemFree.Call(pidlFolder)
		procILRemoveLastID.Call(pidlFolder)
	}
	child, _, _ := procILFindLastID.Call(uintptr(pidlFull))
	if child == 0 {
		return nil, fmt.Errorf("解析路径失败: 拿不到末级项")
	}

	var pdo unsafe.Pointer
	iid := iidIDataObject
	hr, _, _ = procSHCreateDataObject.Call(
		pidlFolder,
		1,
		uintptr(unsafe.Pointer(&child)),
		0,
		uintptr(unsafe.Pointer(&iid)),
		uintptr(unsafe.Pointer(&pdo)),
	)
	if int32(hr) < 0 || pdo == nil {
		return nil, fmt.Errorf("创建拖放数据对象失败: 0x%08X", uint32(hr))
	}
	return pdo, nil
}

// comRelease 调一次 IUnknown::Release（vtable 第 3 项）。
func comRelease(p unsafe.Pointer) {
	if p == nil {
		return
	}
	vtbl := *(*unsafe.Pointer)(p)
	release := *(*uintptr)(unsafe.Add(vtbl, 2*unsafe.Sizeof(uintptr(0))))
	if release == 0 {
		return
	}
	syscall.SyscallN(release, uintptr(p))
}

// comDropSource 是 IDropSource 的 Go 实现。
//
// 布局必须"第一个字段就是 vtable 指针"：COM 拿到的是指向本结构体的指针，
// 解引用得到的第一个机器字必须是函数表。
type comDropSource struct {
	vtbl *dropSourceVtbl
	ref  atomic.Int32
	// cancelled 记下"这次是用户按 Esc 取消的"，用来区分"被取消"和"没人接"。
	cancelled atomic.Bool
}

type dropSourceVtbl struct {
	QueryInterface    uintptr
	AddRef            uintptr
	Release           uintptr
	QueryContinueDrag uintptr
	GiveFeedback      uintptr
}

var dropSourceVtable = &dropSourceVtbl{
	QueryInterface:    syscall.NewCallback(dropSourceQueryInterface),
	AddRef:            syscall.NewCallback(dropSourceAddRef),
	Release:           syscall.NewCallback(dropSourceRelease),
	QueryContinueDrag: syscall.NewCallback(dropSourceQueryContinueDrag),
	GiveFeedback:      syscall.NewCallback(dropSourceGiveFeedback),
}

func dropSourceQueryInterface(this *comDropSource, riid *guid, ppv *unsafe.Pointer) uintptr {
	if riid == nil || ppv == nil {
		return eNoInterface
	}
	if *riid != iidIUnknown && *riid != iidIDropSource {
		return eNoInterface
	}
	this.ref.Add(1)
	*ppv = unsafe.Pointer(this)
	return sOK
}

func dropSourceAddRef(this *comDropSource) uintptr {
	return uintptr(this.ref.Add(1))
}

// dropSourceRelease 永远不把引用数降到 0，也永远不返回 0。
//
// 对象是 Go 内存，真正的回收由 GC 决定（dragSourceKeepAlive 在整个拖放期间
// 持有它）。要是老老实实返回 0，OLE 会认为对象已销毁，之后再碰一下就是访问
// 一块可能已经被回收的内存。
func dropSourceRelease(this *comDropSource) uintptr {
	if n := this.ref.Add(-1); n > 0 {
		return uintptr(n)
	}
	this.ref.Store(1)
	return 1
}

// dropSourceQueryContinueDrag 是拖放循环的"还继续吗"判定。
//
//	松手    → DRAGDROP_S_DROP：交给落点做默认处理（复制）
//	按 Esc  → DRAGDROP_S_CANCEL
//	还按着  → S_OK：继续
func dropSourceQueryContinueDrag(this *comDropSource, escape uint32, keyState uint32) uintptr {
	if escape != 0 {
		this.cancelled.Store(true)
		return dragdropSCancel
	}
	if keyState&mkLButton == 0 {
		return dragdropSDrop
	}
	return sOK
}

// dropSourceGiveFeedback 让系统画默认的拖放光标（含"复制"那个 + 号）。
func dropSourceGiveFeedback(this *comDropSource, effect uint32) uintptr {
	return dragdropSUseDefaultCursors
}
