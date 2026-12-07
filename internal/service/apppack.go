package service

import (
	"os"
	"path/filepath"
	"time"

	"cn.cpoet.patch.assistant/internal/constant"
	"cn.cpoet.patch.assistant/internal/i18n"
	"cn.cpoet.patch.assistant/internal/model"
	"cn.cpoet.patch.assistant/internal/pack"
	"cn.cpoet.patch.assistant/internal/tree"
	"cn.cpoet.patch.assistant/internal/util"
)

// GetAppTreeInfo 从一个应用包（jar/zip）建树，并同步算好整包 hash。
//
// 移植自 Java AppPackService.getTreeNode(File)。
//
// 保真提示：根节点是【文件节点】而不是目录节点 —— Java 用 `new FileNode()`
// 并把 file 指到那个 jar 上，所以 rootNode.isDir() 返回 false。
// 这一点会影响 GetNodePathByParent 的判断，别"顺手"改成目录节点。
//
// 注意：这里**必须**把 hash 算完后才返回 —— 调用方（GUI 的后台加载、CLI、
// 各单测）都假定拿到手时 md5 / AppPackSign 已经就绪。GUI 想"秒开窗口"
// 请走 GetAppTreeInfoDeferred + ApplyAppHash 两步，不要改这里。
func GetAppTreeInfo(filePath string) (*tree.AppTreeInfo, error) {
	info, err := GetAppTreeInfoDeferred(filePath)
	if err != nil {
		return nil, err
	}
	hashInfo, err := GetAppHashInfo(filePath)
	if err != nil {
		return nil, err
	}
	ApplyAppHash(info, filePath, hashInfo)
	return info, nil
}

// GetAppTreeInfoDeferred 只建树、**不算任何 md5**（整包与逐节点都不算）。
//
// 给 GUI 的"先开窗口、后补摘要"用：读中央目录只要几 KB，毫秒级返回；
// 真正耗时的整包 md5+sha1 与逐条目 md5 都交给后台 goroutine（见
// gui/apphash.go）。
//
// 注意根节点 md5 这里留空，不再是"占位串"。以前塞 32 个 0 是为了挡
// toView 里的 GetMd5OrInit 同步读取；现在 toView 改走 appHashMd5，不会
// 触发读取，空串反而更干净 —— 界面在后台算完前那一列是空的，不会像
// 占位串那样显示成一排 0 误导用户。
func GetAppTreeInfoDeferred(filePath string) (*tree.AppTreeInfo, error) {
	info, err := os.Stat(filePath)
	if err != nil {
		return nil, err
	}
	// 对应 Java `file.getPath()` —— Windows 下把 '/' 换成 '\'，
	// 这个值会进根节点 Path 与签名里的 originAppPath。
	filePath = util.ToPlatformPath(filePath)

	treeInfo := tree.NewAppTreeInfo()
	rootNode := tree.NewFile(filepath.Base(filePath), filePath, info.Size(), info.ModTime(),
		&tree.FileSource{Path: filePath}, false)
	rootNode.Type = constant.TreeNodeTypeRoot
	// md5 留空：toView 已不再调 GetMd5OrInit，不会触发同步读取。
	rootNode.SetSize(info.Size())
	treeInfo.SetRootNode(rootNode)

	/* ⚠️ 这里**不能**用 BuildZipTreeFromReader（那是 `io.ReadAll`）：
	   它会把整个包读进内存并钉住整棵树的寿命。用户 2026-10-26 报障
	   "打开包之后占用 400 多内存" —— 测试包 1.jar 有 **143MB**，光那一份
	   []byte 就 143MB，加上 WebView2 自己的开销正好 400MB 上下。

	   BuildZipTreeFromPath 只读中央目录（几 KB），条目内容等预览 / 反编译 /
	   算 md5 时才读，而且是"每次读开一次文件、读完就关"——树既不占内存，
	   也不长期持有句柄（句柄问题见 pack.BuildZipTreeFromPath 的注释）。 */
	sub, err := pack.BuildZipTreeFromPath(filePath, info.Size(), false)
	if err != nil {
		return nil, err
	}
	for _, child := range sub.Children {
		rootNode.AddChild(child)
	}
	return treeInfo, nil
}

// GetAppHashInfo 流式计算整包的 长度 + md5 + sha1。
//
// 从 GetAppTreeInfo 里拆出来的纯计算函数（无共享状态），可以在后台
// goroutine 里安全地调用。结果由调用方通过 ApplyAppHash 回填。
func GetAppHashInfo(filePath string) (util.HashResult, error) {
	f, err := os.Open(util.ToPlatformPath(filePath))
	if err != nil {
		return util.HashResult{}, err
	}
	defer f.Close()
	return util.GetHashInfo(f)
}

