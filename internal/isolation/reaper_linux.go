// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package isolation

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// prctl(PR_SET_CHILD_SUBREAPER)（Linux 的 linux/prctl.h）。
const prSetChildSubreaper = 36

// reapWait：结束残留进程之后等它退出、收尸的上限。进程卡在不可中断的睡眠里时等不到，不等了。
const reapWait = 2 * time.Second

// BecomeSubreaper 把当前进程（Runner）设成子收割者：它启动的进程留下的孤儿会挂到它名下，任务结束时才找得到它们。
func BecomeSubreaper() error {
	if _, _, errno := syscall.Syscall(syscall.SYS_PRCTL, prSetChildSubreaper, 1, 0); errno != 0 {
		return fmt.Errorf("prctl(PR_SET_CHILD_SUBREAPER) 返回 %v", errno)
	}
	return nil
}

// procRow 是 /proc/<进程号>/stat 里用得上的几项。
type procRow struct {
	pid, ppid, pgid int
	state           byte // R 运行、S 睡眠、Z 僵尸……
}

// readProcTable 读一遍 /proc 里所有的进程。
func readProcTable() ([]procRow, error) {
	ents, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var rows []procRow
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 || !e.IsDir() {
			continue
		}
		b, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue // 这个进程已经退出了
		}
		if row, ok := parseStat(b); ok {
			rows = append(rows, row)
		}
	}
	return rows, nil
}

// parseStat 从 stat 的内容里取出状态、父进程号、进程组号。第二项是进程名，里面可能有空格和括号，
// 所以从最后一个 ')' 之后开始数字段：state ppid pgrp session …
func parseStat(b []byte) (procRow, bool) {
	open := bytes.IndexByte(b, '(')
	end := bytes.LastIndexByte(b, ')')
	if open < 0 || end < open {
		return procRow{}, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b[:open])))
	if err != nil {
		return procRow{}, false
	}
	f := strings.Fields(string(b[end+1:]))
	if len(f) < 3 {
		return procRow{}, false
	}
	ppid, err1 := strconv.Atoi(f[1])
	pgid, err2 := strconv.Atoi(f[2])
	if err1 != nil || err2 != nil {
		return procRow{}, false
	}
	return procRow{pid: pid, ppid: ppid, pgid: pgid, state: f[0][0]}, true
}

// procCwd 是一个进程的工作目录（真实路径）；读不到返回空串。
func procCwd(pid int) string {
	p, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/cwd")
	if err != nil {
		return ""
	}
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return ""
	}
	return real
}

