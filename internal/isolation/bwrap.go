// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package isolation

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/config"
)

// BwrapBackend：Linux 强隔离后端——bubblewrap（命名空间）+ 用户级 systemd scope（cgroup 上限）+ 默认无网络。
//
// strong 的三件硬条件（ADR-004），自评缺一件就只报 workspace——不得虚报：
//
//	命名空间   bwrap --unshare-user/pid/net/ipc/uts，--cap-drop ALL，--disable-userns
//	cgroup     每个任务一个 systemd-run --user --scope：MemoryMax / MemorySwapMax=0 / CPUQuota / TasksMax
//	出站网络   --unshare-net → 沙箱里只有 loopback；要外部文件只能走 Runner 的 host 侧 fetch（白名单）
//
// 主机前置（deploy/strong_worker_host.sh）：bubblewrap；Ubuntu 24.04 起 AppArmor 放行 bwrap 的非特权 userns；
// 工位用户 loginctl enable-linger（有自己的 user manager 才能建 scope；不需要 polkit）。
//
// 拼参数与判断沙箱有没有搭起来的那一部分在 bwrapLauncher（bwrap_args.go），它不依赖 Linux 特有的调用。
type BwrapBackend struct {
	bwrapLauncher
	workRoot string

	caps     Caps
	override string // 显式指定的级别（只能往低报）
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// NewBwrap 创建 bwrap 后端。有没有 user manager（/run/user/<uid>/bus）决定能不能给任务套 scope。
func NewBwrap(workRoot, basePath string, limits config.Limits) (*BwrapBackend, error) {
	// 与工作目录后端相同：工作目录只让本用户进出（见 workspace.go 的 New）
	if err := os.MkdirAll(workRoot, 0o700); err != nil {
		return nil, err
	}
	b := &BwrapBackend{workRoot: workRoot}
	b.basePath, b.limits = basePath, limits
	b.bwrapPath, b.systemdRunPath = "/usr/bin/bwrap", "/usr/bin/systemd-run"
	b.caps = Caps{Namespaces: true, NetworkIsolated: true}
	b.runtimeDir = os.Getenv("XDG_RUNTIME_DIR")
	if b.runtimeDir == "" {
		b.runtimeDir = "/run/user/" + strconv.Itoa(os.Getuid())
	}
	b.useScope = exists(b.runtimeDir + "/bus")
	b.inst = instanceID()
	// 沙箱里的启动信号（见 sandboxStartWrapper）：沙箱里的 shell 与主机上是同一个；自评时确认收得到才保留
	b.shell, b.startSignal = Shell(), true
	return b, nil
}

// instanceID：进程内每个后端实例一个随机标识，拼进 scope 单元名。
func instanceID() string {
	var buf [2]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return strconv.FormatInt(int64(os.Getpid())&0xffff, 16)
	}
	return hex.EncodeToString(buf[:])
}

// Init 探测主机上哪些只读目录存在（merged-usr 的 /bin 等是指向 /usr 的符号链接，直接 ro-bind 即可）。
func (b *BwrapBackend) Init() error {
	b.hostRo = filterExists(hostRoCandidates)
	b.etcRo = filterExists(etcRoCandidates)
	return nil
}

func filterExists(items []string) []string {
	var out []string
	for _, p := range items {
		if exists(p) {
			out = append(out, p)
		}
	}
	return out
}

func (b *BwrapBackend) Kind() string { return "bwrap" }

// MaxLevel：三件齐备才是 strong，否则 workspace。
func (b *BwrapBackend) MaxLevel() string { return LevelFor(b.caps, Workspace) }

func (b *BwrapBackend) Level() string {
	if b.override != "" {
		return b.override
	}
	return b.MaxLevel()
}

// SetLevel 只能往低报。
func (b *BwrapBackend) SetLevel(level string) {
	if Rank(level) <= Rank(b.MaxLevel()) {
		b.override = level
	}
}

func (b *BwrapBackend) Caps() Caps { return b.caps }

// SetTaskHome：沙箱里的 HOME 固定是 tmpfs 上的 /tmp/home，任务碰不到工位的家目录——无事可做。
func (b *BwrapBackend) SetTaskHome(string) {}

