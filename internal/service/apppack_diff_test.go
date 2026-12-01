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

// requireSingleDiffItem 钉住结构化比对条目的类别、两侧路径与 md5。
// 前端靠 kind 分组、靠 appPath/patchPath 生成悬停提示、靠 md5 在面板里
// 展示"相同到底是不是同一串值"，任一写错都会让面板说错话。
func requireSingleDiffItem(t *testing.T, info *tree.AppTreeInfo, kind tree.DiffKind, appPath, patchPath, appMd5, patchMd5 string) {
	t.Helper()
	items := info.DiffItems()
	if len(items) != 1 {
		t.Fatalf("DiffItems() 有 %d 条，期望 1 条: %+v", len(items), items)
	}
	got := items[0]
	if got.Kind != kind {
		t.Errorf("DiffItem.Kind = %q，期望 %q", got.Kind, kind)
	}
	if got.AppPath != appPath {
		t.Errorf("DiffItem.AppPath = %q，期望 %q", got.AppPath, appPath)
	}
	if got.PatchPath != patchPath {
		t.Errorf("DiffItem.PatchPath = %q，期望 %q", got.PatchPath, patchPath)
	}
	if got.AppMd5 != appMd5 {
		t.Errorf("DiffItem.AppMd5 = %q，期望 %q", got.AppMd5, appMd5)
	}
	if got.PatchMd5 != patchMd5 {
		t.Errorf("DiffItem.PatchMd5 = %q，期望 %q", got.PatchMd5, patchMd5)
	}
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
	if !patch.SameContent {
		t.Error("两侧 md5 相同，补丁节点也要打上 SameContent：否则右树会显示「≠ 内容不同」")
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
	patch.SameContent = true // 模拟上一轮残留，必须按本次 md5 重判
	info := tree.NewAppTreeInfo()

	CreatePatchDiffInfo(info, app, patch, PatchOptions{PatchFileDiff: true})

	if app.SameContent {
		t.Error("内容不同时不应打 SameContent 标记")
	}
	if patch.SameContent {
		t.Error("内容不同时补丁侧的旧 SameContent 标记必须被清掉")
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
	if patch.SameContent {
		t.Error("关掉补丁文件比对后补丁侧也不应留 SameContent 标记")
	}
	if got := info.DiffItems(); len(got) != 0 {
		t.Errorf("关掉开关后不应产生结构化比对条目，实际: %+v", got)
	}
}

// TestCreatePatchDiffInfoRecordsSameItem 内容一致时也要给前端一条 same，
// 否则「内容相同 N 项」那个折叠区永远是空的。重复比对只留一条，和计数口径一致。
func TestCreatePatchDiffInfoRecordsSameItem(t *testing.T) {
	body := []byte("same")
	app := newNodeWithContent("a.js", "static/a.js", body, false)
	patch := newNodeWithContent("a.js", "a.js", body, true)
	info := tree.NewAppTreeInfo()

	CreatePatchDiffInfo(info, app, patch, PatchOptions{PatchFileDiff: true})
	CreatePatchDiffInfo(info, app, patch, PatchOptions{PatchFileDiff: true})

	requireSingleDiffItem(t, info, tree.DiffSame, "static/a.js", "a.js",
		app.GetMd5OrInit(), patch.GetMd5OrInit())
}

// TestCreatePatchDiffInfoRecordsChangedItem 补丁更新、内容不同，要记 changed。
// 这是用户最该看到的一类：以前这一段只有「应用文件比补丁新」才写文本，
// 正常替换反而一条都不记，面板里只剩「内容相同」的噪音。
func TestCreatePatchDiffInfoRecordsChangedItem(t *testing.T) {
	app := newNodeWithContent("a.js", "static/a.js", []byte("old"), false)
	patch := newNodeWithContent("a.js", "a.js", []byte("new"), true)
	app.SetModifyTime(time.Date(2026, 11, 5, 9, 0, 0, 0, time.Local))
	patch.SetModifyTime(time.Date(2026, 11, 5, 11, 0, 0, 0, time.Local))
	info := tree.NewAppTreeInfo()

	CreatePatchDiffInfo(info, app, patch, PatchOptions{PatchFileDiff: true})

	if app.SameContent {
		t.Error("内容不同时不应打 SameContent 标记")
	}
	if patch.SameContent {
		t.Error("changed 分支不应给补丁侧留 SameContent 标记")
	}
	requireSingleDiffItem(t, info, tree.DiffChanged, "static/a.js", "a.js",
		app.GetMd5OrInit(), patch.GetMd5OrInit())
	if strings.Contains(info.PatchDiffInfo(), "比补丁新") {
		t.Errorf("补丁更新时不该出现「比补丁新」文本，实际: %q", info.PatchDiffInfo())
	}
}

// TestCreatePatchDiffInfoRecordsNewerItem 应用文件更新（或时间相等）时记 newer，
// 同时保留原有的中文提示文本 —— 结构化条目是给前端分组用的，不是替换文本。
func TestCreatePatchDiffInfoRecordsNewerItem(t *testing.T) {
	app := newNodeWithContent("a.js", "static/a.js", []byte("old"), false)
	patch := newNodeWithContent("a.js", "a.js", []byte("new"), true)
	tm := time.Date(2026, 11, 5, 11, 0, 0, 0, time.Local)
	app.SetModifyTime(tm)
	patch.SetModifyTime(tm)
	info := tree.NewAppTreeInfo()

	CreatePatchDiffInfo(info, app, patch, PatchOptions{PatchFileDiff: true})

	requireSingleDiffItem(t, info, tree.DiffNewer, "static/a.js", "a.js",
		app.GetMd5OrInit(), patch.GetMd5OrInit())
	if patch.SameContent {
		t.Error("newer 分支不应给补丁侧留 SameContent 标记")
	}
	if !strings.Contains(info.PatchDiffInfo(), "static/a.js") {
		t.Errorf("newer 分支仍应写原有提示文本，实际: %q", info.PatchDiffInfo())
	}
}

// TestResetPatchDiffInfoClearsCounter 「补丁信息」重算时必须把计数和结构化
// 条目一起归零。只清文本不清的话，换一个补丁包重新匹配，旧条目会混进新面板。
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
	if got := info.DiffItems(); len(got) != 0 {
		t.Errorf("重置后 DiffItems() 应为空，实际: %+v", got)
	}
}