// sameUser：进程是不是与当前进程同一个系统用户（看 /proc/<进程号> 的属主，那就是它的实际用户）。
func sameUser(pid int) bool {
	fi, err := os.Stat("/proc/" + strconv.Itoa(pid))
	if err != nil {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && st.Uid == uint32(os.Getuid())
}

// underDirs：path 是不是 dirs 里某一个的本身或下级。
func underDirs(path string, dirs []string) bool {
	for _, d := range dirs {
		if path == d || strings.HasPrefix(path, d+"/") {
			return true
		}
	}
	return false
}

// strayPasses：一次清理里「扫描—结束—收尸」最多重复多少遍（见 killStray）。
const strayPasses = 12

// straySettle：结束过进程、之后再没有新的要结束的进程时，等这么久再空扫一遍。
const straySettle = 30 * time.Millisecond

// registrySnapshot 取某一时刻的两样东西：Runner 自己启动、还没有结束的子进程的名单（mine），以及是不是只有这一个任务
// 在跑（sole）。
type registrySnapshot func() (mine map[int]bool, sole bool)

// killStray 结束一个任务留下的残留进程（两层，见 reaper.go 的说明）：
//
//   - 第一层：Runner 的直接子进程里，不是 Runner 自己启动的——子收割者收养过来的孤儿；
//   - 第二层：同一个系统用户的进程里，工作目录（真实路径）在任务目录与辅助目录（t.roots，Prepare 时记下的真实路径）之下的。
//
// 只有这一个任务在跑（sole）时，第一层不看归属；否则只处理能归到这个任务名下的孤儿（进程组是这个任务某一步的、
// 工作目录在任务目录之下，或者它是这次清理里已经结束掉的进程名下的子进程）。Runner 自己和它所在的进程组不碰。
//
// 名单与 sole 由 snapshot 在每一遍里重新给出（先读进程表、后取）：清理要重复几遍、中间还带着等待，这期间别的任务
// 可能开始或者结束。只在一开始取一次的话，别的任务在这期间刚开始的步骤会被当成这个任务留下的孤儿——只有这一个任务
// 在跑时第一层不看归属，它会被结束。先读进程表、后取名单：读表之后才启动的步骤不在表里；表里属于别的任务的步骤，
// 启动它的那一处在启动成功之后立即登记，取名单时已经登记上了。
//
// 扫描、结束、收尸要重复几遍，直到没有新的要结束的进程：结束掉的那个进程名下如果还有子进程，它退出时这些子进程
// 才被过继给子收割者（Runner）或者 init，上一遍的扫描已经结束，要再扫一遍才找得到它们。作业用「( … & )」留后台进程时
// 就是这样：后台进程前面隔着一层没有退出的子 shell，这一步结束后它被收养到 Runner 名下，后台进程仍是它的子进程。
// 返回结束掉的进程数（同一个进程只算一次）。
func killStray(t *taskTrace, snapshot registrySnapshot) int {
	me, myGroup := os.Getpid(), syscall.Getpgrp()
	real := t.roots
	killed := map[int]bool{}  // 这次清理里已经发过结束信号的进程
	lineage := map[int]bool{} // 祖先是这次清理里结束掉的进程
	settle := false           // 结束过进程之后还要不要再空扫一遍
	for pass := 0; pass < strayPasses; pass++ {
		rows, err := readProcTable()
		if err != nil {
			break
		}
		mine, sole := snapshot()
		var victims, zombies, reapList []int
		doomed := map[int]bool{}
		for _, row := range rows {
			if row.pid == me || row.pgid == myGroup || killed[row.pid] {
				continue
			}
			own := mine[row.pid]
			switch {
			case row.ppid == me && !own && row.state == 'Z':
				// 已经死掉、还没人收尸的孤儿：只收尸
				zombies = append(zombies, row.pid)
			case row.ppid == me && !own:
				// 第一层
				if sole || t.pgids[row.pgid] || lineage[row.pid] || underDirs(procCwd(row.pid), real) {
					victims = append(victims, row.pid)
					reapList = append(reapList, row.pid)
					doomed[row.pid] = true
				}
			default:
				// 第二层。Runner 自己启动的进程如果工作目录还在这个任务里（任务已经结束，它却还没退出）同样结束，
				// 但收尸交给启动它的那一处（它在等这个进程），这里不插手
				if sameUser(row.pid) && underDirs(procCwd(row.pid), real) {
					victims = append(victims, row.pid)
					doomed[row.pid] = true
					if !own {
						reapList = append(reapList, row.pid)
					}
				}
			}
		}
		if len(victims) == 0 && len(zombies) == 0 {
			if len(killed) == 0 || settle {
				break
			}
			// 刚刚结束过进程：它名下的子进程被过继过来可能差一小会儿，等一下再扫一遍
			settle = true
			time.Sleep(straySettle)
			continue
		}
		for _, row := range rows {
			if doomed[row.ppid] && !doomed[row.pid] {
				lineage[row.pid] = true
			}
		}
		for _, pid := range zombies {
			reap(pid)
		}
		for _, pid := range victims {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			killed[pid] = true
		}
		for _, pid := range reapList {
			reap(pid)
		}
		settle = false
	}
	return len(killed)
}

// killUnder 结束同一个系统用户的进程里，工作目录（真实路径）在 roots（都已是真实路径）之下的进程，与任务结束时的
// 第二层相同。Runner 自己和它所在的进程组不碰；结束的进程不是当前进程的子进程时没有人替它收尸，由收养它的那一方去做。
// roots 为空时什么都不做。返回结束掉的进程数。
func killUnder(roots []string) int {
	if len(roots) == 0 {
		return 0
	}
	me, myGroup := os.Getpid(), syscall.Getpgrp()
	rows, err := readProcTable()
	if err != nil {
		return 0
	}
	victims := 0
	for _, row := range rows {
		if row.pid == me || row.pgid == myGroup {
			continue
		}
		if sameUser(row.pid) && underDirs(procCwd(row.pid), roots) {
			_ = syscall.Kill(row.pid, syscall.SIGKILL)
			victims++
		}
	}
	return victims
}

// reap 等一个进程退出并收尸（它得是当前进程的子进程，否则 Wait4 立刻返回 ECHILD）。最多等 reapWait。
func reap(pid int) {
	deadline := time.Now().Add(reapWait)
	for {
		var ws syscall.WaitStatus
		wpid, err := syscall.Wait4(pid, &ws, syscall.WNOHANG, nil)
		if wpid == pid || errors.Is(err, syscall.ECHILD) || time.Now().After(deadline) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}
