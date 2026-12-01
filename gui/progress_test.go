package main

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// TestParsePatchStep 钉住 step 文本 → 阶段/文件名/计数的映射。
//
// 这是后端与前端协议的核心：阶段字面量是协议的一部分（前端按它选文案），
// 而 "Write:" / "Write to:" 的前缀极易混淆 —— 后者是落盘阶段、不该计数。
func TestParsePatchStep(t *testing.T) {
	cases := []struct {
		msg    string
		stage  string
		file   string
		isItem bool
	}{
		{"Start write", stagePrepare, "", false},
		{"Application pack name:app.jar", stagePrepare, "", false},
		{"Write:com/foo/A.class", stageWriting, "com/foo/A.class", true},
		{"Delete:com/old/B.class", stageWriting, "com/old/B.class", true},
		{"Write:META-INF/x:y.txt", stageWriting, "META-INF/x:y.txt", true}, // 文件名含冒号
		{"Write finished", stageFinalizing, "", false},
		{"Write to:C:/out/app.jar", stageFinalizing, "", false},
		{"Clean transit file", stageFinalizing, "", false},
		{"manualdel: 清理记录失败", stageFinalizing, "", false},
		{"refresh readme file", "", "", false}, // 诊断日志：不改变阶段
	}
	for _, c := range cases {
		stage, file, item := parsePatchStep(c.msg)
		if stage != c.stage || file != c.file || item != c.isItem {
			t.Errorf("parsePatchStep(%q) = (%q, %q, %t)，want (%q, %q, %t)",
				c.msg, stage, file, item, c.stage, c.file, c.isItem)
		}
	}
}

// TestPatchProgressorThrottleAndPhases 钉住三件事：
//  1. 阶段切换立即发（不受时间节流）
//  2. 高频 Write 被节流（不会每个条目都发）
//  3. count 累计正确、finish 无条件发终态
func TestPatchProgressorThrottleAndPhases(t *testing.T) {
	saved := emitHook
	defer func() { emitHook = saved }()

	var got []PatchProgress
	emitHook = func(_ context.Context, p PatchProgress) { got = append(got, p) }

	p := newPatchProgressor(context.Background())
	p.start()
	if len(got) != 1 || got[0].Stage != stagePrepare {
		t.Fatalf("start 应发一条 prepare，实际 %+v", got)
	}

	// 造 500 条 Write。第一条触发 prepare→writing 阶段切换、必须立即发；
	// 其后 499 条瞬间跑完，全部被时间节流吞掉 —— 不会刷屏 EventsEmit。
	step := p.wrap(nil)
	for i := 0; i < 500; i++ {
		step("Write:file" + strings.Repeat("x", 3) + ".class")
	}
	if p.count != 500 {
		t.Errorf("count 应为 500，实际 %d", p.count)
	}
	if len(got) != 2 || got[1].Stage != stageWriting || got[1].Count != 1 {
		t.Fatalf("阶段切换 writing(count=1) 应发、其余节流，实际 %+v", got)
	}

	// 阶段切换到 finalizing：必须立即发，且带上累计 count。
	step("Write finished")
	if len(got) != 3 || got[2].Stage != stageFinalizing || got[2].Count != 500 {
		t.Fatalf("阶段切换应立即发 finalizing(count=500)，实际 %+v", got)
	}

	// finish 无条件发终态。
	p.finish(nil)
	if len(got) != 4 || got[3].Stage != stageDone {
		t.Fatalf("finish 应发 done，实际 %+v", got)
	}
}

// TestPatchProgressorErrorTerminal 钉住失败也发 error 终态 ——
// 否则前端浮层在失败时会永远转圈。
func TestPatchProgressorErrorTerminal(t *testing.T) {
	saved := emitHook
	defer func() { emitHook = saved }()

	var last PatchProgress
	emitHook = func(_ context.Context, p PatchProgress) { last = p }

	p := newPatchProgressor(context.Background())
	p.finish(errors.New("boom"))
	if last.Stage != stageError {
		t.Errorf("失败应发 error 终态，实际 %q", last.Stage)
	}
}
