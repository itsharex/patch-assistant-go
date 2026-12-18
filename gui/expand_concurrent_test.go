package main

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

// findNestedJarPath 在应用树里找那个内嵌 jar 节点的 path。
func findNestedJarPath(root *NodeView) string {
	if root == nil {
		return ""
	}
	if strings.HasSuffix(strings.ToLower(root.Name), ".jar") && root.Path != "" {
		return root.Path
	}
	for _, c := range root.Children {
		if p := findNestedJarPath(c); p != "" {
			return p
		}
	}
	return ""
}

// TestExpandConcurrentWithState 是用户"替换后展开 jar 报'内容不是有效的压缩包'"
// 那条 bug 的回归测试。
//
// 老实现里 ExpandNode 调 BuildChildrenWithCompress，后者返回 false 有二义性
//（真失败 / 被并发抢先展开）；前端恢复展开态时连发多个 ExpandNode，恰逢一次
// GetState 在序列化，就误报成"内容不是有效的压缩包"。同时 AddChild 写 Children
// 与 toView 读 Children 是数据竞争。
//
// 现在：ExpandNode 与 state() 由 treeMu 串行，bool 二义性也被双条件消掉。
// 这个测试在 -race 下并发压测二者，既断言无错误，也断言无数据竞争。
func TestExpandConcurrentWithState(t *testing.T) {
	app := newAppZh()
	stubAppHashEvents(t) // 起后台 hash，顺带制造更多并发读

	appJar, _ := nestedJarFixture(t)
	s, err := app.OpenAppPack(appJar)
	if err != nil {
		t.Fatal(err)
	}
	app.waitAppHash()

	jarPath := findNestedJarPath(s.AppTree)
	if jarPath == "" {
		t.Fatal("没找到内嵌 jar 节点，夹具构造有问题")
	}

	const goroutines = 16
	const rounds = 40
	var wg sync.WaitGroup
	errCh := make(chan error, goroutines*rounds)

	start := make(chan struct{})
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			<-start
			for i := 0; i < rounds; i++ {
				// 一半 goroutine 反复展开同一个 jar，一半反复取全量状态。
				if g%2 == 0 {
					if _, e := app.ExpandNode("app", jarPath); e != nil {
						errCh <- fmt.Errorf("ExpandNode: %w", e)
						return
					}
				} else {
					_ = app.GetState()
				}
			}
		}(g)
	}
	close(start)
	wg.Wait()
	close(errCh)

	for e := range errCh {
		t.Errorf("并发展开出现错误（旧实现会报'内容不是有效的压缩包'）: %v", e)
	}
}
