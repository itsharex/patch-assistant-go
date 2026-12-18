package main

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"cn.cpoet.patch.assistant/internal/service"
	"cn.cpoet.patch.assistant/internal/tree"
	"cn.cpoet.patch.assistant/internal/util"
)

// apphashFixture 造一个小应用包，返回路径与整包真 md5。
func apphashFixture(t *testing.T) (string, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "app.jar")
	writeZip(t, path, map[string]string{
		"BOOT-INF/classes/a.class": "class-bytes-a",
		"META-INF/MANIFEST.MF":     "Manifest-Version: 1.0\n",
	})
	h, err := service.GetAppHashInfo(path)
	if err != nil {
		t.Fatalf("算夹具 hash 失败: %v", err)
	}
	return path, h.Md5
}

// hashEventSink 是线程安全的事件桩。
//
// 为什么不能像以前那样直接返回 *[]appHashPayload：事件钩子在 close(done)
// 【之后】才调用（见 startAppHash），而 waitAppHash() 只等 done —— 它可能先
// 返回，测试就去读那张还在被后台 goroutine append 的切片，-race 必报。
// 这里用 mutex 保护读写，并用 ch 通知"到了一条"，让测试能等到事件真的到货。
type hashEventSink struct {
	mu  sync.Mutex
	got []appHashPayload
	ch  chan struct{}
}

func (s *hashEventSink) add(p appHashPayload) {
	s.mu.Lock()
	s.got = append(s.got, p)
	s.mu.Unlock()
	select {
	case s.ch <- struct{}{}:
	default:
	}
}

