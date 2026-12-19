// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package isolation

// 残留进程清理的两层（见 reaper.go）在 Linux 上的用例。只能在 Linux 上跑：
//
//	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go test -c -o isolation.test ./internal/isolation
//	TMPDIR=<可写的目录> ./isolation.test -test.run 'TestCleanup' -test.v
//
// 测试进程充当 Runner：自己启动一个工作目录后端，经它跑一步「留下后台进程」的作业步骤，然后清理任务目录，
// 看后台进程还在不在。被结束的只有这些测试自己留下的进程（工作目录都在测试自己的临时目录里）；
// 每个测试退出时兜底结束一遍，断言没走到也不把进程留在机器上。

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// aliveWatch：断言一个进程「没有被结束」时连续观察多久（见 assertAlive）。
const aliveWatch = 500 * time.Millisecond

// setSubreaper 把测试进程（相当于 Runner）设成子收割者（on）或取消（off）。
func setSubreaper(on bool) error {
	v := uintptr(0)
	if on {
		v = 1
	}
	if _, _, errno := syscall.Syscall(syscall.SYS_PRCTL, prSetChildSubreaper, v, 0); errno != 0 {
		return fmt.Errorf("prctl(PR_SET_CHILD_SUBREAPER, %d) 返回 %v", v, errno)
	}
	return nil
}

// underHere：path 是不是 root 的本身或下级（两边都已是真实路径）。
func underHere(path, root string) bool {
	return path == root || strings.HasPrefix(path, root+"/")
}

// realPath 解析符号链接之后的路径；解析不了返回空串。
func realPath(p string) string {
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		return ""
	}
	return r
}

// cwdOf 一个进程的工作目录（真实路径）；读不到返回空串。
func cwdOf(pid int) string {
	p, err := os.Readlink(fmt.Sprintf("/proc/%d/cwd", pid))
	if err != nil {
		return ""
	}
	return realPath(p)
}

// statOf 一个进程在 /proc/<进程号>/stat 里的父进程号、进程组号与状态字母；进程不在了返回 false。
func statOf(pid int) (ppid, pgid int, state byte, ok bool) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, 0, 0, false
	}
	end := strings.LastIndexByte(string(b), ')')
	f := strings.Fields(string(b)[end+1:])
	if len(f) < 3 {
		return 0, 0, 0, false
	}
	ppid, _ = strconv.Atoi(f[1])
	pgid, _ = strconv.Atoi(f[2])
	return ppid, pgid, f[0][0], true
}

// leftovers 列出工作目录（真实路径）在 root 之下的、还活着的进程（不是僵尸的）。
func leftovers(root string) []int {
	real := realPath(root)
	if real == "" {
		return nil
	}
	ents, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var out []int
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		if _, _, state, ok := statOf(pid); !ok || state == 'Z' {
			continue
		}
		if cwd := cwdOf(pid); cwd != "" && underHere(cwd, real) {
			out = append(out, pid)
		}
	}
	return out
}

// waitLeftovers 等到 root 之下恰好有 n 个进程，返回它们。
func waitLeftovers(t *testing.T, root string, n int) []int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := leftovers(root)
		if len(got) == n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s 之下应有 %d 个进程，实际 %d 个：%v", root, n, len(got), got)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// waitParent 等到 pid 的父进程号变成 want。
