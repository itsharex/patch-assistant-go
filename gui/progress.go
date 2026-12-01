package main

import (
	"context"
	"strings"
	"time"

	"cn.cpoet.patch.assistant/internal/service"
	"github.com/wailsapp/wails/v2/pkg/runtime"
)

// 打补丁进度的 Wails 事件名。前端 init 里注册监听，RunPatch 期间持续发。
const patchProgressEvent = "patch-progress"

// 阶段取值。前端按它选文案与动画，所以是协议的一部分，别随意改字面量。
const (
	stagePrepare    = "prepare"    // 准备写出（建临时文件、读树）
	stageWriting    = "writing"    // 逐条目写入（_count 在这里递增）
	stageFinalizing = "finalizing" // 打包完成，落盘 + 清理
	stageDone       = "done"       // 成功
	stageError      = "error"      // 失败
)

// progressEmitEvery 是 writing 阶段的节流间隔。
//
// SaveAppPack 每写一个 zip 条目就调一次 step， fat-jar 轻松上千条 —— 每条都发
// EventsEmit 会把写出过程拖慢（前端渲染也跟不上）。按时间节流即可：用户看到的是
// 一个持续滚动的计数 + 当前文件名，60~80ms 更新一次已经很顺。阶段切换**不受节流**，
// 立即发，否则"准备→写出→落盘"的切换会被吞掉。
const progressEmitEvery = 70 * time.Millisecond

// PatchProgress 是一次进度推送的载荷。
type PatchProgress struct {
	Stage string `json:"stage"`
	// File 当前正在写出的条目名（准备/落盘阶段为空）。
	File string `json:"file"`
	// Count 已处理条目数（Write/Delete 各算一条，嵌套 jar 内的条目也算）。
	Count int `json:"count"`
}

// patchProgressor 把 service.Step 的文本日志翻译成前端能直接用的进度事件。
//
// 它包在原有 a.step() 外面：原 step 继续往 a.progress 记日志（诊断用，见
// App.progress），这里只额外做"翻译 + 节流 + 推送"。不改 service 层，
// CLI 走同一条 SaveAppPack 但不受影响。
type patchProgressor struct {
	ctx context.Context

	curStage string
	curFile  string
	count    int
	lastEmit time.Time
}

func newPatchProgressor(ctx context.Context) *patchProgressor {
	return &patchProgressor{ctx: ctx}
}

// wrap 返回一个 service.Step：既调用原 step 保留日志，又更新进度并按需推送。
func (p *patchProgressor) wrap(base service.Step) service.Step {
	return func(msg string) {
		if base != nil {
			base(msg)
		}
		stage, file, isItem := parsePatchStep(msg)
		if isItem {
			p.count++
		}
		if file != "" {
			p.curFile = file
		}
		if stage != "" && stage != p.curStage {
			// 阶段切换立即发，不受时间节流。
			p.curStage = stage
			p.emit()
			return
		}
		if p.curStage == stageWriting && time.Since(p.lastEmit) >= progressEmitEvery {
			p.emit()
		}
	}
}

// start 发出"准备中"并重置计数（一次 RunPatch 对应一个 progressor，这里是幂等保护）。
func (p *patchProgressor) start() {
	p.curStage = stagePrepare
	p.curFile = ""
	p.count = 0
	p.emit()
}

// finish 结束时无条件推送最终状态（done / error），不受节流影响 ——
// 否则最后几十毫秒的进度更新会被吞掉，前端浮层关不掉。
func (p *patchProgressor) finish(err error) {
	stage := stageDone
	if err != nil {
		stage = stageError
	}
	p.curStage = stage
	p.curFile = ""
	p.emit()
}

// emitHook 抽出真正的"发出去"那一步，便于单测替换成计数桩 ——
// 测节流/阶段切换时不需要真的 Wails 上下文，也不该依赖它。
var emitHook = func(ctx context.Context, p PatchProgress) {
	if ctx == nil {
		return
	}
	runtime.EventsEmit(ctx, patchProgressEvent, p)
}

func (p *patchProgressor) emit() {
	emitHook(p.ctx, PatchProgress{
		Stage: p.curStage,
		File:  p.curFile,
		Count: p.count,
	})
	p.lastEmit = time.Now()
}

// parsePatchStep 把一条 step 文本映射为 (阶段, 文件名, 是否算一个条目)。
//
// 返回空阶段表示"这条不引起阶段变化"（如 refresh readme 那些诊断日志），
// 调用方据此保持当前阶段。匹配用前缀而非全等，是为了容忍包里的文件名带冒号
// —— "Write:com/x:A.class" 仍应识别为一条写出。
func parsePatchStep(msg string) (stage, file string, isItem bool) {
	switch {
	case strings.HasPrefix(msg, "Write:"):
		return stageWriting, strings.TrimPrefix(msg, "Write:"), true
	case strings.HasPrefix(msg, "Delete:"):
		return stageWriting, strings.TrimPrefix(msg, "Delete:"), true
	case msg == "Start write",
		strings.HasPrefix(msg, "Application pack name:"):
		return stagePrepare, "", false
	case msg == "Write finished",
		strings.HasPrefix(msg, "Write to:"),
		msg == "Clean transit file",
		strings.HasPrefix(msg, "manualdel:"):
		return stageFinalizing, "", false
	default:
		return "", "", false
	}
}
