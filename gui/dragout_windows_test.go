//go:build windows

package main

// 拖出这条链路上最容易错的是"数据对象里到底装了什么" —— 拖拽循环本身
// 人工一拖就知道，但 CF_HDROP 里是不是那个文件、路径对不对，只有把数据对象
// 打开看才知道。这里绕过鼠标，直接对它调 IDataObject::GetData(CF_HDROP)，
// 再用 DragQueryFile 把路径读回来比对。

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

const (
	cfHDrop         = 15
	tymedHGlobal    = 1
	dvAspectContent = 1
)

// formatEtc 对应 Windows 的 FORMATETC。
type formatEtc struct {
	cfFormat uint16
	ptd      unsafe.Pointer
	dwAspect uint32
	lindex   int32
	tymed    uint32
}

// stgMedium 对应 Windows 的 STGMEDIUM（三个字段，前两个是联合体/句柄）。
type stgMedium struct {
	tymed          uint32
	hGlobal        uintptr
	pUnkForRelease uintptr
}

var (
	procReleaseStgMedium = ole32dll.NewProc("ReleaseStgMedium")
	procDragQueryFileW   = shell32dll.NewProc("DragQueryFileW")
)

func TestCreateFileDataObjectYieldsHDrop(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if hr, _, _ := procCoInitializeEx.Call(0, coinitApartmentThreaded); hr != 0 && hr != 1 {
		t.Fatalf("CoInitializeEx 失败: 0x%08X", uint32(hr))
	}
	defer procCoUninitialize.Call()

	dir := t.TempDir()
	// 带中文的名字：这条路走的是 UTF-16，不该出现乱码。
	file := filepath.Join(dir, "拖出测试.txt")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatalf("准备文件失败: %v", err)
	}

	pdo, err := createFileDataObject(file)
	if err != nil {
		t.Fatalf("createFileDataObject: %v", err)
	}
	defer comRelease(pdo)

	fe := formatEtc{cfFormat: cfHDrop, dwAspect: dvAspectContent, lindex: -1, tymed: tymedHGlobal}
	var med stgMedium
	// IDataObject::GetData 是 vtable 第 4 项（前三项属于 IUnknown）。
	vtbl := *(*unsafe.Pointer)(pdo)
	getData := *(*uintptr)(unsafe.Add(vtbl, 3*unsafe.Sizeof(uintptr(0))))
	hr, _, _ := syscall.SyscallN(getData,
		uintptr(pdo),
		uintptr(unsafe.Pointer(&fe)),
		uintptr(unsafe.Pointer(&med)),
	)
	if int32(hr) < 0 {
		t.Fatalf("GetData(CF_HDROP) 失败: 0x%08X", uint32(hr))
	}
	defer procReleaseStgMedium.Call(uintptr(unsafe.Pointer(&med)))

	count, _, _ := procDragQueryFileW.Call(med.hGlobal, 0xFFFFFFFF, 0, 0)
	if count != 1 {
		t.Fatalf("数据对象里应该有 1 个文件，实际 %d", count)
	}
	buf := make([]uint16, 1024)
	n, _, _ := procDragQueryFileW.Call(
		med.hGlobal, 0,
		uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)),
	)
	got := syscall.UTF16ToString(buf[:n])

	want, err := filepath.Abs(file)
	if err != nil {
		t.Fatalf("取绝对路径失败: %v", err)
	}
	if !strings.EqualFold(got, want) {
		t.Errorf("CF_HDROP 里的路径是 %q，期望 %q", got, want)
	}
}

// coENotInitialized：CO_E_NOTINITIALIZED。DoDragDrop 在"线程只做过 COM 初始化、
// 没做过 OLE 初始化"时会返回它 —— 真机上拖出就报这个（0x800401F0）。
const coENotInitialized uint32 = 0x800401F0

