package service

import (
	"strings"
	"testing"
	"time"

	"cn.cpoet.patch.assistant/internal/tree"
)

// newNodeWithContent 造一个内容来自内存的文件节点（md5 惰性计算，够用）。
func newNodeWithContent(name, path string, body []byte, isPatch bool) *tree.Node {
	now := time.Date(2026, 11, 5, 10, 0, 0, 0, time.Local)
	return tree.NewFile(name, path, int64(len(body)), now, &tree.MemorySource{Data: body}, isPatch)
}

// TestCreatePatchDiffInfoMarksSameContent 钉住「内容相同」这条链路的三个动作：
// 打标记、计数 +1、以及把提示写进补丁信息。
//
// 背景：这个标记不改任何判定，只为了界面能把话说圆 —— 节点照旧算一次
// 「修改」（打包时确实会重写），但用户同时看到「是同一个文件」时不至于
// 以为程序自相矛盾（见 tree.Node.SameContent / State.SameMod）。
func TestCreatePatchDiffInfoMarksSameContent(t *testing.T) {
	body := []byte("console.log('same');")
	app := newNodeWithContent("sysDialog.js", "BOOT-INF/classes/static/js/sysDialog.js", body, false)
	patch := newNodeWithContent("sysDialog.js", "sysDialog.js", body, true)
	info := tree.NewAppTreeInfo()

	CreatePatchDiffInfo(info, app, patch, PatchOptions{PatchFileDiff: true})

	if !app.SameContent {
		t.Error("两侧 md5 相同，应用节点应当被打上 SameContent 标记")
	}
	if got := info.SameContentTotal(); got != 1 {
		t.Errorf("SameContentTotal() = %d，期望 1", got)
	}
	if !strings.Contains(info.PatchDiffInfo(), "sysDialog.js") {
		t.Errorf("补丁信息里应当出现这条提示，实际: %q", info.PatchDiffInfo())
	}
}

// TestCreatePatchDiffInfoCountsOncePerNode 同一节点重复比对只计一次。
//
// 续匹配（README 指令一轮 + 路径/文件名一轮）可能对同一个节点再走一遍
// CreatePatchDiffInfo；计数若跟着累加，状态栏会写出「1 修改（含 2 个内容
// 未变）」这种大于总数的笑话。
func TestCreatePatchDiffInfoCountsOncePerNode(t *testing.T) {
	body := []byte("x")
	app := newNodeWithContent("a.js", "static/a.js", body, false)
	patch := newNodeWithContent("a.js", "a.js", body, true)
	info := tree.NewAppTreeInfo()

	CreatePatchDiffInfo(info, app, patch, PatchOptions{PatchFileDiff: true})
	CreatePatchDiffInfo(info, app, patch, PatchOptions{PatchFileDiff: true})

	if got := info.SameContentTotal(); got != 1 {
		t.Errorf("同一节点比对两次，SameContentTotal() = %d，期望 1", got)
	}
}

// TestCreatePatchDiffInfoDifferentContentKeepsFlagFalse 内容不同就不该打标记。
func TestCreatePatchDiffInfoDifferentContentKeepsFlagFalse(t *testing.T) {
	app := newNodeWithContent("a.js", "static/a.js", []byte("old"), false)
	patch := newNodeWithContent("a.js", "a.js", []byte("new"), true)
	info := tree.NewAppTreeInfo()

	CreatePatchDiffInfo(info, app, patch, PatchOptions{PatchFileDiff: true})

	if app.SameContent {
		t.Error("内容不同时不应打 SameContent 标记")
	}
	if got := info.SameContentTotal(); got != 0 {
		t.Errorf("SameContentTotal() = %d，期望 0", got)
	}
}

// TestCreatePatchDiffInfoSwitchOffMeansNoFlag 关掉「补丁文件比对」后什么都不该发生 ——
// 连标记也不打，否则树上会出现一个用户没开开关却冒出来的小标签。
func TestCreatePatchDiffInfoSwitchOffMeansNoFlag(t *testing.T) {
	body := []byte("same")
	app := newNodeWithContent("a.js", "static/a.js", body, false)
	patch := newNodeWithContent("a.js", "a.js", body, true)
	info := tree.NewAppTreeInfo()

	CreatePatchDiffInfo(info, app, patch, PatchOptions{PatchFileDiff: false})

	if app.SameContent {
		t.Error("关掉补丁文件比对后不应打 SameContent 标记")
	}
	if got := info.SameContentTotal(); got != 0 {
		t.Errorf("SameContentTotal() = %d，期望 0", got)
	}
	if info.PatchDiffInfo() != "" {
		t.Errorf("关掉开关后补丁信息应为空，实际: %q", info.PatchDiffInfo())
	}
}

// TestResetPatchDiffInfoClearsCounter 「补丁信息」重算时必须把计数一起归零。
//
// 只清文本不清计数的话，换一个补丁包重新匹配，数字会在旧值上继续累加。
func TestResetPatchDiffInfoClearsCounter(t *testing.T) {
	body := []byte("y")
	app := newNodeWithContent("b.js", "static/b.js", body, false)
	patch := newNodeWithContent("b.js", "b.js", body, true)
	info := tree.NewAppTreeInfo()

	CreatePatchDiffInfo(info, app, patch, PatchOptions{PatchFileDiff: true})
	info.ResetPatchDiffInfo()

	if info.SameContentTotal() != 0 {
		t.Errorf("重置后 SameContentTotal() = %d，期望 0", info.SameContentTotal())
	}
	if info.PatchDiffInfo() != "" {
		t.Errorf("重置后补丁信息应为空，实际: %q", info.PatchDiffInfo())
	}
}
