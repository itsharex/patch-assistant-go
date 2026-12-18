package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"cn.cpoet.patch.assistant/internal/tree"
)

// 前端资源在 dist 里原样嵌入 exe（wails.json 的 frontend:build 是空串，
// `wails build` 只打印 "No Build command. Skipping."），所以 dist 里的文件
// 就是运行时真正跑的代码 —— 没有编译期检查兜底，只能靠测试盯。

func frontendPath(name string) string {
	return filepath.Join("frontend", "dist", name)
}

func readFrontend(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(frontendPath(name))
	if err != nil {
		t.Fatalf("读不到 %s: %v", name, err)
	}
	return string(b)
}

// TestAppJSIsSyntacticallyValid 用 node --check 给 app.js 做语法校验。
//
// 为什么值得单开一条：app.js 是**唯一**的前端源文件，它一旦有语法错误，
// 浏览器会整份不执行 —— 页面照常渲染（HTML/CSS 是好的），但所有事件绑定
// 全没了：工具栏按钮没反应、右键菜单不出来、`initDrop()` 没跑于是
// `window.runtime.OnFileDrop` 没注册，把 jar 拖进窗口就落到浏览器默认
// 行为上、变成"下载"。
//
// 这种"看起来正常、其实全哑"的故障极难定位 —— 2026-10-20 真实踩过：
// `renderTempPatch()` 收尾之后多留了一段重复尾巴，整份 app.js 解析失败，
// 用户第一反应就是"拖进去让我下载"。
//
// 机器上没有 node 就跳过：这条只做语法体检，不该给项目引入构建依赖。
func TestAppJSIsSyntacticallyValid(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("没有 node，跳过 app.js 语法校验")
	}
	out, err := exec.Command(node, "--check", frontendPath("app.js")).CombinedOutput()
	if err != nil {
		t.Fatalf("app.js 语法错误（node --check 失败）：\n%s", out)
	}
}

// TestIndexHTMLReferencesAppJS 确认页面确实加载了 app.js。
//
// 有语法错误的 app.js 只是"不执行"，而**漏掉 script 标签**是同一个症状的
// 另一种成因（页面好看、什么都没反应）。两种都在这条测试的射程内。
func TestIndexHTMLReferencesAppJS(t *testing.T) {
	html := readFrontend(t, "index.html")
	if !strings.Contains(html, `src="app.js"`) {
		t.Error("index.html 里没有 <script src=\"app.js\">：页面会渲染但完全没有交互")
	}
	if n := strings.Count(html, `src="app.js"`); n > 1 {
		t.Errorf("index.html 里 app.js 被引用了 %d 次：重复加载会让 init() 跑两遍", n)
	}
}

// TestAppJSIDSexist 确认 `$('id')` 引用的元素真的存在。
//
// `$` 就是 getElementById，取不到返回 null —— 后面 `.addEventListener`
// 立刻抛 TypeError，而这个异常会**中断整个 init()**：在它之后绑定的
// 功能（包括拖放）全部失效，界面却看不出任何异常。
//
// 有一批元素是运行时才建的（查找栏、跳转行列弹窗、内容预览窗口的
// 十六进制提示），所以除了 index.html 也接受 app.js 里的动态创建
// （`id="x"` 模板串 / `el.id = 'x'`）。
func TestAppJSIDSexist(t *testing.T) {
	js := readFrontend(t, "app.js")
	html := readFrontend(t, "index.html")

	ref := regexp.MustCompile(`\$\('([^']+)'\)`)
	var missing []string
	seen := map[string]bool{}
	for _, m := range ref.FindAllStringSubmatch(js, -1) {
		id := m[1]
		if seen[id] {
			continue
		}
		seen[id] = true
		if strings.Contains(html, `id="`+id+`"`) {
			continue
		}
		// 运行时创建：模板串里的 id="x"，或 xx.id = 'x'
		if strings.Contains(js, `id="`+id+`"`) || strings.Contains(js, `.id = '`+id+`'`) {
			continue
		}
		missing = append(missing, id)
	}
	if len(missing) > 0 {
		t.Errorf("app.js 引用了不存在的元素 id（会在 init() 里抛 TypeError，拖放等功能随之失效）: %v", missing)
	}
}

