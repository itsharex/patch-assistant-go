package main

// 把树上的文件"拖出去"——落到资源管理器 / 桌面 / 其它程序。
//
// 原版（JavaFX）没有这个能力，WebView2 也不能直接给：HTML5 拖拽是"页面内"的
// 概念，Chromium 只在数据本身来自磁盘时才会往系统的拖放数据对象里放 CF_HDROP，
// 页面上 setData 什么都不会变成文件。所以这里分两半：
//
//	前端：只判断"什么时候开始拖"（app.js 的 dragOut），并 preventDefault 掉
//	      浏览器自己那次拖拽 —— 不取消的话 Chromium 也会调一次 DoDragDrop，
//	      两套拖放循环抢同一次鼠标按下，谁都不好过。
//	原生：真正发起 OLE 拖放（dragout_windows.go 的 DoDragDrop + CF_HDROP）。
//
// 节点内容不一定在磁盘上（压缩包条目在 zip 里），而 CF_HDROP 只认路径，所以
// 先把它落到临时目录再拖。删除时机是"下一次拖出时删上一份"——拖完立刻删有
// 风险：有些落点程序是松手之后才去读文件。启动时再清一次，兜住崩溃残留。

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"cn.cpoet.patch.assistant/internal/tree"
)

// dragTempFolderName 是放"待拖出文件"的临时目录名，在系统临时目录下面。
const dragTempFolderName = "PatchAssistant2J dragout"

var (
	dragTempMu sync.Mutex
	// dragTempLast 是上一次拖出用的目录，下一次拖出时整个删掉。
	dragTempLast string
)

// StartDragOut 把 side 树上 loc 指向的节点拖到外部程序。
//
// loc 是**定位串**（前端 locOf 算出来的，嵌套 jar 里带 `jar!/` 前缀）——
// 不用节点自己的 Path：`com/foo/Bar.class` 在胖包里会重名，Path 只有相对
// 所在 jar 的那一段，全树范围内不唯一。resolveNode 才认得出到底哪个。
//
// 返回值恒为 nil state：拖出不改任何东西，前端不需要重新渲染（真渲染了反而
// 会把正在拖的那一行 DOM 换掉）。
func (a *App) StartDragOut(side, loc string) (*State, error) {
	n, err := a.resolveNode(side, loc)
	if err != nil {
		return nil, err
	}
	if n.Dir() {
		// 前端不会给目录挂拖拽（见 app.js），这里只是兜底。
		return nil, fmt.Errorf("目录不能拖出，请右键「保存文件」逐个导出")
	}
	file, err := prepareDragFile(n)
	if err != nil {
		return nil, err
	}
	if err := dragFileOut(file); err != nil {
		return nil, err
	}
	return nil, nil
}

// prepareDragFile 把节点内容写到临时文件，返回可拖的磁盘路径。
//
// 每次拖出用一个新的子目录：同名的两个节点（比如两个 jar 里都有 README.md）
// 连拖两次不会互相覆盖，上一次那份也就能安心留到下一次拖出时才删。
func prepareDragFile(n *tree.Node) (string, error) {
	dragTempMu.Lock()
	defer dragTempMu.Unlock()

	if dragTempLast != "" {
		_ = os.RemoveAll(dragTempLast)
		dragTempLast = ""
	}
	base := dragTempBase()
	// MkdirTemp 要求父目录已存在（它只建最后一级），而这里可能是本进程第一次拖出。
	if err := os.MkdirAll(base, 0o755); err != nil {
		return "", fmt.Errorf("创建临时目录失败: %w", err)
	}
	dir, err := os.MkdirTemp(base, "drag-")
	if err != nil {
		return "", fmt.Errorf("创建临时目录失败: %w", err)
	}
	out := filepath.Join(dir, safeFileName(n.Name))
	if err := writeNodeToFile(n, out); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	dragTempLast = dir
	return out, nil
}

// CleanupDragTemp 删掉所有拖出用的临时文件。
//
// 启动时调一次（清崩溃残留），退出时再调一次（清本次会话的最后一份）。
func CleanupDragTemp() {
	dragTempMu.Lock()
	defer dragTempMu.Unlock()
	dragTempLast = ""
	_ = os.RemoveAll(dragTempBase())
}

// shutdown 是 Wails 的退出钩子（见 main.go 的 OnShutdown）。
//
// 拖出去的文件是复制到系统临时目录的副本，程序走了就该跟着走 —— 不然用户
// 拖几次就在 Temp 里攒几份，还不知道是谁留下的。
func (a *App) shutdown(ctx context.Context) {
	CleanupDragTemp()
}

func dragTempBase() string {
	return filepath.Join(os.TempDir(), dragTempFolderName)
}

// safeFileName 把节点名变成 Windows 认得的文件名。
//
// 节点名来自包内条目，可以带 `:`、`*`、`?` 这些 Windows 不允许的字符（zip
// 规范只禁 `/`）。落盘前必须替换，否则 os.Create 直接失败，用户看到的是
// "拖不出去"，却不知道为什么。
func safeFileName(name string) string {
	var b strings.Builder
	for _, r := range name {
		switch {
		case r == '<' || r == '>' || r == ':' || r == '"' || r == '/' ||
			r == '\\' || r == '|' || r == '?' || r == '*':
			b.WriteRune('_')
		case r < 0x20:
			// 控制字符（含换行）会让资源管理器那一格显示错乱
			b.WriteRune('_')
		default:
			b.WriteRune(r)
		}
	}
	// Windows 会悄悄丢掉名字结尾的点和空格；结尾是点时还会让"重新打开同名
	// 文件"指到别处。名字全空的话给个占位，总比建不出来强。
	s := b.String()
	// 超过 255 个字符的文件名建不出来（NTFS 上限），包内条目名却可以很长 ——
	// 先截断，别让"拖不出去"变成一桩无头案。
	if r := []rune(s); len(r) > 120 {
		s = string(r[:120])
	}
	s = strings.TrimRight(s, " .")
	if s == "" {
		s = "file"
	}
	if isReservedDeviceName(s) {
		s = "_" + s
	}
	return s
}

// isReservedDeviceName 判断是不是 CON / PRN / AUX / NUL / COM1-9 / LPT1-9。
//
// 这些名字在 Windows 上永远指向设备，建不出文件 —— `CON.txt` 也不行，
// 判的是第一个点之前的部分。
func isReservedDeviceName(name string) bool {
	base := name
	if i := strings.IndexByte(base, '.'); i >= 0 {
		base = base[:i]
	}
	up := strings.ToUpper(base)
	switch up {
	case "CON", "PRN", "AUX", "NUL":
		return true
	}
	if len(up) == 4 && (strings.HasPrefix(up, "COM") || strings.HasPrefix(up, "LPT")) {
		if up[3] >= '1' && up[3] <= '9' {
			return true
		}
	}
	return false
}