func (b *BwrapBackend) BaseEnv() []string {
	return []string{"PATH=" + b.path(), "HOME=/tmp/home", "LANG=C.UTF-8", "LC_ALL=C.UTF-8", "TERM=dumb", "CI=1", "OHPCD_SANDBOX=bwrap"}
}

func (b *BwrapBackend) writeSyntheticEtc(aux string) error {
	uid, gid := os.Getuid(), os.Getgid()
	files := []struct{ name, body string }{
		{"passwd", fmt.Sprintf("runner:x:%d:%d:runner:/tmp/home:/bin/sh\n", uid, gid)},
		{"group", fmt.Sprintf("runner:x:%d:\n", gid)},
		{"hostname", "ohpcd-task\n"},
		{"hosts", "127.0.0.1 localhost\n::1 localhost\n"},
		{"nsswitch.conf", "passwd: files\ngroup: files\nhosts: files\n"},
		{"resolv.conf", ""},
	}
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(aux, f.name), []byte(f.body), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func (b *BwrapBackend) Prepare(taskID string) (*TaskDir, error) {
	if err := checkTaskID(taskID); err != nil {
		return nil, err
	}
	claimWorkRoot(b.workRoot)
	host := filepath.Join(b.workRoot, "task-"+taskID)
	aux := auxDir(&TaskDir{Host: host})
	for _, d := range []string{host, aux} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, err
		}
	}
	if err := b.writeSyntheticEtc(aux); err != nil {
		return nil, err
	}
	return &TaskDir{TaskID: taskID, Host: host, Guest: SandboxWork}, nil
}

// killScope：scope 里可能还有进程组之外的残留（bwrap 自己新起了会话），整个 scope 一并杀掉。尽力而为。
func (b *BwrapBackend) killScope(unit string) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	systemctl := filepath.Join(filepath.Dir(b.systemdRunPath), "systemctl")
	cmd := exec.CommandContext(ctx, systemctl, "--user", "kill", "--signal=KILL", "--kill-who=all", unit+".scope")
	cmd.Env = b.scopeEnv()
	_ = cmd.Run()
}

// Run 在沙箱里执行一步。沙箱或 scope 没搭起来时返回错误（基础设施问题，不算作业失败）；作业自己的失败照常带回
// 退出码与输出。
func (b *BwrapBackend) Run(ctx context.Context, dir *TaskDir, spec RunSpec) (*RunResult, error) {
	res, cgroupFile, started, err := b.run(ctx, dir, spec)
	if err != nil {
		return nil, err
	}
	if b.setupFailed(res, cgroupFile != "" && exists(cgroupFile), started) {
		return nil, fmt.Errorf("沙箱启动失败：%s", firstLine(string(res.Stderr)))
	}
	return res, nil
}

// run 起进程、等它结束，带回结果、cgroup 证据文件的路径，以及有没有收到沙箱里的启动信号。
func (b *BwrapBackend) run(ctx context.Context, dir *TaskDir, spec RunSpec) (res *RunResult, cgroupFile string, started bool, err error) {
	command, env, unit, cgroupFile, err := b.command(dir, spec)
	if err != nil {
		return nil, "", false, err
	}
	if ctx.Err() != nil {
		return &RunResult{Aborted: true, Code: -1}, cgroupFile, false, nil
	}
	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = time.Hour
	}
	if cgroupFile != "" {
		_ = os.Remove(cgroupFile)
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(cctx, command[0], command[1:]...)
	cmd.Env = env
	if spec.Stdin != nil {
		cmd.Stdin = bytes.NewReader(spec.Stdin)
	}
	cmdStdout, cmdStderr, stdout, stderr := outputWriters(spec)
	cmd.Stdout, cmd.Stderr = cmdStdout, cmdStderr
	setProcessGroup(cmd)
	cmd.Cancel = func() error {
		err := killGroup(cmd.Process)
		if unit != "" {
			go b.killScope(unit)
		}
		return err
	}
	cmd.WaitDelay = 3 * time.Second
	var signal *startWatcher
	if b.usesStartSignal() {
		if signal, err = attachStartSignal(cmd); err != nil {
			return nil, cgroupFile, false, fmt.Errorf("进程启动失败：%w", err)
		}
	}
	start := time.Now()
	if err := cmd.Start(); err != nil {
		if signal != nil {
			signal.close()
		}
		return nil, cgroupFile, false, fmt.Errorf("进程启动失败：%w", err)
	}
	if signal != nil {
		// 子进程已经拿到写端：Runner 自己的这份现在就关，子进程退出后读端才读得到结尾
		signal.releaseWriter()
	}
	res, err = waitStarted(ctx, cctx, cmd, stdout, stderr, start)
	if signal != nil {
		if err == nil {
			started = signal.confirm()
		}
		signal.close()
	}
	return res, cgroupFile, started, err
}

