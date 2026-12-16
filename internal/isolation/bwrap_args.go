// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package isolation

// bwrap 后端里「拼参数、判断沙箱有没有搭起来」的那一部分（bwrapLauncher）。它不用 Linux 特有的调用，放在不带构建
// 约束的文件里：在别的平台上也能编译、能做单元测试（bwrap_args_test.go）。真正起进程的那一部分在 bwrap.go，
// 只在 Linux 上编译。

import (
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/config"
)

var (
	envKeyRe       = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	scopeUnitRe    = regexp.MustCompile(`ohpcd-task-[A-Za-z0-9-]+\.scope`)
	setupFailureRe = regexp.MustCompile(`(?m)^(bwrap: |Failed to start transient|Failed to (connect|activate))`)
	// 工作目录在沙箱里不存在：作业写错了，是这一步的失败，不是沙箱没搭起来
	chdirFaultRe = regexp.MustCompile(`(?m)^bwrap: Can't chdir`)

	hostRoCandidates = []string{"/bin", "/sbin", "/lib", "/lib64"}
	etcRoCandidates  = []string{"/etc/ssl", "/etc/ca-certificates", "/etc/alternatives"}
	// 只在沙箱里可见的合成 /etc：不带主机上的任何账号、配置
	syntheticEtc = []string{"passwd", "group", "hostname", "hosts", "nsswitch.conf", "resolv.conf"}
)

// cgroupLauncher：任务进程进了 scope、还没进沙箱时，先把自己实际所在的 cgroup 与上限写进证据文件
// （进了沙箱就看不到 /sys 了），再 exec 后面的命令。参数：$1 = 证据文件，其余 = 要 exec 的命令。
const cgroupLauncher = `cg=/sys/fs/cgroup$(cut -d: -f3 /proc/self/cgroup)` +
	`;{ printf '%s\n' "$cg"; cat "$cg/memory.max" 2>/dev/null || echo "?"` +
	`; cat "$cg/pids.max" 2>/dev/null || echo "?"` +
	`; cat "$cg/cpu.max" 2>/dev/null || echo "?"; } > "$1"; shift; exec "$@"`

// sandboxStartWrapper 是沙箱里先于作业运行的一小段 shell：往描述符 3 写一个字节，然后原样执行作业命令
// （exec：进程号不变，参数、环境、工作目录、输入输出都不变）。Runner 在管道的另一头读到这个字节，就知道沙箱已经搭好、
// 作业马上开始执行（安全审计 R-08）。
//
// 为什么需要它：以前靠标准错误里的「bwrap: 」行判断沙箱没搭起来，而那几行作业自己也写得出来——作业打印一行
// 「bwrap: …」再以 1 退出，就被算成基础设施问题，不算作业失败。这段 shell 只有在沙箱搭好之后才运行得到，它发出的
// 信号作业收不回去；沙箱没搭好时它没有运行，也就没有信号。
//
// 没有用 bwrap 的 --info-fd：实测 bubblewrap 0.9.0 在挂载之前就往它写了，绑定不存在的目录这类启动失败照样有输出，
// 分不出沙箱搭没搭好。
//
// 描述符 3 是 Runner 经 os/exec 的 ExtraFiles 交下来的，bwrap 把它原样交给沙箱里的命令；作业进程因此也攥着写端。
// 第一个命令的顺序是先重定向标准错误再打开描述符 3：描述符 3 没传进来时，这一行悄悄失败，作业照常执行。
const sandboxStartWrapper = `echo x 2>/dev/null >&3; exec "$@"`

// startSignalFD：启动信号在子进程里的描述符（os/exec.Cmd.ExtraFiles 的第 0 项）。
const startSignalFD = 3

