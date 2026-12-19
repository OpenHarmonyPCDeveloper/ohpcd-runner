// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

package runner

// 清理未完成（PROTOCOL §3.25）。
//
// 任务结束时 task 包先快速重试几次（等 1、2、4 秒）；仍然没把任务目录删掉，就把结果照常上报，再把这个目录交给 Runner
// （task.Deps.OnCleanupStuck）。启动清扫（isolation.WorkspaceBackend.SweepStale）删了却仍然在的项同样交到这里。
// 从这时起工位处于「清理未完成」：
//
//   - 不认领新任务（主循环与 claimRound 都先看 cleaning）；工位级心跳里 cleaning=true、available=false，
//     任务级心跳里的 available 也是 false——控制面认领前先看这个标志，不会把任务发给这个工位；
//   - 主循环每隔 CleanupRetryEvery（缺省 30 秒）把名单上的每一项再清一次；全部清掉时退出这个状态，立刻报一次到并试着认领。
//
// 一项再清了 setAsideAfter 轮（缺省 3 轮）仍然删不掉时，Runner 不再等下去：把它改名挪到一边（isolation.SetAside），从名单上
// 去掉，工位就此恢复接任务。作业自己就能造出一个不手动处理就删不掉的目录（isolation.restoreOwnerAccess 补权限管不到的那些
// 情形），不能让它就这样让工位一直停着。挪到一边的目录还留在盘上、占着磁盘，Runner 不再把它记在名单里：之后只有下一次启动的
// 清扫会顺手再删一次，删不掉也不影响接任务，确认里面没有要留的东西之后也可以手动删除。这件事记日志，并发 cleanup_set_aside
// 事件。改名也做不了的项留在名单上，工位继续不接任务。
//
// 事件：cleanup_pending（第一项记进名单时）、cleanup_set_aside（一项被挪到一边时）与 cleanup_finished（名单清空时）。
// 三者都不带 --events 也写到标准输出（Event.Always）：工位为什么不接任务、从什么时候起、什么时候恢复，宿主要能说出来。
// 任务的结论不受影响：结果在目录交给 Runner 之前就已经上报了。

import (
	"os"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
)

// defaultCleanupEvery：处于「清理未完成」时，隔多久把没清掉的目录再清一次。
const defaultCleanupEvery = 30 * time.Second

// defaultSetAsideAfter：一项再清这么多轮仍然删不掉，就改名挪到一边。
const defaultSetAsideAfter = 3

// setAsideAfter 是挪到一边之前的再清轮数（测试可以改）。
var setAsideAfter = defaultSetAsideAfter

// setAside 把一项删不掉的目录改名挪到一边（isolation.SetAside）。写成变量只是为了让测试能替换。
var setAside = isolation.SetAside

// leftover 是一项没清掉的东西：任务结束时留下的任务目录，或者启动清扫没删掉的项。
type leftover struct {
	taskID  string // 任务号；启动清扫来的项没有它（不一定是任务目录），只有路径
	path    string // 没清掉的目录（宿主侧的路径）
	problem string // 最近一次没清掉的原因
	// dir：任务结束时留下的目录有它——经隔离后端清（结束它留下的残留进程，连辅助目录一起）。启动清扫来的项没有它，
	// 只删目录（残留进程在清扫的时候已经结束过了）
	dir *isolation.TaskDir
	// fails 是记进名单之后又清了几次没有清掉（Runner.mu 保护）
	fails int
}

// retry 再清一次，返回是否清掉了与这一次没清掉的原因（清掉了时为空）。
func (l *leftover) retry(b isolation.Backend) (bool, string) {
	if l.dir != nil {
		out := isolation.Clean(b, l.dir)
		return out.Cleaned, out.Problem
	}
	if err := removeStale(l.path); err != nil {
		return false, err.Error()
	}
	return true, ""
}

// setAsideDirs 把一项改名挪到一边，返回没清掉的那个目录（或启动清扫来的那一项）的新路径；它本来就不在了时是空串。
// 任务结束时留下的目录连辅助目录一起挪：先挪辅助目录，任务目录挪不动时把辅助目录挪回原名——要么都挪，要么都不动。
func setAsideDirs(l *leftover) (string, error) {
	if l.dir == nil {
		return setAside(l.path)
	}
	aux, err := setAside(l.dir.AuxDir())
	if err != nil {
		return "", err
	}
	moved, err := setAside(l.path)
	if err != nil {
		if aux != "" {
			_ = os.Rename(aux, l.dir.AuxDir())
		}
		return "", err
	}
	return moved, nil
}

// removeStale 清掉启动清扫留下的一个项（isolation.RemoveStale）。写成变量只是为了让测试能替换。
var removeStale = isolation.RemoveStale

// cleanupEvery 是再清一次的间隔（Options.CleanupRetryEvery；<= 0 取缺省）。
func (r *Runner) cleanupEvery() time.Duration {
	if r.opt.CleanupRetryEvery > 0 {
		return r.opt.CleanupRetryEvery
	}
	return defaultCleanupEvery
}

// cleaning：工位此刻是否处于「清理未完成」（名单上还有没清掉的目录）。
func (r *Runner) cleaning() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.leftovers) > 0
}