// ApplyAppHash 把算好的整包 hash 回填到树上（md5 / size / 包签名）。
//
// 调用方必须保证此时没有别的 goroutine 在读这棵树 —— GUI 侧只在
// GetState / RunPatch 的绑定调用线程里回填，后台 goroutine 不碰树。
func ApplyAppHash(info *tree.AppTreeInfo, filePath string, h util.HashResult) {
	if info == nil {
		return
	}
	filePath = util.ToPlatformPath(filePath)
	if root := info.RootNode(); root != nil {
		root.SetSize(int64(h.Length))
		root.SetMd5(h.Md5)
	}
	info.SetAppPackSign(&model.AppPackSign{
		Md5:  h.Md5,
		Sha1: h.Sha1,
		Path: filePath,
	})
}

// CreatePatchDiffInfo 记录"补丁文件与应用文件其实没变化"的提示。
//
// 移植自 Java AppPackService.createPatchDiffInfo。这是给打补丁的人看的
// 风险提示，两种情形：
//
//  1. 两边内容 md5 相同 → 提示"是同一个文件"（说明补丁打上去等于没打）；
//  2. 应用文件的修改时间【不早于】补丁文件的修改时间 → 提示"应用比补丁新"
//     （说明应用侧可能已经被改过，再打这个补丁会覆盖掉别人的改动）。
//
// 注意第 2 条只在两个时间都非空时才判，且用的是 !isBefore（>=），
// 也就是时间【相等】也会提示。
func CreatePatchDiffInfo(appTreeInfo *tree.AppTreeInfo, appNode, patchNode *tree.Node, opts PatchOptions) {
	if !opts.PatchFileDiff || appTreeInfo == nil {
		return
	}
	appMd5 := appNode.GetMd5OrInit()
	patchMd5 := patchNode.GetMd5OrInit()
	// 任一侧没有 md5 就别比：**目录**的 GetMd5OrInit 恒为空（ConsumeBytes 对
	// 目录直接返回），两个空串相等会得出一条"是同一个文件"的假提示。整包套用
	// 时会走到每个目录上，不挡的话提示里会塞满目录名。
	if appMd5 == "" || patchMd5 == "" {
		return
	}
	if appMd5 == patchMd5 {
		// 打上「内容相同」标记并计数：这个节点照样算一次「修改」（打包时确实
		// 会重写它），但界面上要能看出这一次覆盖没有任何实际效果 —— 否则
		// 底部「1 修改」会和这句话互相矛盾（见 tree.Node.SameContent）。
		//
		// 两侧都要标：前端的「= 内容相同 / ≠ 内容不同」徽标读的是各自节点的
		// sameContent。早期只标应用侧，于是 md5 明明相等，左树显示"内容相同"、
		// 右树却因为 patchNode.SameContent 为 false 落进 mod 分支显示"内容不同"。
		patchNode.SameContent = true
		// 先看标记再计数：同一轮里若因续匹配重复走到这里，计数只加一次。
		if !appNode.SameContent {
			appNode.SameContent = true
			appTreeInfo.IncrSameContent()
			appTreeInfo.AppendDiffItem(tree.DiffItem{
				Kind: tree.DiffSame, AppPath: appNode.Path, PatchPath: patchNode.Path,
				AppMd5: appMd5, PatchMd5: patchMd5,
			})
		}
		appTreeInfo.AppendPatchDiffInfo(i18n.Tr(opts.LangCode, "app.service.app-pack.diff-file-tip.hash",
			appNode.Path, patchNode.Path))
		return
	}
	// 内容不等：补丁侧若残留上一轮的「内容相同」标记，右树会错误地继续显示
	// "内容相同"而漏掉真正的差异。这里直接按当前 md5 结论覆盖掉。
	patchNode.SameContent = false
	// 内容确实不同：这才是"真正会被改掉"的文件，前端要在面板/树上醒目标出。
	// 原版这一段只有在"应用文件不比补丁旧"时才记一条时间提示；补丁更新的
	// 正常情况反而什么都不记，面板于是只剩"内容相同"的噪音（2026-12-01 修）。
	appModifyTime := appNode.ModifyTime()
	patchModifyTime := patchNode.ModifyTime()
	if !appModifyTime.IsZero() && !patchModifyTime.IsZero() && !appModifyTime.Before(patchModifyTime) {
		appTreeInfo.AppendPatchDiffInfo(i18n.Tr(opts.LangCode, "app.service.app-pack.diff-file-tip.time",
			appNode.Path, formatDateTime(appModifyTime),
			patchNode.Path, formatDateTime(patchModifyTime)))
		appTreeInfo.AppendDiffItem(tree.DiffItem{
			Kind: tree.DiffNewer, AppPath: appNode.Path, PatchPath: patchNode.Path,
			AppMd5: appMd5, PatchMd5: patchMd5,
		})
		return
	}
	appTreeInfo.AppendDiffItem(tree.DiffItem{
		Kind: tree.DiffChanged, AppPath: appNode.Path, PatchPath: patchNode.Path,
		AppMd5: appMd5, PatchMd5: patchMd5,
	})
}

// formatDateTime 按 "yyyy-MM-dd HH:mm:ss" 格式化。
// 对应 Java DateUtil.formatDateTime。
func formatDateTime(t time.Time) string { return t.Format(dateTimeLayout) }

// dateTimeLayout 与 Java DateUtil.DATE_TIME_FORMAT 一致。
const dateTimeLayout = "2006-01-02 15:04:05"