// startSignalWait：子进程退出之后，启动信号还没有到时最多再等这么久（见 startWatcher.confirm）。
const startSignalWait = 2 * time.Second

// startWatcher 在另一个协程里读启动信号管道的读端（写端是子进程里的描述符 3，见 sandboxStartWrapper）：
// 读到字节就是收到了沙箱里的启动信号，读到结尾就是写端都关了、不会再有信号。
type startWatcher struct {
	r, w    *os.File // w 是 Runner 这一侧的写端：子进程启动之后就关掉（releaseWriter）
	started atomic.Bool
	got     chan struct{} // 收到了启动信号（只关一次）
	done    chan struct{} // 管道读到了结尾
}

// attachStartSignal 建启动信号的管道，把写端作为描述符 3 交给子进程：os/exec.Cmd.ExtraFiles 的第 i 项在子进程里是
// 描述符 3+i（ExtraFiles 在 Windows 上不支持，所以这一段只在 Linux 上编译）。这个描述符经 env 传给 bwrap，bwrap 再原样
// 交给沙箱里的命令；套了 scope 时 systemd-run --scope 也照样往下传（实测）。
func attachStartSignal(cmd *exec.Cmd) (*startWatcher, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd.ExtraFiles = []*os.File{w}
	sw := &startWatcher{r: r, w: w, got: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(sw.done)
		buf := make([]byte, 64)
		for {
			n, err := r.Read(buf)
			if n > 0 && sw.started.CompareAndSwap(false, true) {
				close(sw.got)
			}
			if err != nil {
				return
			}
		}
	}()
	return sw, nil
}

// confirm 在子进程退出之后给出结论：沙箱里的启动信号到没到。没有到时等到管道读到结尾为止——写端都关了，才能确定
// 不会再有。作业留下的后台进程可能还攥着写端，管道就一直读不到结尾，所以最多等 startSignalWait。
func (sw *startWatcher) confirm() bool {
	if !sw.started.Load() {
		select {
		case <-sw.got:
		case <-sw.done:
		case <-time.After(startSignalWait):
		}
	}
	return sw.started.Load()
}

// releaseWriter 关掉 Runner 这一侧的写端。子进程启动之后就要关：写端只在子进程手里了，子进程一退出，读端才读得到
// 结尾，confirm 才能马上给出「没有启动信号」的结论。
func (sw *startWatcher) releaseWriter() {
	if sw.w != nil {
		_ = sw.w.Close()
		sw.w = nil
	}
}

// close 关掉读端和还没关的写端。
func (sw *startWatcher) close() {
	sw.releaseWriter()
	_ = sw.r.Close()
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return s
}

