// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

package isolation

// 残留进程的清理（工作目录后端）。
//
// 工作目录后端没有内核边界，作业步骤留下的后台进程在步骤结束之后还会活着：它们的父进程先退出了，就成了孤儿。
// 任务结束时做两层清理（都只针对这个任务）：
//
//  1. 子收割者：Runner 启动时把自己设成子收割者（BecomeSubreaper，prctl(PR_SET_CHILD_SUBREAPER)）。之后孤儿进程
//     不再被收养到 init，而是挂到 Runner 名下，成为 Runner 的直接子进程。任务结束时，Runner 的直接子进程里凡是
//     不是 Runner 自己启动的（见下面的登记簿），就是某个任务留下的孤儿——结束它们并收尸。
//  2. 按工作目录：在同一个系统用户的进程里查找工作目录（按真实路径）位于这个任务目录之下的进程并结束。
//     这一层能找到没被收养到 Runner 名下的（祖先都还活着，或者是别的服务替作业启动的）。读不到工作目录的进程跳过，
//     Runner 自己和它所在的进程组不碰。
//
// 自己启动的子进程登记在 ownChildren 里：隔离后端启动的（作业步骤、bwrap、自评探针）和不经后端、Runner 直接启动的
// （取源码用的 git，见 task 包）都登记，进程结束即注销。判断「是不是 Runner 自己启动的」只看这本登记簿。
//
// 按工作目录找进程时用的是 Prepare 那一刻记下的任务目录的真实路径，清理时不重新解析：作业与 Runner 是同一个系统用户，
// 任务进行中可以把任务目录（或旁边的辅助目录）换成指向别处的符号链接，那时再解析会解析到别处，顺着它去找会结束无关的进程。
//
// Runner 刚启动时另外清一遍上一次运行没有做完的任务（SweepStale）：Runner 在任务进行中被结束时，任务目录和作业进程
// 都留在原地，没有人清理。
//
// 任务结束时的清理不是只扫一遍（见 reaper_linux.go 的 killStray）：结束掉一个进程之后，它名下的子进程才被过继到 Runner 名下，
// 要再扫才找得到。作业用「( … & )」留后台进程时，后台进程前面就隔着一层这样的子 shell。
//
// 不保证的情况（README「已知限制」里也写了）：后台进程既离开了自己那一步的进程组（setsid 之类），又把工作目录
// 换到了任务目录之外，而且没有被收养到 Runner 名下——两层都找不到它。Runner 重新启动时的那一遍只按工作目录找，
// 这样的进程上一次运行留下的也找不到。清理重复的遍数有上限（12 遍）：被结束的进程卡在不可中断的睡眠里
// （读写挂掉的存储时会出现）、它名下的子进程因此迟迟不被过继，或者后台进程前面隔着的壳超过这个深度，这两种情况下会留下进程。
//
// 并发槽位大于 1 时，别的任务可能还在跑：这时第一层只处理能归到这个任务名下的孤儿（进程组是这个任务的某一步的、
// 工作目录在任务目录之下，或者是这次清理里已经结束掉的进程名下的子进程），免得结束别的任务还在用的后台进程。
// 只有这一个任务在跑时，收养到 Runner 名下的孤儿都算它的。「是不是只有这一个任务在跑」和「哪些子进程是 Runner
// 自己启动的」在清理的每一遍里重新看，别的任务在清理期间刚开始的步骤不会被当成孤儿（见 killStray 的说明）。

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// ownChildren 是 Runner 自己启动、还没有结束的子进程（进程号 → 在册）。
var ownChildren = struct {
	sync.Mutex
	m map[int]bool
}{m: map[int]bool{}}

func childStarted(pid int) {
	if pid <= 0 {
		return
	}
	ownChildren.Lock()
	ownChildren.m[pid] = true
	ownChildren.Unlock()
}

func childFinished(pid int) {
	ownChildren.Lock()
	delete(ownChildren.m, pid)
	ownChildren.Unlock()
}

// Started：Runner 直接启动了一个子进程（不经隔离后端的地方用，比如取源码的 git）。pid 是它的进程号；
// 进程结束之后调用 Finished。
func Started(pid int) { childStarted(pid) }

// Finished：Started 登记的那个进程结束了。
func Finished(pid int) { childFinished(pid) }

