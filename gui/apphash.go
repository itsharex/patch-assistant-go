package main

import (
	"context"

	"cn.cpoet.patch.assistant/internal/service"
	"cn.cpoet.patch.assistant/internal/tree"
	"cn.cpoet.patch.assistant/internal/util"
	"github.com/wailsapp/wails/v2/pkg/runtime"
)

// appHashReadyEvent 是"应用包内容摘要全部算完"的 Wails 事件名。
//
// 前端收到后重新拉一次 GetState，把占位的 md5 换成真值。
// 这是协议的一部分（前端 app.js 里按字面量订阅），别随意改。
const appHashReadyEvent = "app-hash-ready"

// appHashPayload 是事件载荷。保留 path 供前端判断是不是当前包，
// 避免"用户已经打开新包、旧包 hash 到货"时误刷新。
type appHashPayload struct {
	Path string `json:"path"`
	OK   bool   `json:"ok"`
	Md5  string `json:"md5"`
}

// appHashJob 是一次后台摘要任务的全部结果。
//
// 为什么要算所有节点的 md5，而不只是整包：
//   实测 30MB / 120 条目的包，建树 16ms、整包 hash 59ms，但 state() 里的
//   toView 对每个节点调 GetMd5OrInit() 触发逐条目解压算 md5，要 913ms ——
//   这才是"双击加载半天"的真正大头。只把整包 hash 挪后台没有意义。
//
// 并发约定：
//   - 后台 goroutine 遍历树、用 DigestReadOnly 算 md5，**不写任何节点**，
//     结果全存进本 job 的字段，然后 close(done) 建立 happens-before。
//   - 回填只发生在绑定线程（state()/RunPatch），由 appHashMu 保护幂等。
//   - toView 读 md5 走 appHashMd5，先确认 done 已关闭，因此读到的是完整结果。
type appHashJob struct {
	done chan struct{}

	info *tree.AppTreeInfo // 回填目标（用指针身份判断是否已被新包取代）
	path string

	// root 是整包 hash（md5/sha1/size + 包签名）。
	root util.HashResult
	// nodes 是每个文件节点的 md5。key 用节点指针 —— 同一棵树里节点唯一；
	// 换包会整体换 info，旧 job 直接作废，不会串到新树上。
	nodes map[*tree.Node]string

	// walkNodes 是【同步】抓好的节点指针快照（见 startAppHash）。
	// 后台 goroutine 只读这份快照、绝不遍历 Children，因此与前端的
	// ExpandNode/DeleteAppNode 等任何改树操作都不可能撞车。
	walkNodes []*tree.Node

	err     error
	applied bool

	// emit 在 job 创建时【同步】从 appHashEmitHook 捕获。
	// 不能在 goroutine 里现读那个全局变量：单测会在测试结束时把它换回原值
	// （Cleanup），而上一次的后台 goroutine 可能还没跑到发事件那一步 ——
	// 两边一个写全局、一个读全局，-race 必报。捕获到 job 里后，goroutine
	// 只读自己这份不可变引用，彻底断开与全局变量的竞争。
	emit func(context.Context, appHashPayload)
}

// appHashEmitHook 抽出真正的"发事件"那一步，便于单测替换成计数桩。
var appHashEmitHook = func(ctx context.Context, p appHashPayload) {
	if ctx == nil {
		return
	}
	runtime.EventsEmit(ctx, appHashReadyEvent, p)
}