// TestPaneDeclaresDropTarget 盯住拖放的落点标记。
//
// Wails 的落点判定是「光标下最深那个元素的 `--wails-drop-target` 计算值
// 必须等于 drop」（见 v2 的 draganddrop.js checkStyleDropTarget）。自定义
// 属性会继承，所以只要 .pane 上有这一行，面板里的树行也算落点。
//
// 把它删掉不会有任何报错 —— 拖到面板上就是"什么都不发生"。所以钉一下。
func TestPaneDeclaresDropTarget(t *testing.T) {
	css := readFrontend(t, "app.css")
	if !strings.Contains(css, "--wails-drop-target: drop") {
		t.Error("app.css 里没有 `--wails-drop-target: drop`：Wails 不会把面板当成拖放落点")
	}
	// 高亮规则必须挂在 .pane 上。写成裸的 .wails-drop-target-active 会让
	// 面板里每一行都亮（Wails 会把 class 加到落点及其所有带该属性的祖先）。
	if !strings.Contains(css, ".pane.wails-drop-target-active") {
		t.Error("app.css 里没有 `.pane.wails-drop-target-active`：拖入时的高亮会写到每一行上")
	}
}

// TestPatchTreeDirIsDraggable 盯住补丁树的**目录**能被拖到应用树。
//
// 前端静态资源包常解出一个 static 目录，用户要把它拖到左侧同名目录上按名字
// 替换里面的文件 —— 后端 ApplyPatchNodesToApp 的 matchWithDir 分支就是干这个的。
// 2026-12-01 之前前端一刀切用 `!node.dir` 把目录也挡掉了，按住完全没反应，
// 而后端能力一直在，属于前后端能力错位。这里钉住判定表达式，防回退。
func TestPatchTreeDirIsDraggable(t *testing.T) {
	js := readFrontend(t, "app.js")
	// 补丁树分支不能再带 !node.dir —— 目录必须能拖。
	want := "(treeKey === 'patch' || !node.dir)"
	if !strings.Contains(js, want) {
		t.Errorf("app.js 可拖判定里没有 `%s`：补丁树的目录将拖不动", want)
	}
	// 补丁树目录按 Ctrl 不能走拖出（后端 StartDragOut 明确拒绝目录）。
	if !strings.Contains(js, "e.ctrlKey && !node.dir") {
		t.Error("补丁树目录的 Ctrl 拖出没被禁用：会弹一个必然失败的后端错误")
	}
}