// DoDragDrop 只认 OleInitialize，不认 CoInitializeEx —— 这条钉住的是平台的契约，
// 也是本程序唯二踩过的坑（第一版只调了 CoInitializeEx，用户一点拖出就报
// 0x800401F0）。
//
// 只验"没做 OLE 初始化时 DoDragDrop 会立刻报错"这一半：反过来的那一半（做完
// OleInitialize 之后）会真的进入拖放循环并阻塞在那里等鼠标输入，测试进程里
// 不能那么干。所以这里不调 dragFileOut，只直接对数据对象发一次拖放请求。
func TestDoDragDropNeedsOleInitialize(t *testing.T) {
	done := make(chan uintptr, 1)

	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		// 只做 COM 初始化，故意不调 OleInitialize。
		if hr, _, _ := procCoInitializeEx.Call(0, coinitApartmentThreaded); hr != 0 && hr != 1 {
			t.Errorf("CoInitializeEx 失败: 0x%08X", uint32(hr))
			done <- 0
			return
		}
		defer procCoUninitialize.Call()

		file := filepath.Join(t.TempDir(), "ole-init-test.txt")
		if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
			t.Errorf("准备文件失败: %v", err)
			done <- 0
			return
		}
		pdo, err := createFileDataObject(file)
		if err != nil {
			t.Errorf("createFileDataObject: %v", err)
			done <- 0
			return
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
		done <- hr
	}()

	select {
	case hr := <-done:
		switch {
		case uint32(hr) == coENotInitialized:
			// 期望的表现：正好说明 dragFileOut 里的 OleInitialize 是必需的。
		case int32(hr) >= 0:
			t.Fatalf("只 CoInitializeEx 的情况下 DoDragDrop 竟然成功了(0x%08X)："+
				"平台行为已变，可以回头评估 dragFileOut 是否还需要 OleInitialize", uint32(hr))
		default:
			t.Fatalf("DoDragDrop 返回了 0x%08X，期望 CO_E_NOTINITIALIZED(0x%08X)",
				uint32(hr), coENotInitialized)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("DoDragDrop 没在 5 秒内返回：预期是立刻报 CO_E_NOTINITIALIZED")
	}
}

// OLE 初始化是**按线程**的，而且每次成功调用会把该线程的引用计数加一，
// 必须与 OleUninitialize 配对。配对写错（少减/多减）的表现和"压根没初始化"
// 一模一样：下一拖直接 0x800401F0。这里用"重复初始化返回 S_FALSE"和
// "减干净之后又能拿到 S_OK"两件事把它钉住。
func TestOleInitializeIsPerThreadAndBalanced(t *testing.T) {
	type result struct {
		second, afterUninit uintptr
		err                 error
	}
	done := make(chan result, 1)

	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		if err := oleInitialize(); err != nil {
			done <- result{err: err}
			return
		}
		// 同一线程再初始化一次：S_FALSE(1) 才说明"初始化确实挂在这个线程上了"。
		second, _, _ := procOleInitialize.Call(0)
		// 配对减两次（对应上面两次成功初始化）。
		procOleUninitialize.Call()
		procOleUninitialize.Call()
		// 减干净之后再初始化：又该是 S_OK(0)，证明前面的减是真的减掉了。
		afterUninit, _, _ := procOleInitialize.Call(0)
		procOleUninitialize.Call()
		done <- result{second: second, afterUninit: afterUninit}
	}()

	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("oleInitialize: %v", r.err)
		}
		if r.second != 1 {
			t.Errorf("同线程重复 OleInitialize 应为 S_FALSE(1)，实际 0x%08X", uint32(r.second))
		}
		if r.afterUninit != 0 {
			t.Errorf("OleUninitialize 减干净后应重新拿到 S_OK(0)，实际 0x%08X", uint32(r.afterUninit))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("初始化测试没有在 10 秒内完成")
	}
}

// 拖放循环的三个分支：松手 → DROP、按 Esc → CANCEL、还按着 → 继续。
// 这条不测 DoDragDrop（它要真的鼠标），只钉住判定本身 —— 判错了的表现是
// "拖到一半文件就掉下去了"或者"松手没反应"。
func TestDropSourceQueryContinueDrag(t *testing.T) {
	src := &comDropSource{vtbl: dropSourceVtable}
	src.ref.Store(1)

	if got := dropSourceQueryContinueDrag(src, 1, mkLButton); got != dragdropSCancel {
		t.Errorf("按 Esc 应该是 CANCEL，实际 0x%X", got)
	}
	if got := dropSourceQueryContinueDrag(src, 0, 0); got != dragdropSDrop {
		t.Errorf("松手应该是 DROP，实际 0x%X", got)
	}
	if got := dropSourceQueryContinueDrag(src, 0, mkLButton); got != sOK {
		t.Errorf("还按着左键应该继续，实际 0x%X", got)
	}
}