type bwrapLauncher struct {
	basePath       string
	bwrapPath      string
	systemdRunPath string
	runtimeDir     string // /run/user/<uid>，建 scope 时连 user manager 用
	limits         config.Limits
	useScope       bool     // 每个任务套一层用户级 scope（cgroup 上限）
	hostRo         []string // 主机上存在、只读带进沙箱的目录
	etcRo          []string
	inst           string // 实例 id（随机 4 位十六进制）：scope 单元名在实例内唯一还不够，跨实例也不能撞
	seq            atomic.Uint64
	// startSignal：按沙箱里的启动信号判断沙箱是否启动（见 sandboxStartWrapper）。自评时确认收得到才保留；
	// shell 是沙箱里发出信号用的解释器（与主机上是同一个）。不靠启动信号时，按标准错误里的 bwrap 报错行判断。
	startSignal bool
	shell       string
}

func (l *bwrapLauncher) path() string {
	if l.basePath == "" {
		return config.DefaultBasePath
	}
	return l.basePath
}

// auxDir 是任务目录旁边的辅助目录（TaskDir.AuxDir）：合成的 /etc、cgroup 证据、作业日志都在这里。
// 沙箱只按文件名只读绑定合成 /etc 的那几个，其余的文件任务进程看不到。
func auxDir(dir *TaskDir) string { return dir.AuxDir() }

// resolveSandboxCwd：相对工作目录的 cwd → 沙箱内绝对路径；绝对路径 / 越界一律拒绝。
// 拼出来的始终是斜杠分隔的路径：它是沙箱里的路径，与 Runner 在哪个平台上无关。
func resolveSandboxCwd(cwd string) (string, error) {
	if cwd == "" {
		return SandboxWork, nil
	}
	if strings.HasPrefix(cwd, "/") || strings.Contains(cwd, "\\") {
		return "", fmt.Errorf("cwd 必须是相对工作目录的路径：%q", cwd)
	}
	abs := path.Join(SandboxWork, cwd)
	if abs != SandboxWork && !strings.HasPrefix(abs, SandboxWork+"/") {
		return "", fmt.Errorf("cwd 越界：%q", cwd)
	}
	return abs, nil
}

// usesStartSignal：这一次运行靠不靠沙箱里的启动信号——自评确认收得到，并且沙箱里有可用的 shell。
func (l *bwrapLauncher) usesStartSignal() bool { return l.startSignal && l.shell != "" }

// jobCommand 是沙箱里最后执行的命令。靠启动信号时不是作业命令本身，而是 sandboxStartWrapper：它先报一声，再原样执行
// 作业命令（$0 是 ohpcd-job，作业命令与参数原样跟在后面）。
func (l *bwrapLauncher) jobCommand(spec RunSpec) []string {
	job := spec.Command
	if l.usesStartSignal() {
		job = append([]string{l.shell, "-c", sandboxStartWrapper, "ohpcd-job"}, job...)
	}
	return job
}

// bwrapArgs 拼出 bwrap 的完整参数（含最后的命令）。
func (l *bwrapLauncher) bwrapArgs(dir *TaskDir, spec RunSpec) ([]string, error) {
	if len(spec.Command) == 0 {
		return nil, errors.New("command 为空")
	}
	cwd, err := resolveSandboxCwd(spec.Cwd)
	if err != nil {
		return nil, err
	}
	aux := auxDir(dir)
	args := []string{
		l.bwrapPath,
		"--unshare-user", "--unshare-pid", "--unshare-net", "--unshare-ipc", "--unshare-uts", "--unshare-cgroup-try",
		"--disable-userns", "--die-with-parent", "--new-session",
		"--cap-drop", "ALL",
		"--hostname", "ohpcd-task",
		"--ro-bind", "/usr", "/usr",
	}
	for _, d := range l.hostRo {
		args = append(args, "--ro-bind", d, d)
	}
	args = append(args, "--dir", "/etc")
	for _, f := range syntheticEtc {
		args = append(args, "--ro-bind", filepath.Join(aux, f), "/etc/"+f)
	}
	args = append(args, "--symlink", "/proc/mounts", "/etc/mtab")
	for _, d := range l.etcRo {
		args = append(args, "--ro-bind", d, d)
	}
	args = append(args,
		"--proc", "/proc",
		"--dev", "/dev",
		"--tmpfs", "/tmp",
		"--dir", "/tmp/home",
		"--bind", dir.Host, SandboxWork,
		"--chdir", cwd,
	)
	// HOME / TMPDIR 放在最后：重复键以最后一个为准，作业自己的 env 不能把它们改到别处
	env := append(append([]string(nil), spec.Env...), "HOME=/tmp/home", "TMPDIR=/tmp")
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		if !envKeyRe.MatchString(k) {
			return nil, fmt.Errorf("非法的环境变量名：%q", k)
		}
		args = append(args, "--setenv", k, v)
	}
	return append(append(args, "--"), l.jobCommand(spec)...), nil
}