// wait 等到至少 n 条事件（或超时），返回当前快照的副本。
func (s *hashEventSink) wait(n int, d time.Duration) []appHashPayload {
	deadline := time.Now().Add(d)
	for {
		s.mu.Lock()
		snap := append([]appHashPayload(nil), s.got...)
		s.mu.Unlock()
		if len(snap) >= n || time.Now().After(deadline) {
			return snap
		}
		select {
		case <-s.ch:
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// stubAppHashEvents 把事件钩子换成计数桩，测试结束自动还原。
func stubAppHashEvents(t *testing.T) *hashEventSink {
	t.Helper()
	s := &hashEventSink{ch: make(chan struct{}, 16)}
	orig := appHashEmitHook
	appHashEmitHook = func(_ context.Context, p appHashPayload) { s.add(p) }
	t.Cleanup(func() { appHashEmitHook = orig })
	return s
}

// 核心回归：Deferred 建树后立刻 state()，不能触发任何整包/逐节点读取。
// 做法是"节点 md5 全空"——若 toView 仍调 GetMd5OrInit，这里就会算出真值，
// 测试即失败。这正是原实现 30MB 包要 900ms 的元凶。
func TestDeferredStateDoesNotComputeMd5(t *testing.T) {
	path, _ := apphashFixture(t)
	info, err := service.GetAppTreeInfoDeferred(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.RootNode().Md5; got != "" {
		t.Fatalf("Deferred 根节点 md5 应为空串，得到 %q", got)
	}

	app := newAppZh()
	app.appTreeInfo = info
	app.appPath = path
	st := app.state()

	var walk func(n *tree.Node)
	walk = func(n *tree.Node) {
		if n == nil {
			return
		}
		if !tree.IsRootNode(n) && n.Md5 != "" {
			t.Errorf("节点 %s 的 md5 在 state() 后被算出来了(%s)，说明仍在同步读取", n.Name, n.Md5)
		}
		for _, c := range n.Children {
			walk(c)
		}
	}
	walk(info.RootNode())
	if st.AppTree == nil {
		t.Fatal("状态里应用树不应为空")
	}
}

// ApplyAppHash 把真值写回根节点 md5/size 与包签名。
func TestApplyAppHashFillsSign(t *testing.T) {
	path, wantMd5 := apphashFixture(t)
	info, err := service.GetAppTreeInfoDeferred(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := service.GetAppHashInfo(path)
	if err != nil {
		t.Fatal(err)
	}
	service.ApplyAppHash(info, path, h)

	if got := info.RootNode().Md5; got != wantMd5 {
		t.Fatalf("回填后 md5 = %q，期望 %q", got, wantMd5)
	}
	sign := info.AppPackSign()
	if sign == nil || sign.Md5 != wantMd5 || sign.Sha1 == "" {
		t.Fatalf("包签名未就绪: %+v", sign)
	}
	if got := info.RootNode().GetSizeOrInit(); got != int64(h.Length) {
		t.Fatalf("size = %d，期望 %d", got, h.Length)
	}
}

// GetAppTreeInfo（CLI 用）仍是同步完整版：拿到的签名必须已经算好。
func TestGetAppTreeInfoStillSynchronous(t *testing.T) {
	path, wantMd5 := apphashFixture(t)
	info, err := service.GetAppTreeInfo(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.AppPackSign() == nil || info.AppPackSign().Md5 != wantMd5 {
		t.Fatalf("同步版签名缺失或不匹配: %+v", info.AppPackSign())
	}
}

// 后台算完后，state() 必须能拿到逐节点真 md5（appHashMd5 生效）。
func TestAppHashFillsNodeMd5AfterReady(t *testing.T) {
	path, wantRoot := apphashFixture(t)
	stubAppHashEvents(t)
	app := newAppZh()

	if _, err := app.OpenAppPack(path); err != nil {
		t.Fatal(err)
	}
	app.waitAppHash()
	st := app.state()

	// 根节点真 md5
	if st.AppTree == nil || st.AppTree.Md5 != wantRoot {
		t.Fatalf("根节点 md5 = %q，期望 %q", st.AppTree.Md5, wantRoot)
	}
	// 每个文件节点都有真 md5（32 位十六进制）
	filled := 0
	var walk func(n *tree.Node)
	walk = func(n *tree.Node) {
		if n == nil {
			return
		}
		if !n.Dir() && !tree.IsRootNode(n) {
			if len(n.Md5) == 32 {
				filled++
			} else {
				t.Errorf("文件节点 %s md5 未回填: %q", n.Name, n.Md5)
			}
		}
		for _, c := range n.Children {
			walk(c)
		}
	}
	walk(app.appTreeInfo.RootNode())
	if filled == 0 {
		t.Fatal("没有任何文件节点被回填 md5")
	}
}

// 旧包的后台 hash 到货后，不能把结果写到已切到的新包上。
func TestAppHashStaleJobDoesNotOverwrite(t *testing.T) {
	p1, md5a := apphashFixture(t)
	p2, _ := apphashFixture(t)

	stubAppHashEvents(t)
	app := newAppZh()

	if _, err := app.OpenAppPack(p1); err != nil {
		t.Fatal(err)
	}
	app.waitAppHash()
	infoA := app.appTreeInfo

	// 切到包 B：当前树换成 B，但 appHash 里留着"已完成"的 A job。
	infoB, err := service.GetAppTreeInfoDeferred(p2)
	if err != nil {
		t.Fatal(err)
	}
	app.appTreeInfo = infoB
	stale := &appHashJob{
		done:  make(chan struct{}),
		info:  infoA,
		path:  p1,
		root:  util.HashResult{Md5: md5a},
		nodes: make(map[*tree.Node]string),
	}
	close(stale.done)
	app.appHashMu.Lock()
	app.appHash = stale
	app.appHashMu.Unlock()

	app.applyAppHash()
	if got := infoB.RootNode().Md5; got != "" {
		t.Fatalf("旧包 hash 污染了新包，md5 = %q", got)
	}
}

// waitAppHash 会等到后台摘要完成并回填，保证打补丁前签名/状态就绪。
func TestWaitAppHashFillsBeforePatch(t *testing.T) {
	path, wantMd5 := apphashFixture(t)
	stubAppHashEvents(t)
	app := newAppZh()

	if _, err := app.OpenAppPack(path); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		app.waitAppHash()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("waitAppHash 卡住超过 5 秒")
	}

	st := app.state()
	if st.AppTree == nil || st.AppTree.Md5 != wantMd5 {
		t.Fatalf("等待后根节点 md5 = %q，期望 %q", st.AppTree.Md5, wantMd5)
	}
	if sign := app.appTreeInfo.AppPackSign(); sign == nil || sign.Md5 != wantMd5 {
		t.Fatalf("等待后包签名未就绪: %+v", sign)
	}
}

// 事件载荷只带当前包路径与真 md5，便于前端丢弃迟到结果。
func TestAppHashEventPayload(t *testing.T) {
	path, wantMd5 := apphashFixture(t)
	got := stubAppHashEvents(t)
	app := newAppZh()

	if _, err := app.OpenAppPack(path); err != nil {
		t.Fatal(err)
	}
	app.waitAppHash()

	// 事件在 close(done) 之后才发，waitAppHash 只等 done —— 用 sink.wait
	// 等事件真正到货，避免读到正在 append 的切片（race）。
	snapshot := got.wait(1, 2*time.Second)
	if len(snapshot) != 1 {
		t.Fatalf("应发 1 次事件，得到 %d 次", len(snapshot))
	}
	if snapshot[0].Path != path || !snapshot[0].OK || snapshot[0].Md5 != wantMd5 {
		t.Fatalf("事件载荷不对: %+v", snapshot[0])
	}
}

// DigestReadOnly 只算不写：调用后节点字段不变。
func TestDigestReadOnlyDoesNotMutateNode(t *testing.T) {
	path, wantMd5 := apphashFixture(t)
	info, err := service.GetAppTreeInfoDeferred(path)
	if err != nil {
		t.Fatal(err)
	}
	var file *tree.Node
	var walk func(n *tree.Node)
	walk = func(n *tree.Node) {
		if n == nil {
			return
		}
		if file == nil && !n.Dir() && !tree.IsRootNode(n) {
			file = n
		}
		for _, c := range n.Children {
			walk(c)
		}
	}
	walk(info.RootNode())
	if file == nil {
		t.Fatal("夹具里应有文件节点")
	}

	md5, size, err := file.DigestReadOnly()
	if err != nil {
		t.Fatal(err)
	}
	if md5 == "" || size <= 0 {
		t.Fatalf("算出的 md5/size 无效: %q %d", md5, size)
	}
	if file.Md5 != "" || file.Size != size {
		t.Fatalf("DigestReadOnly 不应写回节点: md5=%q size=%d (期望空 / %d)", file.Md5, file.Size, size)
	}
	if wantMd5 == "" {
		t.Fatal("夹具整包 md5 不应为空")
	}
}