// taskTrace 是一个任务运行期间记下的、清理残留进程用得上的东西。
type taskTrace struct {
	// pgids：这个任务的作业步骤各自的进程组（步骤进程自成一组，组号就是它的进程号）。
	pgids map[int]bool
	// roots：任务目录与辅助目录的真实路径，Prepare 时记下（那时目录刚建好，作业还没有启动）。
	roots []string
}

// underDir：path 是不是 root 的下级（不含 root 本身）。两边都应是解析过符号链接的路径。
func underDir(path, root string) bool {
	root = filepath.Clean(root)
	return path != root && strings.HasPrefix(path, root+string(os.PathSeparator))
}

// noteStep：这个任务的一步启动了，pid 是它的进程号（也是它的进程组号）。
func (b *WorkspaceBackend) noteStep(taskID string, pid int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.tasks == nil {
		b.tasks = map[string]*taskTrace{}
	}
	t := b.tasks[taskID]
	if t == nil {
		t = &taskTrace{pgids: map[int]bool{}}
		b.tasks[taskID] = t
	}
	t.pgids[pid] = true
}

// stopStray 在任务结束时清掉它留下的残留进程（两层，见文件说明），然后把这个任务从在跑的名单里去掉。
// 经 Prepare 准备过的目录都在名单里（自评用的也在）；不在名单里的目录不做清理。
func (b *WorkspaceBackend) stopStray(dir *TaskDir) {
	b.mu.Lock()
	t := b.tasks[dir.TaskID]
	delete(b.tasks, dir.TaskID)
	b.mu.Unlock()
	if t == nil {
		return
	}
	killStray(t, b.registrySnapshot)
}

// registrySnapshot 给清理用的某一时刻的登记簿（见 reaper_linux.go 的 registrySnapshot）。两把锁不同时持有：
// 先抄一份自己启动的子进程的名单，再看在跑的任务。清理的每一遍都重新取（见 killStray 的说明）。
func (b *WorkspaceBackend) registrySnapshot() (map[int]bool, bool) {
	ownChildren.Lock()
	mine := make(map[int]bool, len(ownChildren.m))
	for pid := range ownChildren.m {
		mine[pid] = true
	}
	ownChildren.Unlock()
	b.mu.Lock()
	sole := len(b.tasks) == 0
	b.mu.Unlock()
	return mine, sole
}

// SweepStale：Runner 刚启动、还没有任务在跑的时候调用，处理上一次运行没有做完的任务。
//
// Runner 在任务进行中被结束时（工位应用更新、被系统回收），任务目录和作业进程都留在原地，之后没有人清理。
// 这一遍处理工作目录里名字以 task- 开头的每一项：是目录的，先结束工作目录在它之下的进程（与任务结束时的
// 第二层相同，非 Linux 平台上只删目录），再删掉；是符号链接的只删链接，不顺着链接去找进程，也不删它指向的地方。
// 真实路径不在工作目录之下的目录同样只删、不按它找进程。不碰名字不是这样开头的项——上一回运行时删不掉、被改名挪到一边的项
// （leftover- 开头）除外：工作目录里有标记文件时，这一遍顺手再删一次它。
//
// 同一时间应当只有一个 Runner 在用这个工作目录：上一个 Runner 进程其实还在运行时（比如工位应用重新启动了、旧进程没有被结束），
// 它正在运行的那个任务会被这一遍打断。
//
// 只有看得出是本 Runner 建的项才清（见 sweepStale）：工作目录指到别的程序的目录上时，那里恰好以 task- 开头的项不动。
func (b *WorkspaceBackend) SweepStale() SweepResult { return sweepStale(b.workRoot, b.underWorkRoot) }

// SweepResult 是 SweepStale 的结果。
type SweepResult struct {
	Directories int // 删掉的项（任务目录、辅助目录；是符号链接的也算一项；改名挪到一边的项删掉了也记在这里）
	Processes   int // 结束的进程
	Skipped     int // 看不出是本 Runner 建的、没有动的项（工作目录里没有标记文件时才有，见 sweepStale）
	// Failed 是删了却仍然在的项与原因（PROTOCOL §3.25）：调用方把它们交给 Runner，隔一段时间再清
	// （RemoveStale）；在它们清掉之前工位处于「清理未完成」，不接新任务。
	Failed []SweepLeft
}

const (
	// workRootMark 是工作目录里的标记文件：里面有它，说明这个目录由本 Runner 管理，以 task- 开头的项都是它建的作业目录。
	workRootMark = ".ohpcd-runner-workroot"
	// auxSuffix：辅助目录的名字是任务目录名加上这个后缀（见 TaskDir.AuxDir）。
	auxSuffix = ".etc"
)