// Evidence：scope 内进程在进沙箱前写下的 cgroup.txt——路径 + memory.max + pids.max + cpu.max。
func (b *BwrapBackend) Evidence(dir *TaskDir) map[string]string {
	data, err := os.ReadFile(filepath.Join(auxDir(dir), "cgroup.txt"))
	if err != nil || len(data) == 0 {
		return map[string]string{}
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if lines[0] == "" {
		return map[string]string{}
	}
	get := func(i int) string {
		if i < len(lines) {
			return lines[i]
		}
		return "?"
	}
	return map[string]string{
		"cgroup": lines[0], "memory_max": get(1), "pids_max": get(2), "cpu_max": get(3),
	}
}

func (b *BwrapBackend) Cleanup(dir *TaskDir) bool {
	cleaned, _ := b.CleanupWithProblem(dir)
	return cleaned
}

// CleanupWithProblem 同 Cleanup，另外给出没清干净的原因（哪些路径还在、删除时的错误，见 cleanup.go）。
func (b *BwrapBackend) CleanupWithProblem(dir *TaskDir) (bool, string) {
	if !ValidTaskID(dir.TaskID) {
		// 说明里不带路径：路径里有任务号原文，写法不对的任务号不回显（见 ValidTaskID）
		return false, "任务号不合规，没有清理任务目录"
	}
	return removeTaskDirs(dir.Host, auxDir(dir))
}

// SweepStale 清掉上一次运行中断时留下的任务目录与辅助目录，做法与工作目录后端相同（见 WorkspaceBackend.SweepStale）：
// 两个后端的目录名一样，都是工作目录下以 task- 开头的项（任务目录 task-<任务号>，旁边的辅助目录 task-<任务号>.etc）。
func (b *BwrapBackend) SweepStale() SweepResult { return sweepStale(b.workRoot, b.underWorkRoot) }

func (b *BwrapBackend) underWorkRoot(real string) bool {
	root, err := filepath.EvalSymlinks(b.workRoot)
	return err == nil && underDir(filepath.Clean(real), filepath.Clean(root))
}

// SelfCheck：按任务的真实形状（scope + bwrap）跑一次探针，三件硬条件按实测落定。
func (b *BwrapBackend) SelfCheck(ctx context.Context) (Caps, map[string]string, error) {
	shell := Shell()
	if shell == "" {
		return Caps{}, map[string]string{"error": "no /bin/sh"}, errors.New("没有 /bin/sh：无法执行任务")
	}
	dir, err := b.Prepare("selfcheck-" + strconv.FormatInt(time.Now().UnixNano(), 10))
	if err != nil {
		return Caps{}, nil, err
	}
	defer b.Cleanup(dir)
	probe := strings.Join([]string{
		`echo "procs=$(ls /proc | grep -cE '^[0-9]+$')"`,
		`echo "net=$(awk 'NR>2{gsub(":","",$1); printf "%s,", $1}' /proc/net/dev)"`,
		`[ -e /root ] && echo 'root=yes' || echo 'root=no'`,
		`[ -w /usr ] && echo 'usr=rw' || echo 'usr=ro'`,
		`echo "uid=$(id -u)"`,
	}, "; ")
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	detail := map[string]string{}
	r, _, started, err := b.run(cctx, dir, RunSpec{Command: []string{shell, "-c", probe}, Env: b.BaseEnv(), Timeout: 20 * time.Second})
	if err != nil {
		b.caps = Caps{}
		detail["error"] = err.Error()
		return b.caps, detail, err
	}
	kv := map[string]string{}
	for _, line := range strings.Split(string(r.Stdout), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			kv[k] = v
		}
	}
	procs, _ := strconv.Atoi(kv["procs"])
	namespaces := r.Code == 0 && procs > 0 && procs <= 12 && kv["root"] == "no" && kv["usr"] == "ro"
	networkIsolated := namespaces && kv["net"] == "lo,"
	cgroup := ""
	if b.useScope {
		if data, err := os.ReadFile(filepath.Join(auxDir(dir), "cgroup.txt")); err == nil {
			cgroup = string(data)
		}
	}
	cgroupLimits := scopeUnitRe.MatchString(cgroup) && !strings.Contains(cgroup, "?")

	b.caps = Caps{Namespaces: namespaces, NetworkIsolated: networkIsolated, CgroupLimits: cgroupLimits}
	if b.override != "" && Rank(b.override) > Rank(b.MaxLevel()) {
		b.override = ""
	}
	detail["exit"] = strconv.Itoa(r.Code)
	if r.Signal != "" {
		detail["exit"] = "signal " + r.Signal
	}
	if cgroup != "" {
		detail["cgroup"] = firstLine(cgroup)
	}
	if r.Code != 0 {
		detail["stderr"] = firstLine(string(r.Stderr))
	}
	for k, v := range kv {
		detail[k] = v
	}
	// 沙箱里的启动信号在这台机器上收不收得到（见 sandboxStartWrapper）：收不到就不再靠它，任务按标准错误里的
	// bwrap 报错行判断沙箱有没有搭起来（作业能伪造那几行，这个隐患在这台机器上因此仍在）
	if started {
		detail["start_signal"] = "ok"
	} else {
		b.startSignal = false
		detail["start_signal"] = "unconfirmed：没有收到沙箱里的启动信号，沙箱是否启动按标准错误判断"
	}
	return b.caps, detail, nil
}

var _ Backend = (*BwrapBackend)(nil)
