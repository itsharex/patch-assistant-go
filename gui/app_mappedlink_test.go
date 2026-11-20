package main

import (
	"testing"
	"time"

	"cn.cpoet.patch.assistant/internal/tree"
)

// TestMappedLinkDomUsesDisplayOrder 钉住"连线端点的 dom 路径必须用显示顺序"。
//
// 前端 makeRow 拿 toView 给出的 children 数组按下标算 dom（`r/0/1` 这种），
// 后端 collectDomPaths / collectMappedLinks 若走 n.Children 的物理顺序
// （zip 条目顺序），物理序≠显示序时端点就指向另一行，结果一条线都画不出来
// （用户 2026-11-20 报障"点击文件后没有连线提示"）。
//
// 这里构造物理序与显示序相反的两棵树：应用根下物理序是 b.js、a.js，
// 显示序应是 a.js、b.js。补丁的 a.js 映射到应用 a.js，连线 AppDom 必须是 r/0。
func TestMappedLinkDomUsesDisplayOrder(t *testing.T) {
	appRoot := tree.NewDir("app", "app", false)
	b := tree.NewFile("b.js", "b.js", 1, time.Time{}, nil, false)
	a := tree.NewFile("a.js", "a.js", 1, time.Time{}, nil, false)
	appRoot.AddChild(b) // 物理 0 —— 但显示应在后
	appRoot.AddChild(a) // 物理 1 —— 但显示应在前

	patchRoot := tree.NewDir("patch", "patch", true)
	pa := tree.NewFile("a.js", "a.js", 1, time.Time{}, nil, true)
	patchRoot.AddChild(pa)
	pa.MappedNode = a

	app := &App{
		appTreeInfo:   tree.NewAppTreeInfo(),
		patchTreeInfo: tree.NewPatchTreeInfo(),
	}
	app.appTreeInfo.SetRootNode(appRoot)
	app.patchTreeInfo.SetRootNode(patchRoot)

	dom := make(map[*tree.Node]string)
	collectDomPaths(appRoot, domRoot, dom)
	if got := dom[a]; got != "r/0" {
		t.Fatalf("a.js 的 dom 应为显示序 r/0，实际 %s（物理序是 r/1）", got)
	}
	if got := dom[b]; got != "r/1" {
		t.Fatalf("b.js 的 dom 应为显示序 r/1，实际 %s（物理序是 r/0）", got)
	}

	// toView 渲染出的顺序必须与 dom 编号一致 —— 这正是前端实际看到的顺序。
	view := app.toView(appRoot, nil)
	if len(view.Children) < 2 || view.Children[0].Name != "a.js" || view.Children[1].Name != "b.js" {
		t.Fatalf("toView 显示顺序应为 a.js, b.js，实际 %v", viewNames(view.Children))
	}

	links := app.collectMappedLinks()
	if len(links) != 1 {
		t.Fatalf("期望 1 条连线，实际 %d", len(links))
	}
	if links[0].AppDom != "r/0" {
		t.Fatalf("AppDom 应指向显示序第 0 个 a.js，实际 %s", links[0].AppDom)
	}
	if links[0].PatchDom != "r/0" {
		t.Fatalf("PatchDom 应为 r/0，实际 %s", links[0].PatchDom)
	}
}

// TestDisplayChildrenDirFirstAndNoMutation 钉住排序规则与"不改物理顺序"。
//
// 目录在前是 lessForDisplay 的核心规则；而 n.Children 是重打包写回的依据，
// 排序只能在副本上做。这两点写歪，前者让连线指错行，后者会改变打出的包。
func TestDisplayChildrenDirFirstAndNoMutation(t *testing.T) {
	root := tree.NewDir("r", "r", false)
	z := tree.NewFile("z.js", "z.js", 1, time.Time{}, nil, false)
	m := tree.NewDir("m", "m", false)
	root.AddChild(z) // 物理 0：文件在前
	root.AddChild(m) // 物理 1：目录在后（显示应反过来）

	got := displayChildren(root)
	if len(got) != 2 || got[0] != m || got[1] != z {
		t.Fatalf("显示顺序应为目录 m、文件 z.js，实际 %v", nodeNames(got))
	}
	if root.Children[0] != z || root.Children[1] != m {
		t.Fatal("displayChildren 改动了 n.Children（那是重打包的物理顺序）")
	}

	dom := make(map[*tree.Node]string)
	collectDomPaths(root, domRoot, dom)
	if dom[m] != "r/0" || dom[z] != "r/1" {
		t.Fatalf("dom 应按显示顺序：m=r/0, z.js=r/1，实际 m=%s z=%s", dom[m], dom[z])
	}
}

func viewNames(vs []*NodeView) []string {
	out := make([]string, 0, len(vs))
	for _, v := range vs {
		out = append(out, v.Name)
	}
	return out
}

func nodeNames(ns []*tree.Node) []string {
	out := make([]string, 0, len(ns))
	for _, n := range ns {
		out = append(out, n.Name)
	}
	return out
}