// markWorkRoot 在工作目录里放下标记文件。放不下不算错：之后清残留时只清看得出是作业目录的项。
func markWorkRoot(workRoot string) {
	_ = os.WriteFile(filepath.Join(workRoot, workRootMark),
		[]byte("This directory is managed by ohpcd-runner: entries named task-* are job directories and are removed when the runner starts.\n"), 0o644)
}

// claimWorkRoot 在还没有标记文件、里面也没有以 task- 开头的项的工作目录里放下标记文件。已经有这样的项时不放：它们可能是别的
// 程序建的，由 sweepStale 挨个看过之后再决定。两个后端在第一次建作业目录之前调用它——被拒绝的任务号不会在工作目录里留下任何东西。
func claimWorkRoot(workRoot string) {
	if _, err := os.Stat(filepath.Join(workRoot, workRootMark)); err == nil {
		return
	}
	ents, err := os.ReadDir(workRoot)
	if err != nil {
		return
	}
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), "task-") {
			return
		}
	}
	markWorkRoot(workRoot)
}

// sweepStale 是两个后端共用的那一遍（工作目录后端的 SweepStale 与 bwrap 后端的 SweepStale，说明见前者）。
// underRoot 判断一个解析过符号链接的路径是不是在工作目录之下。
//
// 工作目录里有标记文件时，以 task- 开头的项都当作本 Runner 建的。没有标记文件时（工作目录指到了别的目录上，或者是升级
// 之前留下的工作目录）只清看得出是作业目录的项，其余的记在 Skipped 里、不动；这一遍没有碰到这样的项时补上标记文件。
//
// 删了却仍然在的项记在 Failed 里：这一遍不重试，由调用方交给 Runner 隔一段时间再清。
//
// 以 leftover- 开头的项（isolation.SetAsidePrefix：上一回运行时删不掉、被 Runner 改名挪到一边的目录）在工作目录有标记文件时
// 顺手再删一次：删掉了算进 Directories，删不掉不算失败——它们不占任务目录的名字，不影响工位接任务。
func sweepStale(workRoot string, underRoot func(real string) bool) SweepResult {
	var res SweepResult
	ents, err := os.ReadDir(workRoot)
	if err != nil {
		return res
	}
	marked := true
	if _, err := os.Stat(filepath.Join(workRoot, workRootMark)); err != nil {
		marked = false
		names := make(map[string]bool, len(ents))
		for _, e := range ents {
			names[e.Name()] = true
		}
		var kept []os.DirEntry
		for _, e := range ents {
			if strings.HasPrefix(e.Name(), "task-") && !looksLikeTaskEntry(workRoot, e, names) {
				res.Skipped++
				continue
			}
			kept = append(kept, e)
		}
		ents = kept
		if res.Skipped == 0 {
			markWorkRoot(workRoot)
		}
	}
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), SetAsidePrefix) {
			if marked && RemoveStale(filepath.Join(workRoot, e.Name())) == nil {
				res.Directories++
			}
			continue
		}
		if !strings.HasPrefix(e.Name(), "task-") {
			continue
		}
		host := filepath.Join(workRoot, e.Name())
		var roots []string
		if e.IsDir() {
			if real, err := filepath.EvalSymlinks(host); err == nil && underRoot(real) {
				roots = []string{real}
			}
		}
		res.Processes += killUnder(roots)
		if err := RemoveStale(host); err != nil {
			res.Failed = append(res.Failed, SweepLeft{Path: host, Problem: err.Error()})
			continue
		}
		res.Directories++
	}
	return res
}

// looksLikeTaskEntry 判断工作目录里一项以 task- 开头的项像不像本 Runner 建的：辅助目录（名字以 .etc 结尾的目录）；里面有作业
// 的主目录或临时目录的目录（工作目录后端建的）；旁边带着辅助目录的目录（bwrap 后端建的任务目录是空的，只认得出它的辅助目录）。
// 文件与符号链接认不出来。
func looksLikeTaskEntry(workRoot string, e os.DirEntry, names map[string]bool) bool {
	if !e.IsDir() {
		return false
	}
	name := e.Name()
	if strings.HasSuffix(name, auxSuffix) || names[name+auxSuffix] {
		return true
	}
	for _, sub := range TaskOwnNames() {
		if st, err := os.Stat(filepath.Join(workRoot, name, sub)); err == nil && st.IsDir() {
			return true
		}
	}
	return false
}