// TestDiffPanelGroupsStructuredItems 盯住 A+B 方案的前端落地。
//
// 用户选的是「面板分组（差异置顶 / 相同折叠）+ 树上徽标」：
//   - 后端给 diffItems，前端要真的读它；
//   - changed/newer 进「有差异」组，same 进折叠组；
//   - MOD 行要么「= 内容相同」、要么「≠ 内容不同」，不能两种都不显示。
//
// dist 是原样嵌入的，没有编译期检查，只能静态钉住这些字符串。
func TestDiffPanelGroupsStructuredItems(t *testing.T) {
	js := readFrontend(t, "app.js")
	html := readFrontend(t, "index.html")
	css := readFrontend(t, "app.css")

	checks := []struct {
		file string
		src  string
		want string
		why  string
	}{
		{"app.js", js, "function renderInfoBody(s) {", "缺少分组渲染函数"},
		{"app.js", js, "var items = s.diffItems || [];", "前端没有读取结构化 diffItems"},
		{"app.js", js, "host.textContent = patchInfoText(s);", "没有 diffItems 时应退回原纯文本"},
		{"app.js", js, "it.kind === 'changed' || it.kind === 'newer'", "changed/newer 没进「有差异」组"},
		{"app.js", js, "it.kind === 'same'", "same 没进「内容相同」组"},
		{"app.js", js, "it.appMd5", "前端没读条目里的应用 md5"},
		{"app.js", js, "it.patchMd5", "前端没读条目里的补丁 md5"},
		{"app.js", js, "info-same-md5", "「内容相同」行没显示 md5"},
		{"app.js", js, "info-diff-md5", "「有差异」行没显示两侧 md5"},
		{"app.css", css, ".info-same-md5 {", "「内容相同」行的 md5 没有样式"},
		{"app.css", css, ".info-diff-md5 {", "「有差异」行的 md5 没有样式"},
		{"app.js", js, "if (changed.length) {", "有差异 0 项时仍会渲染空表头"},
		{"app.js", js, "addGridHead('info-grid-diff',", "「有差异」组缺少四列表头"},
		{"app.js", js, "['类型', '文件', '应用 md5', '补丁 md5']", "四列表头列名不对"},
		{"app.js", js, "addGridHead('info-grid-same', ['文件', 'md5'])", "「内容相同」组缺少两列表头"},
		{"app.css", css, ".info-grid-diff {", "差异行没有定宽四列"},
		{"app.css", css, ".info-grid-same {", "相同行没有定宽两列"},
		{"app.css", css, ".info-grid-head {", "列头没有对齐规则"},
		{"app.js", js, "list.hidden = true;", "「内容相同」组默认没有折叠"},
		{"app.js", js, "renderInfoBody(s);", "apply() 没调用分组渲染，面板仍是纯文本"},
		{"app.js", js, "node.type === 'mod'", "「内容不同」徽标没限定在 MOD 行"},
		{"app.js", js, "dc.className = 'tag-changed';", "缺少「内容不同」徽标 class"},
		{"app.js", js, "dc.textContent = '≠ 内容不同';", "缺少「内容不同」徽标文案"},
		{"app.css", css, ".tag-changed {", "「内容不同」徽标没有样式"},
		{"app.css", css, "--tag-diff:", "缺少「内容不同」标签的专用色变量（A 版配色）"},
		{"app.css", css, "--tag-same:", "缺少「内容相同」标签的专用色变量（A 版配色）"},
		{"app.css", css, "color: var(--tag-diff);", "「内容不同」标签没用专用文字色"},
		{"app.css", css, "background: var(--tag-diff-bg);", "「内容不同」标签没用专用底色"},
		{"app.css", css, "border: 1px solid var(--tag-diff-edge);", "「内容不同」标签没用专用边框色"},
		{"app.css", css, "color: var(--tag-same);", "「内容相同」标签没用专用文字色"},
		{"app.css", css, "background: var(--tag-same-bg);", "「内容相同」标签没用专用底色"},
		{"app.css", css, "border: 1px solid var(--tag-same-edge);", "「内容相同」标签没用专用边框色"},
		{"app.css", css, ".info-diff-row {", "「有差异」行没有强调样式"},
		{"app.css", css, ".info-same-list[hidden] { display: none; }", "折叠组没有隐藏规则"},
		{"index.html", html, `<div class="info-body" id="info-body"></div>`, "info-body 仍是 <pre>，无法承载分组节点"},
	}
	for _, c := range checks {
		if !strings.Contains(c.src, c.want) {
			t.Errorf("%s 里缺少 `%s`：%s", c.file, c.want, c.why)
		}
	}
	if strings.Contains(js, "md5 = md5 + ' → '") {
		t.Error("差异行还在用箭头把两个 md5 拼成一串：C 版要分列显示")
	}
	if strings.Contains(html, `<pre class="info-body"`) {
		t.Error("index.html 里还留着 <pre class=\"info-body\">：分组 DOM 会被当成纯文本容器")
	}
	for _, fn := range []string{"function renderInfoBody(", "function baseName("} {
		if n := strings.Count(js, fn); n != 1 {
			t.Errorf("app.js 里 %s 出现 %d 次，期望 1 次：重复定义会让后一个覆盖前一个", fn, n)
		}
	}
}