func (l *bwrapLauncher) scopeEnv() []string {
	rt := l.runtimeDir
	return []string{
		"PATH=" + l.path(),
		"XDG_RUNTIME_DIR=" + rt,
		"DBUS_SESSION_BUS_ADDRESS=unix:path=" + rt + "/bus",
	}
}

// command 拼出真正起进程的命令：外层 env -i 清空环境（工位进程自己的变量一个都不带进去），
// 沙箱 env 只经 --setenv。套了 scope 时返回 scope 单元名与证据文件路径。
func (l *bwrapLauncher) command(dir *TaskDir, spec RunSpec) (command, env []string, unit, cgroupFile string, err error) {
	bw, err := l.bwrapArgs(dir, spec)
	if err != nil {
		return nil, nil, "", "", err
	}
	pathEnv := "PATH=" + l.path()
	if !l.useScope {
		return append([]string{"/usr/bin/env", "-i", pathEnv}, bw...), []string{pathEnv}, "", "", nil
	}
	unit = fmt.Sprintf("ohpcd-task-%s-%s-%d", unitSafe(dir.TaskID), l.inst, l.seq.Add(1))
	cgroupFile = filepath.Join(auxDir(dir), "cgroup.txt")
	command = []string{
		l.systemdRunPath, "--user", "--scope", "--quiet", "--collect",
		"--unit=" + unit,
		"-p", "MemoryMax=" + l.limits.MemoryMax,
		"-p", "MemorySwapMax=0",
		"-p", "CPUQuota=" + l.limits.CPUQuota,
		"-p", "TasksMax=" + strconv.Itoa(l.limits.TasksMax),
		"-p", "OOMPolicy=kill",
		"--", "/bin/sh", "-c", cgroupLauncher, "ohpcd-launch", cgroupFile,
		"/usr/bin/env", "-i", pathEnv,
	}
	return append(command, bw...), l.scopeEnv(), unit, cgroupFile, nil
}

// unitSafe：任务 id 里只留字母数字和连字符，取前 8 位做单元名。
func unitSafe(taskID string) string {
	var sb strings.Builder
	for _, r := range taskID {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' {
			sb.WriteRune(r)
		}
		if sb.Len() >= 8 {
			break
		}
	}
	return sb.String()
}

// setupFailed：这一次的失败是不是「沙箱没搭起来」。是的话属于基础设施问题，不算作业失败（不计重试次数）。
//
// started 为真表示收到了沙箱里的启动信号（见 sandboxStartWrapper）：沙箱已经搭好，作业开始执行过。之后的失败都是作业
// 自己的——它以 1 退出，或者它要运行的程序不存在。这时标准错误里的「bwrap: 」行不作为依据：作业自己也写得出来。
//
// 没有启动信号时（这台机器上启动信号不可用，或者沙箱确实没搭好）按原来的办法判断：退出码是 1，并且不像任务命令
// 自己退出的——launcher 没进 scope（没有证据文件），或者 bwrap / systemd-run 自己报错。
func (l *bwrapLauncher) setupFailed(res *RunResult, cgroupWritten, started bool) bool {
	if res.Aborted || res.TimedOut || res.Code != 1 {
		return false
	}
	if started {
		return false
	}
	if l.useScope && !cgroupWritten {
		return true
	}
	return setupFailureRe.Match(res.Stderr) && !chdirFaultRe.Match(res.Stderr)
}