// kv 是记日志用的字段：路径与原因，任务结束时留下的目录另有任务号。
func (l *leftover) kv() []any {
	if l.taskID == "" {
		return []any{"path", l.path, "error", l.problem}
	}
	return []any{"task_id", shortID(l.taskID), "path", l.path, "error", l.problem}
}

// kvOf 在锁里读一项的字段（名单上的项同时有任务收尾与主循环两处在改，读之前要拿锁）。
func (r *Runner) kvOf(l *leftover) []any {
	r.mu.Lock()
	defer r.mu.Unlock()
	return l.kv()
}

// dropLeftover 把一项移出名单。
func (r *Runner) dropLeftover(l *leftover) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, x := range r.leftovers {
		if x == l {
			r.leftovers = append(r.leftovers[:i], r.leftovers[i+1:]...)
			return
		}
	}
}

// noteLeftover 记下一项没清掉的东西：任务结束时快速重试之后仍然没清掉（见 startTask），或者启动时 adoptStale。
// 这是名单上的第一项时，工位就此进入「清理未完成」，发 cleanup_pending。
func (r *Runner) noteLeftover(l leftover) {
	now := time.Now()
	r.mu.Lock()
	first := len(r.leftovers) == 0
	if first {
		r.cleaningSince = now
	}
	r.leftovers = append(r.leftovers, &l)
	kv := l.kv()
	r.mu.Unlock()
	r.log.Warn("有目录没能清掉：清掉之前工位不接新任务，之后会隔一段时间再清一次", kv...)
	if first {
		// 原因先脱敏再截短（先截短会把一条要脱敏的内容截成认不出来的半截），路径名与原因里的文字是作业可以起的。
		// 原因放在 clean_error 里（PROTOCOL §3.25，与 task_finished 里的原因同一个字段名），这个事件不带 error
		r.emit(Event{Event: "cleanup_pending", TaskID: l.taskID, Path: l.path, CleanError: r.cleanError(l.problem), Always: true})
	}
}

// cleanError 是写进事件里的没清掉的原因：先脱敏再截短。
func (r *Runner) cleanError(problem string) string {
	return logx.Clip(r.log.Redactor().Scrub(problem), 300)
}

// adoptStale 把启动清扫删了却仍然在的项（Options.Stale）记进名单。这些项不一定是任务目录（辅助目录也算一项），
// 所以不带任务号，事件与日志里只有路径。
func (r *Runner) adoptStale(stale []isolation.SweepLeft) {
	for _, s := range stale {
		r.noteLeftover(leftover{path: s.Path, problem: s.Problem})
	}
}

// retryLeftovers 把名单上的每一项再清一次：清掉的（以及挪到一边的）移出名单。名单因此清空时工位退出「清理未完成」——
// 发 cleanup_finished 并返回 true（主循环据此立刻报一次到、试着认领）。名单本来就是空的、或者还有没清掉的，都返回 false。
func (r *Runner) retryLeftovers() bool {
	r.mu.Lock()
	items := append([]*leftover(nil), r.leftovers...)
	r.mu.Unlock()
	for _, l := range items {
		ok, problem := l.retry(r.opt.Backend)
		if ok {
			r.log.Info("之前没能清掉的目录已清掉", r.kvOf(l)...)
			r.dropLeftover(l)
			continue
		}
		if !r.settleStuck(l, problem) {
			continue
		}
		r.dropLeftover(l)
	}
	if len(items) == 0 {
		return false
	}
	r.mu.Lock()
	left, since := len(r.leftovers), r.cleaningSince
	r.mu.Unlock()
	if left > 0 {
		return false
	}
	r.emit(Event{Event: "cleanup_finished", DurationMS: time.Since(since).Milliseconds(), Always: true})
	return true
}

// settleStuck 处理一项再清之后仍然没有清掉的目录：记下这一次的原因，再清满 setAsideAfter 轮时把它改名挪到一边。
// 返回这一项是否已经不必留在名单上（挪到一边了，或者它其实已经不在了）；要继续留在名单上的返回 false。
func (r *Runner) settleStuck(l *leftover, problem string) bool {
	r.mu.Lock()
	l.problem, l.fails = problem, l.fails+1
	kv, fails := append(l.kv(), "retries", l.fails), l.fails
	r.mu.Unlock()
	if fails < setAsideAfter {
		r.log.Warn("目录仍然没能清掉，稍后再清", kv...)
		return false
	}
	moved, err := setAsideDirs(l)
	if err != nil {
		r.log.Warn("目录再清了几轮仍然删不掉，改名挪到一边也没有做成：清掉之前工位不接新任务", append(kv, "error", err.Error())...)
		return false
	}
	if moved == "" {
		r.log.Info("之前没能清掉的目录已经不在了", kv...)
		return true
	}
	r.log.Warn("目录再清了几轮仍然删不掉：已改名挪到一边，工位恢复接任务；它还占着磁盘，确认里面没有要留的东西之后可以手动删除",
		append(kv, "moved_to", moved)...)
	r.emit(Event{Event: "cleanup_set_aside", TaskID: l.taskID, Path: l.path, MovedTo: moved, CleanError: r.cleanError(problem), Always: true})
	return true
}