// TestDroppedFileRowClickLocates 钉住右侧「拖入的文件」清单的点击定位。
//
// 真实报障：替换两个文件后重新加载 jar，点右侧那两条记录，界面毫无反应，
// 看起来就是"关联不到 jar 里的文件"。根因是 markDropFile 把目标包内路径
// 写进 f.target 却从没人读 —— 清单行只有 dragstart、没有 click 处理。
//
// 这里盯三件事：行上绑了 click、点它会走 locateDroppedFile、后者用 f.target
// 去应用树里定位（没定位过的再用文件名反查兜底）。删任何一处都会让点击
// 重新变成哑的，而语法/ID 检查都发现不了。
func TestDroppedFileRowClickLocates(t *testing.T) {
	// app.js 是 CRLF（新插入的行可能是 LF），统一成 LF 再做多行匹配。
	js := strings.ReplaceAll(readFrontend(t, "app.js"), "\r\n", "\n")
	for _, c := range []struct {
		want string
		why  string
	}{
		{"function locateDroppedFile(f) {", "缺少点击定位的实现函数"},
		{"li.addEventListener('click', function () {\n        locateDroppedFile(f);", "拖入文件行没绑 click → 点了没反应"},
		{"revealByPath('app', f.target)", "没有用记住的目标路径去应用树定位"},
		{"call('FindAppCandidates', name)", "未定位的记录没有按文件名反查兜底"},
	} {
		if !strings.Contains(js, c.want) {
			t.Errorf("app.js 里缺少 `%s`：%s", c.want, c.why)
		}
	}
	// f.target 必须被读：以前它只写不读正是这次的 bug，别再退化回去。
	if strings.Count(js, "f.target") < 2 {
		t.Errorf("f.target 只在 %d 处出现，期望至少 2 处（写入 + 读取）：目标路径没被用上", strings.Count(js, "f.target"))
	}
}

// TestStateExposesDiffItemsToFrontend 盯住后端到前端的数据契约：
// State 要把 AppTreeInfo 的结构化条目序列化成 diffItems[kind/appPath/patchPath]。
func TestStateExposesDiffItemsToFrontend(t *testing.T) {
	appGo, err := os.ReadFile("app.go")
	if err != nil {
		t.Fatalf("读不到 app.go: %v", err)
	}
	if !strings.Contains(string(appGo), "s.DiffItems = a.appTreeInfo.DiffItems()") {
		t.Error("state() 没有把 DiffItems 带进 State：前端永远拿不到比对结果")
	}

	b, err := json.Marshal(State{DiffItems: []tree.DiffItem{{
		Kind: tree.DiffChanged, AppPath: "static/a.js", PatchPath: "a.js",
		AppMd5: "aaa", PatchMd5: "bbb",
	}}})
	if err != nil {
		t.Fatalf("序列化 State 失败: %v", err)
	}
	var got struct {
		DiffItems []struct {
			Kind      string `json:"kind"`
			AppPath   string `json:"appPath"`
			PatchPath string `json:"patchPath"`
			AppMd5    string `json:"appMd5"`
			PatchMd5  string `json:"patchMd5"`
		} `json:"diffItems"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("反序列化 State 失败: %v", err)
	}
	if len(got.DiffItems) != 1 {
		t.Fatalf("JSON 里 diffItems 有 %d 条，期望 1 条: %s", len(got.DiffItems), b)
	}
	item := got.DiffItems[0]
	if item.Kind != "changed" || item.AppPath != "static/a.js" || item.PatchPath != "a.js" ||
		item.AppMd5 != "aaa" || item.PatchMd5 != "bbb" {
		t.Errorf("diffItems JSON 字段不符，实际: %s", b)
	}
}