func waitParent(t *testing.T, pid, want int, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		ppid, _, _, ok := statOf(pid)
		if !ok {
			t.Fatalf("%s：进程 %d 已经不在了", what, pid)
		}
		if ppid == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s：进程 %d 的父进程应是 %d，实际 %d", what, pid, want, ppid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// assertGone：进程已经不在了，也没有给测试进程留下僵尸。
func assertGone(t *testing.T, pid int, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(fmt.Sprintf("/proc/%d", pid)); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			ppid, pgid, state, _ := statOf(pid)
			t.Errorf("%s：进程 %d 应已结束，实际还在（父进程 %d、进程组 %d、状态 %c）", what, pid, ppid, pgid, state)
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	var ws syscall.WaitStatus
	if wpid, err := syscall.Wait4(pid, &ws, syscall.WNOHANG, nil); wpid == pid || (err != nil && err != syscall.ECHILD) {
		t.Errorf("%s：进程 %d 留下了没人收的僵尸（Wait4 返回 %d、%v）", what, pid, wpid, err)
	}
}

// assertAlive：进程还在运行（不是僵尸），并且在这之后的一小段时间里一直是。
// 结束一个进程不是立刻从 /proc 里消失的：被结束的那一瞬间它的状态可能还是「运行中」，清理之后马上查，
// 会把一个已经被结束的进程当成还活着。所以这里连续观察一段时间，中途发现它没了或成了僵尸才算失败。
func assertAlive(t *testing.T, pid int, what string) {
	t.Helper()
	deadline := time.Now().Add(aliveWatch)
	for {
		ppid, pgid, state, ok := statOf(pid)
		if !ok {
			t.Errorf("%s：进程 %d 不该被结束，实际已经不在了", what, pid)
			return
		}
		if state == 'Z' {
			t.Errorf("%s：进程 %d 不该被结束，实际成了僵尸（父进程 %d、进程组 %d）", what, pid, ppid, pgid)
			return
		}
		if time.Now().After(deadline) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// killLeftovers 兜底：结束 root 之下还在的进程（测试没走到清理那一步时用）。
func killLeftovers(root string) {
	for _, pid := range leftovers(root) {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		var ws syscall.WaitStatus
		_, _ = syscall.Wait4(pid, &ws, syscall.WNOHANG, nil)
	}
}

// newReaperBackend 建一个工作目录后端；它建过的每个任务目录在测试结束时兜底清理一遍。
func newReaperBackend(t *testing.T) *WorkspaceBackend {
	t.Helper()
	skipNoShell(t)
	b, err := New(t.TempDir(), "", "auto", Workspace)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// leaveBehind 经后端跑一步「留下后台进程」的作业步骤（command 里的后台进程把标准输出重定向，
// 不攥着管道）。后台进程的父进程（这一步）先退出。返回任务目录与这一步的标准输出。
func leaveBehind(t *testing.T, b *WorkspaceBackend, taskID, command string) (*TaskDir, string) {
	t.Helper()
	dir, err := b.Prepare(taskID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { killLeftovers(dir.Host) })
	res, err := b.Run(context.Background(), dir, RunSpec{
		Command: []string{Shell(), "-c", command}, Env: b.BaseEnv(), Timeout: 30 * time.Second,
	})
	if err != nil || res.Code != 0 {
		t.Fatalf("留下后台进程的那一步应正常结束，实际 %+v（%v）", res, err)
	}
	return dir, string(res.Stdout)
}

// runningStep 是另一个任务里还在运行的作业步骤。
type runningStep struct {
	dir    *TaskDir
	pid    int
	cancel context.CancelFunc
	done   chan struct{}
}

// startRunningStep 在后台跑一个要跑很久的步骤，等它的进程出现（它自成进程组：组号就是进程号）。
func startRunningStep(t *testing.T, b *WorkspaceBackend, taskID string) *runningStep {
	t.Helper()
	dir, err := b.Prepare(taskID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { killLeftovers(dir.Host) })
	ctx, cancel := context.WithCancel(context.Background())
	rs := &runningStep{dir: dir, cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(rs.done)
		_, _ = b.Run(ctx, dir, RunSpec{Command: []string{Shell(), "-c", "sleep 240"}, Env: b.BaseEnv(), Timeout: 10 * time.Minute})
	}()
	t.Cleanup(func() { stopRunningStep(rs) })
	deadline := time.Now().Add(5 * time.Second)
	for rs.pid == 0 {
		for _, pid := range leftovers(dir.Host) {
			if _, pgid, _, ok := statOf(pid); ok && pgid == pid {
				rs.pid = pid
			}
		}
		if rs.pid != 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if rs.pid == 0 {
		t.Fatalf("等不到任务 %s 的步骤进程", taskID)
	}
	return rs
}

// stopRunningStep 结束那个还在运行的步骤，等它的 Run 返回。
func stopRunningStep(rs *runningStep) {
	rs.cancel()
	select {
	case <-rs.done:
	case <-time.After(15 * time.Second):
	}
}

const (
	// sleeper：留下一个后台的 sleep（工作目录不变，还在那一步的进程组里）。
	sleeper = "sleep 300 >/dev/null 2>&1 &"
	// escaper：留下一个既离开进程组（setsid）、又把工作目录换到任务目录之外的后台进程。
	escaper = "sh -c 'cd /; exec sleep 300' >/dev/null 2>&1"
)

// 第一层：Runner 是子收割者时，父进程先退出的后台进程被收养到它名下；任务结束时把它结束并收尸，不留僵尸。
func TestCleanupKillsOrphanAdoptedBySubreaper(t *testing.T) {
	if err := BecomeSubreaper(); err != nil {
		t.Skipf("本机不允许把进程设成子收割者，第一层清理在这里做不了：%v", err)
	}
	b := newReaperBackend(t)
	dir, _ := leaveBehind(t, b, "adopt", sleeper)
	pid := waitLeftovers(t, dir.Host, 1)[0]
	waitParent(t, pid, os.Getpid(), "后台进程应被收养到 Runner 名下")
	if !b.Cleanup(dir) {
		t.Error("任务目录应已删除")
	}
	assertGone(t, pid, "被收养的孤儿")
}

// 第二层：进程不是 Runner 的子进程（Runner 没有被设成子收割者，孤儿被别的进程收养了），
// 但工作目录在任务目录之下——按工作目录找到并结束。
func TestCleanupKillsByWorkingDirectory(t *testing.T) {
	if err := setSubreaper(false); err != nil {
		t.Skipf("本机不允许调整子收割者设置：%v", err)
	}
	b := newReaperBackend(t)
	dir, _ := leaveBehind(t, b, "by-cwd", sleeper)
	pid := waitLeftovers(t, dir.Host, 1)[0]
	if ppid, _, _, _ := statOf(pid); ppid == os.Getpid() {
		t.Fatalf("前提不成立：这个进程被收养到了测试进程名下（父进程 %d）", ppid)
	}
	if !b.Cleanup(dir) {
		t.Error("任务目录应已删除")
	}
	assertGone(t, pid, "按工作目录找到的进程")
}

// 不误伤：目录名以这个任务的目录名开头的另一个任务留下的进程、另一个任务里还在运行的步骤，都不结束。
func TestCleanupSparesOtherTasksProcesses(t *testing.T) {
	if err := setSubreaper(false); err != nil {
		t.Skipf("本机不允许调整子收割者设置：%v", err)
	}
	b := newReaperBackend(t)
	dirShort, _ := leaveBehind(t, b, "spare", sleeper) // 目录 task-spare
	pidShort := waitLeftovers(t, dirShort.Host, 1)[0]
	dirLong, _ := leaveBehind(t, b, "spare-more", sleeper) // 目录 task-spare-more（以 task-spare 开头）
	pidLong := waitLeftovers(t, dirLong.Host, 1)[0]
	running := startRunningStep(t, b, "spare-running") // 另一个任务还在运行的步骤

	if !b.Cleanup(dirShort) {
		t.Error("任务目录应已删除")
	}
	assertGone(t, pidShort, "task-spare 留下的进程")
	assertAlive(t, pidLong, "task-spare-more 留下的进程")
	assertAlive(t, running.pid, "另一个任务还在运行的步骤")

	stopRunningStep(running)
	b.Cleanup(dirLong)
	assertGone(t, pidLong, "task-spare-more 留下的进程")
	b.Cleanup(running.dir)
}

// 还有别的任务在跑的时候（第一层）：只结束能归到这个任务名下的孤儿——它的进程组是这个任务某一步的。
// 另一个任务留下的孤儿与它还在运行的步骤都不碰。
func TestCleanupWithOtherTaskRunningKillsOnlyOwnOrphans(t *testing.T) {
	if err := BecomeSubreaper(); err != nil {
		t.Skipf("本机不允许把进程设成子收割者，第一层清理在这里做不了：%v", err)
	}
	b := newReaperBackend(t)
	dirA, _ := leaveBehind(t, b, "own-a", sleeper)
	pidA := waitLeftovers(t, dirA.Host, 1)[0]
	dirB, _ := leaveBehind(t, b, "own-b", sleeper)
	pidB := waitLeftovers(t, dirB.Host, 1)[0]
	running := startRunningStep(t, b, "own-running")
	waitParent(t, pidA, os.Getpid(), "own-a 留下的进程应被收养到 Runner 名下")
	waitParent(t, pidB, os.Getpid(), "own-b 留下的进程应被收养到 Runner 名下")

	if !b.Cleanup(dirA) {
		t.Error("任务目录应已删除")
	}
	assertGone(t, pidA, "own-a 留下的进程")
	assertAlive(t, pidB, "own-b 留下的进程")
	assertAlive(t, running.pid, "另一个任务还在运行的步骤")

	stopRunningStep(running)
	b.Cleanup(dirB)
	assertGone(t, pidB, "own-b 留下的进程")
	b.Cleanup(running.dir)
}

// sessionId 一个进程所在会话的首领的进程号（getsid(2)；Go 的 syscall 包没有把它导出来）。进程不在了返回 false。
func sessionId(pid int) (int, bool) {
	n, _, errno := syscall.Syscall(syscall.SYS_GETSID, uintptr(pid), 0, 0)
	if errno != 0 {
		return 0, false
	}
	return int(n), true
}

// waitOwnSession 等到 pid 自己成了一个会话的首领（后台进程里的 setsid 已经生效），返回 true。
//
// 不能查一次就下结论：这个后台进程是那一步临退出时才启动的，那一步一返回测试就去看它，它可能还没来得及执行 setsid
// （那一瞬间它还在那一步的进程组里）。等满还没有成、或者它已经不在了，返回 false 和原因。
func waitOwnSession(pid int) (bool, string) {
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, pgid, _, ok := statOf(pid)
		if !ok {
			return false, fmt.Sprintf("机器上的 setsid 另起了进程（编号 %d 的进程已经不在）", pid)
		}
		if sid, ok := sessionId(pid); ok && sid == pid {
			return true, ""
		}
		if time.Now().After(deadline) {
			return false, fmt.Sprintf("这台机器上 setsid 没有让它离开那一步的进程组（进程组 %d）", pgid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// 离开了进程组、又把工作目录换到任务目录之外的后台进程（setsid 之后再 cd 走）：归不到这个任务名下。
// 有别的任务在跑时它被留着（免得误伤别的任务还在用的进程）；等只剩它的时候（最后一个任务结束），
// 收养到 Runner 名下的孤儿都算那个任务的，一并结束。
func TestCleanupKillsUnattributableOrphanOnlyWhenSole(t *testing.T) {
	if err := BecomeSubreaper(); err != nil {
		t.Skipf("本机不允许把进程设成子收割者，第一层清理在这里做不了：%v", err)
	}
	b := newReaperBackend(t)
	dirA, out := leaveBehind(t, b, "alone", "setsid "+escaper+" & echo $!")
	pidA, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil || pidA <= 0 {
		t.Skipf("这一步没有给出后台进程的编号（%q），这一条验证不了", out)
	}
	t.Cleanup(func() { _ = syscall.Kill(pidA, syscall.SIGKILL) })
	if ok, why := waitOwnSession(pidA); !ok {
		t.Skipf("%s，这一条验证不了", why)
	}
	if cwd := cwdOf(pidA); cwd == "" || underHere(cwd, realPath(dirA.Host)) {
		t.Fatalf("前提不成立：这个进程的工作目录还在任务目录里（%q）", cwd)
	}
	waitParent(t, pidA, os.Getpid(), "它应被收养到 Runner 名下")

	running := startRunningStep(t, b, "alone-running")
	b.Cleanup(dirA)
	assertAlive(t, pidA, "有别的任务在跑时归不到这个任务名下的孤儿")

	stopRunningStep(running)
	b.Cleanup(running.dir)
	assertGone(t, pidA, "只剩它的时候被结束的孤儿")
}

// behindShell 留下一个隔着一层壳的后台进程：壳（后台的子 shell）留下那个进程之后自己不退出，那个进程自成会话（setsid）、
// 工作目录换到了 outside 之下，是壳的子进程。壳把自己的进程号写进 bFile，那个进程把它的写进 cFile；
// outside、bFile、cFile 里不能有引号和空格。这一步结束后壳被收养到 Runner 名下，后台进程仍是它的子进程。
func behindShell(outside, bFile, cFile string) string {
	return fmt.Sprintf(`sh -c 'echo $$ > %s; cd %s; setsid sh -c "echo \$\$ > %s; exec sleep 300" </dev/null >/dev/null 2>&1; sleep 300' >/dev/null 2>&1 & sleep 1`, bFile, outside, cFile)
}

// waitPidFile 等到 name 里写进了一个进程号，返回它。
func waitPidFile(t *testing.T, name string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if b, err := os.ReadFile(name); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 {
				return pid
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("等不到 %s 里写出进程号", name)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// leaveBehindShell 经后端留下 behindShell 那样的两个进程，等它们各就各位（壳被收养到 Runner 名下、后台进程自成会话），
// 返回任务目录与壳、后台进程的进程号；测试退出时兜底结束它们。这台机器上的 setsid 另起了进程、后台进程不是壳的子进程时，测试跳过。
func leaveBehindShell(t *testing.T, b *WorkspaceBackend, taskID string) (*TaskDir, int, int) {
	t.Helper()
	outside := t.TempDir()
	bFile, cFile := filepath.Join(outside, "b.pid"), filepath.Join(outside, "c.pid")
	dir, _ := leaveBehind(t, b, taskID, behindShell(outside, bFile, cFile))
	shell, stray := waitPidFile(t, bFile), waitPidFile(t, cFile)
	for _, pid := range []int{shell, stray} {
		t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	}
	if ok, why := waitOwnSession(stray); !ok {
		t.Skipf("%s，这一条验证不了", why)
	}
	waitParent(t, shell, os.Getpid(), "壳应被收养到 Runner 名下")
	if ppid, _, _, _ := statOf(stray); ppid != shell {
		t.Skipf("这台机器上的 setsid 另起了一个进程（后台进程的父进程是 %d，不是壳 %d），这一条验证不了", ppid, shell)
	}
	return dir, shell, stray
}

// 隔着一层壳的后台进程：清理先结束壳，壳退出时后台进程才被过继到 Runner 名下——只扫一遍找不到它。
// 清理要多扫几遍，直到没有新的要结束的进程。
func TestCleanupKillsOrphanBehindLeftoverShell(t *testing.T) {
	if err := BecomeSubreaper(); err != nil {
		t.Skipf("本机不允许把进程设成子收割者，第一层清理在这里做不了：%v", err)
	}
	b := newReaperBackend(t)
	dir, shell, stray := leaveBehindShell(t, b, "behind-shell")

	if !b.Cleanup(dir) {
		t.Error("任务目录应已删除")
	}
	assertGone(t, shell, "壳")
	assertGone(t, stray, "隔着一层壳的后台进程")
}

// 有别的任务在跑的时候同样结束它们：壳的进程组还是这一步的（归得到这个任务名下），壳名下的后台进程随它算作这个任务的；
// 另一个任务还在运行的步骤不碰。
func TestCleanupWithOtherTaskRunningKillsOrphanBehindLeftoverShell(t *testing.T) {
	if err := BecomeSubreaper(); err != nil {
		t.Skipf("本机不允许把进程设成子收割者，第一层清理在这里做不了：%v", err)
	}
	b := newReaperBackend(t)
	dir, shell, stray := leaveBehindShell(t, b, "behind-running-a")
	running := startRunningStep(t, b, "behind-running-b")

	if !b.Cleanup(dir) {
		t.Error("任务目录应已删除")
	}
	assertGone(t, shell, "壳")
	assertGone(t, stray, "隔着一层壳的后台进程")
	assertAlive(t, running.pid, "另一个任务还在运行的步骤")

	stopRunningStep(running)
	b.Cleanup(running.dir)
}

// 清理要重复几遍、中间还带着等待，这期间别的任务可能刚开始一步：每一遍都重新取「Runner 自己启动的子进程」名单，
// 这一步不会被当成孤儿结束。这里直接调用 killStray，把时机固定下来：第一遍扫描之后才有「另一个任务启动了一步并登记」，
// 第二遍才扫得到它。名单只在开头取一次的话，第二遍会把它当成这个任务留下的孤儿（只有这一个任务在跑时第一层不看归属）。
func TestKillStraySparesStepStartedDuringCleanup(t *testing.T) {
	if err := BecomeSubreaper(); err != nil {
		t.Skipf("本机不允许把进程设成子收割者，第一层清理在这里做不了：%v", err)
	}
	b := newReaperBackend(t)
	dir, _ := leaveBehind(t, b, "late-step", sleeper) // 这个任务留下的孤儿：第一遍结束它，之后清理还要再扫
	orphan := waitLeftovers(t, dir.Host, 1)[0]
	waitParent(t, orphan, os.Getpid(), "后台进程应被收养到 Runner 名下")
	// 这个任务结束了：取走它的记录，在跑的名单里不再有它（与 stopStray 做的相同）
	b.mu.Lock()
	trace := b.tasks[dir.TaskID]
	delete(b.tasks, dir.TaskID)
	b.mu.Unlock()
	if trace == nil {
		t.Fatal("任务 late-step 不在在跑的名单里")
	}
	t.Cleanup(func() { b.Cleanup(dir) })

	late := exec.Command("sleep", "300") // 另一个任务的步骤：自成一个进程组，工作目录不在任务目录里
	late.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	t.Cleanup(func() {
		if late.Process != nil {
			_ = late.Process.Kill()
			_, _ = late.Process.Wait()
		}
	})
	calls := 0
	snapshot := func() (map[int]bool, bool) {
		calls++
		if calls == 1 {
			// 第一遍扫描之后：另一个任务启动了一步，启动成功立即登记
			if err := late.Start(); err != nil {
				t.Fatal(err)
			}
			childStarted(late.Process.Pid)
		}
		return b.registrySnapshot()
	}
	t.Cleanup(func() {
		if late.Process != nil {
			childFinished(late.Process.Pid)
		}
	})

	if n := killStray(trace, snapshot); n != 1 {
		t.Errorf("只应结束那一个孤儿，实际结束 %d 个", n)
	}
	if calls < 2 {
		t.Fatalf("清理应至少扫两遍（名单取了 %d 次）", calls)
	}
	assertGone(t, orphan, "这个任务留下的孤儿")
	assertAlive(t, late.Process.Pid, "清理期间别的任务刚开始的步骤")
}

// 尽力而为的边界（README「已知限制」里写了）：Runner 做不了子收割者（第一层没有）时，既离开了进程组、
// 又把工作目录换到任务目录之外的后台进程，清理找不到它——这个用例把它钉住：清理之后它还在，由测试自己结束。
func TestCleanupCannotFindOrphanThatLeftGroupAndDirectory(t *testing.T) {
	if err := setSubreaper(false); err != nil {
		t.Skipf("本机不允许调整子收割者设置：%v", err)
	}
	b := newReaperBackend(t)
	dirA, out := leaveBehind(t, b, "escaped", "setsid "+escaper+" & echo $!")
	pidA, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil || pidA <= 0 {
		t.Skipf("这一步没有给出后台进程的编号（%q），这一条验证不了", out)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(pidA, syscall.SIGKILL)
		var ws syscall.WaitStatus
		_, _ = syscall.Wait4(pidA, &ws, syscall.WNOHANG, nil)
	})
	if ok, why := waitOwnSession(pidA); !ok {
		t.Skipf("%s，这一条验证不了", why)
	}
	if cwd := cwdOf(pidA); cwd == "" || underHere(cwd, realPath(dirA.Host)) {
		t.Fatalf("前提不成立：这个进程的工作目录还在任务目录里（%q）", cwd)
	}
	if ppid, _, _, _ := statOf(pidA); ppid == os.Getpid() {
		t.Fatalf("前提不成立：这个进程被收养到了测试进程名下")
	}

	b.Cleanup(dirA)
	assertAlive(t, pidA, "两层都找不到的后台进程（已知限制）")
	_ = syscall.Kill(pidA, syscall.SIGKILL)
}

// 只按真实路径比较：工作目录是经符号链接进来的，进程看到的是真实路径，两边解析之后仍然对得上。
func TestCleanupMatchesRealPathWhenWorkRootIsSymlink(t *testing.T) {
	if err := setSubreaper(false); err != nil {
		t.Skipf("本机不允许调整子收割者设置：%v", err)
	}
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	b, err := New(link, "", "auto", Workspace)
	if err != nil {
		t.Fatal(err)
	}
	skipNoShell(t)
	dir, _ := leaveBehind(t, b, "sym", sleeper)
	pid := waitLeftovers(t, dir.Host, 1)[0]
	if cwd := cwdOf(pid); cwd == dir.Host {
		t.Fatalf("前提不成立：进程的工作目录与任务目录的写法相同（%s），符号链接没有起作用", cwd)
	}
	if !b.Cleanup(dir) {
		t.Error("任务目录应已删除")
	}
	assertGone(t, pid, "工作目录经符号链接给出的进程")
}

// startOutside 在 dir 里启动一个要跑很久的进程（相当于作业留下的进程：自成进程组，与 Runner 启动作业步骤时一样），
// 测试结束时兜底结束。
func startOutside(t *testing.T, dir string) *exec.Cmd {
	t.Helper()
	skipNoShell(t)
	cmd := exec.Command(Shell(), "-c", "sleep 300")
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); _ = cmd.Wait() })
	return cmd
}

// swapWithLink 把 path 挪到 path.moved，原处留一个指向 target 的符号链接。
func swapWithLink(t *testing.T, path, target string) {
	t.Helper()
	if err := os.Rename(path, path+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}

// startDetached 在 dir 里留下一个与测试进程没有直接父子关系、自成进程组的长驻进程，返回它的进程号；测试结束时兜底结束。
// 它相当于工位应用自己的进程：同一个系统用户，工作目录在任务目录之外。这台机器上 setsid 不能让它离开测试进程的进程组时，测试跳过。
func startDetached(t *testing.T, dir string) int {
	t.Helper()
	skipNoShell(t)
	cmd := exec.Command(Shell(), "-c", "setsid sleep 300 >/dev/null 2>&1 & echo $!")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || pid <= 0 {
		t.Fatalf("没有得到后台进程的编号（%q）", out)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		var ws syscall.WaitStatus
		_, _ = syscall.Wait4(pid, &ws, syscall.WNOHANG, nil)
	})
	if ok, why := waitOwnSession(pid); !ok {
		t.Skipf("%s，这一条验证不了", why)
	}
	if ppid, _, _, _ := statOf(pid); ppid == os.Getpid() {
		t.Fatalf("前提不成立：这个进程被收养到了测试进程名下（父进程 %d）", ppid)
	}
	return pid
}

// 任务目录在任务进行中被换成了指向别处的符号链接（作业与 Runner 是同一个系统用户，做得到）：清理只删链接，
// 不顺着链接去结束别处的进程，也不删它指向的目录。
func TestCleanupDoesNotFollowReplacedTaskDirectory(t *testing.T) {
	if err := setSubreaper(false); err != nil {
		t.Skipf("本机不允许调整子收割者设置：%v", err)
	}
	b := newReaperBackend(t)
	dir, _ := leaveBehind(t, b, "swapped", "true")
	home := t.TempDir()
	outside := startDetached(t, home)
	swapWithLink(t, dir.Host, home)

	b.Cleanup(dir)
	assertAlive(t, outside, "符号链接指向的目录里的进程")
	if _, err := os.Lstat(dir.Host); !os.IsNotExist(err) {
		t.Error("换成符号链接的任务目录应已删除")
	}
	if _, err := os.Stat(home); err != nil {
		t.Errorf("符号链接指向的目录不该被动到：%v", err)
	}
	_ = os.RemoveAll(dir.Host + ".moved")
}

// 辅助目录（任务目录旁边的 <任务目录>.etc）同样可能被换成符号链接：结果相同。
func TestCleanupDoesNotFollowReplacedAuxDirectory(t *testing.T) {
	if err := setSubreaper(false); err != nil {
		t.Skipf("本机不允许调整子收割者设置：%v", err)
	}
	b := newReaperBackend(t)
	dir, _ := leaveBehind(t, b, "swapped-aux", "true")
	home := t.TempDir()
	outside := startDetached(t, home)
	swapWithLink(t, dir.AuxDir(), home)

	if !b.Cleanup(dir) {
		t.Error("任务目录应已删除")
	}
	assertAlive(t, outside, "符号链接指向的目录里的进程")
	if _, err := os.Stat(home); err != nil {
		t.Errorf("符号链接指向的目录不该被动到：%v", err)
	}
	_ = os.RemoveAll(dir.AuxDir() + ".moved")
}

// SweepStale：Runner 重新启动时（换一个新的后端对象，原来的登记都不在了），上一次运行留下的任务目录连同里面
// 工作目录的进程一并清掉；任务目录之外的进程、不以 task- 开头的项、符号链接指向的地方都不动。
func TestSweepStaleHandlesLeftoverTaskDirectories(t *testing.T) {
	b := newReaperBackend(t)
	stale := filepath.Join(b.workRoot, "task-stale-1")
	if err := os.MkdirAll(filepath.Join(stale, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { killLeftovers(stale) })
	inside := startOutside(t, filepath.Join(stale, "sub"))
	if err := os.MkdirAll(filepath.Join(b.workRoot, "task-stale-1.etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	linkTarget := t.TempDir()
	linked := startOutside(t, linkTarget)
	if err := os.Symlink(linkTarget, filepath.Join(b.workRoot, "task-stale-link")); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(b.workRoot, "not-a-task")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	// 上一次运行的 Runner 也建过作业目录（工作目录里有标记文件）：以 task- 开头的项，包括认不出内容的符号链接，都是它建的。
	// 没有标记文件时认不出的项不动，见 TestSweepStaleLeavesForeignTaskEntries
	markWorkRoot(b.workRoot)
	home := t.TempDir()
	outside := startOutside(t, home)

	fresh, err := New(b.workRoot, "", "auto", Workspace)
	if err != nil {
		t.Fatal(err)
	}
	res := fresh.SweepStale()
	_ = inside.Wait() // 它是测试进程的子进程，由这里收尸

	assertGone(t, inside.Process.Pid, "上一次运行留下的任务目录里的进程")
	assertAlive(t, outside.Process.Pid, "任务目录之外的进程")
	assertAlive(t, linked.Process.Pid, "符号链接指向的目录里的进程")
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Error("上一次运行留下的任务目录应已删除")
	}
	if _, err := os.Stat(filepath.Join(b.workRoot, "task-stale-1.etc")); !os.IsNotExist(err) {
		t.Error("上一次运行留下的辅助目录应已删除")
	}
	if _, err := os.Lstat(filepath.Join(b.workRoot, "task-stale-link")); !os.IsNotExist(err) {
		t.Error("工作目录里名字像任务目录的符号链接应已删除")
	}
	if _, err := os.Stat(linkTarget); err != nil {
		t.Errorf("符号链接指向的目录不该被动到：%v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Errorf("不以 task- 开头的目录不该被动到：%v", err)
	}
	// 那一组进程有几个取决于解释程序对单条命令是否直接切换过去（有的解释程序自己再留一个子进程），只要求都结束、目录都删掉
	if res.Processes < 1 || res.Directories != 3 {
		t.Errorf("应删掉 3 项、至少结束 1 个进程，实际 %+v", res)
	}
	if left := leftovers(stale); len(left) != 0 {
		t.Errorf("上一次运行留下的任务目录里还有 %d 个进程：%v", len(left), left)
	}
	// SweepResult 带切片（Failed），不能整体比较，逐项看
	if again := fresh.SweepStale(); again.Directories != 0 || again.Processes != 0 || again.Skipped != 0 || len(again.Failed) != 0 {
		t.Errorf("再清一遍应什么都不做，实际 %+v", again)
	}
}