// startAppHash 为刚打开的应用包起一个后台摘要任务。
//
// 调用时机：OpenAppPack 用 GetAppTreeInfoDeferred 建完树、把 a.appTreeInfo
// 指向新树之后。旧包的任务会被新 job 覆盖；旧 goroutine 到货时因为
// job.info 不再等于 a.appTreeInfo，回填会被跳过（见 applyAppHash）。
func (a *App) startAppHash(info *tree.AppTreeInfo, path string) {
	// 节点指针快照在【同步路径】上抓：此刻刚建完树、还没返回给前端，
	// 不可能有 ExpandNode / DeleteAppNode 在改树，遍历 Children 天然安全。
	// 若放到后台 goroutine 里遍历，就会与那些改树操作抢 Children。
	var walkNodes []*tree.Node
	if root := info.RootNode(); root != nil {
		collectNodePtrs(root, &walkNodes)
	}

	job := &appHashJob{
		done:      make(chan struct{}),
		info:      info,
		path:      path,
		nodes:     make(map[*tree.Node]string),
		walkNodes: walkNodes,
		emit:      appHashEmitHook, // 同步捕获，避免后台 goroutine 读可变全局
	}
	a.appHashMu.Lock()
	a.appHash = job
	a.appHashMu.Unlock()

	go func() {
		// 1) 整包 hash：md5 + sha1 + size，写包签名要用。
		rootHash, err := service.GetAppHashInfo(path)

		// 2) 逐节点 md5：原本 toView 同步做的那一大坨，现在搬到后台。
		//    用 DigestReadOnly 只算不写。遍历 Children 已在上面同步完成，
		//    这里只按快照算 md5（慢，要解压 zip 条目），完全不碰树结构，
		//    所以既不会阻塞界面、也不会和前端改树操作撞车。
		md5s := make(map[*tree.Node]string, len(job.walkNodes))
		for _, n := range job.walkNodes {
			// 根节点自身跳过（md5 由整包 hash 负责，别把几百 MB 再读一遍）。
			if tree.IsRootNode(n) {
				continue
			}
			if md5, _, e := n.DigestReadOnly(); e == nil && md5 != "" {
				md5s[n] = md5
			}
		}

		job.root = rootHash
		job.nodes = md5s
		job.err = err
		close(job.done) // 上面三笔写入由此对所有接收方可见

		job.emit(a.ctx, appHashPayload{
			Path: path,
			OK:   err == nil,
			Md5:  rootHash.Md5,
		})
	}()
}

// collectNodePtrs 在持 treeMu 的前提下遍历整棵树，只把节点指针收进 out。
//
// 刻意【只做指针游走、不读内容不算 md5】：这一步快（纯内存），可以安全地在
// 锁内跑；真正慢的 DigestReadOnly 放到锁外做（见 startAppHash）。这样既避开
// 与 ExpandNode 写 Children 的竞态，又不会因为摘要把界面卡住。
func collectNodePtrs(n *tree.Node, out *[]*tree.Node) {
	if n == nil {
		return
	}
	*out = append(*out, n)
	for _, child := range n.Children {
		collectNodePtrs(child, out)
	}
}

// applyAppHash 把已完成的摘要结果回填到当前树。
//
// 非阻塞：算完才回填，没算完直接用占位值出状态；前端收到
// app-hash-ready 会再拉一次拿到真值。
// 幂等：applied 置位后不再重复回填。
func (a *App) applyAppHash() {
	a.appHashMu.Lock()
	defer a.appHashMu.Unlock()

	job := a.appHash
	if job == nil {
		return
	}
	select {
	case <-job.done:
		// root / nodes / err 可见。
	default:
		return
	}
	// 旧包的任务被新包取代 —— 绝不把 A 的 hash 写到 B 的树上。
	if job.applied || job.info != a.appTreeInfo {
		return
	}

	if job.err == nil {
		service.ApplyAppHash(job.info, job.path, job.root)
		// 逐节点回填：用 SetMd5，不触发读取。toView 之后读到真值。
		for node, md5 := range job.nodes {
			node.SetMd5(md5)
		}
	}
	job.applied = true
}

// appHashMd5 返回节点已算好的 md5；后台结果就绪时优先用它。
//
// toView 调这个替代 n.GetMd5OrInit()：后者在 md5 为空时会同步解压整包，
// 是"双击卡半天"的元凶。这里只读 job 里预算好的结果，永不触发读取。
//
// 注意不持 appHashMu：job 的字段在 close(done) 前写完，本函数先用 select
// 观察 done 才读，happens-before 已建立；观察不到就直接返回节点现值。
func (a *App) appHashMd5(n *tree.Node) string {
	job := a.appHash
	if job == nil {
		return n.Md5 // 没有后台任务（测试直造树）：退回节点现值
	}
	select {
	case <-job.done:
		if job.info != a.appTreeInfo {
			return n.Md5
		}
		if md5, ok := job.nodes[n]; ok {
			return md5
		}
		return n.Md5
	default:
		return n.Md5 // 还没算完：占位值 / 空串，绝不触发同步读取
	}
}

// waitAppHash 阻塞等到当前应用包摘要算完并回填。
//
// 只在 RunPatch 里调用：包签名（OriginAppMd5/Sha1/Size）要写进产物，
// 不能在 hash 还是占位值时就放行。绝大多数场景此时早已算完。
func (a *App) waitAppHash() {
	a.appHashMu.Lock()
	job := a.appHash
	a.appHashMu.Unlock()
	if job == nil {
		return
	}
	<-job.done
	a.applyAppHash()
}
