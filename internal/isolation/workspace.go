// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

package isolation

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/config"
)

const outputCap = 1 << 20

// Shell 是执行 shell 步骤用的解释器；Windows 上没有 sh（进程类测试在 Windows 上跳过）。
func Shell() string {
	if os.PathSeparator == '\\' {
		return ""
	}
	return "/bin/sh"
}

// WorkspaceBackend：一次性目录 + 清理。进程环境只带调用方给的变量（PATH 等基础变量由 BaseEnv 提供），
// 工位进程自己的变量一个都不往下传。
type WorkspaceBackend struct {
	workRoot     string
	realWorkRoot string // workRoot 解析符号链接之后的路径：任务目录的真实路径必须落在它之下
	basePath     string
	taskHome     string // 非空 = 任务子进程的 HOME / TMPDIR 用它；空 = 一次性目录里的 .home / tmp
	maxLevel     string // 这个平台上能如实登记的最高级别
	level        string // 当前登记的级别（显式指定只能往低报）
	// sealProgram / noSeal：作业步骤的系统调用过滤（见 seal.go）。sealProgram 空 = 这个后端不装过滤。
	sealProgram string
	noSeal      bool
	// mu / tasks：在跑的任务、它们的作业步骤的进程组和任务目录的真实路径，任务结束时清理残留进程用（见 reaper.go）
	mu    sync.Mutex
	tasks map[string]*taskTrace
}

// New 创建后端：cfg.Isolation=auto 取平台默认；显式指定高于平台上限 → 配置错误（不得虚报）。
func New(workRoot, basePath, isolation, platformLevel string) (*WorkspaceBackend, error) {
	// 工作目录换成绝对路径：任务目录（它下面的 task-<编号>）是作业步骤的当前目录，从它算出来的路径要交给作业步骤，
	// 相对的会解析到任务目录里面去。取不到当前目录时保持原样，由后面的步骤报错。
	if abs, err := filepath.Abs(workRoot); err == nil {
		workRoot = abs
	}
	b := &WorkspaceBackend{workRoot: workRoot, basePath: basePath, maxLevel: platformLevel, level: platformLevel}
	if isolation != "auto" {
		if Rank(isolation) > Rank(platformLevel) {
			return nil, fmt.Errorf("%w：本平台只能如实登记 %s，不能登记 %s——不得虚报", config.ErrConfig, platformLevel, isolation)
		}
		b.level = isolation
	}
	// 工作目录与任务目录只让本用户进出：任务目录里有作业的输出、步骤脚本（可能带着密钥明文）和结果文件
	if err := os.MkdirAll(workRoot, 0o700); err != nil {
		return nil, err
	}
	real, err := filepath.EvalSymlinks(workRoot)
	if err != nil {
		return nil, err
	}
	b.realWorkRoot = filepath.Clean(real)
	return b, nil
}

// underWorkRoot：real（解析过符号链接的路径）是不是工作目录的下级。
func (b *WorkspaceBackend) underWorkRoot(real string) bool {
	root := b.realWorkRoot
	if root == "" {
		// 不是经 New 建出来的后端：现算一次
		r, err := filepath.EvalSymlinks(b.workRoot)
		if err != nil {
			return false
		}
		root = filepath.Clean(r)
	}
	return underDir(filepath.Clean(real), root)
}

func (b *WorkspaceBackend) Kind() string  { return "workspace" }
func (b *WorkspaceBackend) Level() string { return b.level }
func (b *WorkspaceBackend) MaxLevel() string {
	return b.maxLevel
}
func (b *WorkspaceBackend) Caps() Caps { return Caps{} }
func (b *WorkspaceBackend) BaseEnv() []string {
	path := b.basePath
	if path == "" {
		path = config.DefaultBasePath
	}
	return []string{"PATH=" + path, "LANG=C.UTF-8", "LC_ALL=C.UTF-8", "TERM=dumb", "CI=1", "OHPCD_SANDBOX=workspace"}
}

// SetLevel 只能往低报。
func (b *WorkspaceBackend) SetLevel(level string) {
	if Rank(level) <= Rank(b.maxLevel) {
		b.level = level
	}
}

// SetTaskHome 指定任务子进程的 HOME 与 TMPDIR 所在的目录；空 = 任务目录里的 .home 与 tmp。
// 目录换成绝对路径，理由同工作目录：作业步骤的当前目录是任务目录。
func (b *WorkspaceBackend) SetTaskHome(dir string) {
	if dir != "" {
		if abs, err := filepath.Abs(dir); err == nil {
			dir = abs
		}
	}
	b.taskHome = dir
}

// 任务目录里 WorkspaceBackend 建立的两个目录：作业进程的主目录（HOME）与临时目录（TMPDIR）。
const (
	taskHomeName = ".home"
	taskTmpName  = "tmp"
)

// TaskOwnNames 返回上面两个目录的名字（小写）。作业的 HOME 与 TMPDIR 指向它们，所以清空任务目录的代码
// （执行器的 actions/checkout）要把它们留下；名字在这里定，免得两处各写一份。
func TaskOwnNames() []string { return []string{taskHomeName, taskTmpName} }

func (b *WorkspaceBackend) Prepare(taskID string) (*TaskDir, error) {
	if err := checkTaskID(taskID); err != nil {
		return nil, err
	}
	claimWorkRoot(b.workRoot)
	host := filepath.Join(b.workRoot, "task-"+taskID)
	dir := &TaskDir{TaskID: taskID, Host: host}
	for _, d := range []string{filepath.Join(host, taskHomeName), filepath.Join(host, taskTmpName), dir.AuxDir()} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	// 记下任务目录与辅助目录的真实路径，任务结束时按它找残留进程（见 reaper.go 的说明）
	var roots []string
	for _, r := range []string{host, dir.AuxDir()} {
		real, err := filepath.EvalSymlinks(r)
		if err != nil {
			return nil, err
		}
		if !b.underWorkRoot(real) {
			return nil, fmt.Errorf("任务目录不在工作目录之下：%s", real)
		}
		roots = append(roots, filepath.Clean(real))
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.tasks == nil {
		b.tasks = map[string]*taskTrace{}
	}
	t := b.tasks[taskID] // 同一个任务再次准备时留着已经记下的作业步骤的进程组
	if t == nil {
		t = &taskTrace{pgids: map[int]bool{}}
		b.tasks[taskID] = t
	}
	t.roots = roots
	return dir, nil
}

// resolveCwd：相对工作目录的 cwd → 主机路径；绝对路径 / 越界一律拒绝。
func (b *WorkspaceBackend) resolveCwd(dir *TaskDir, cwd string) (string, error) {
	if cwd == "" {
		return dir.Host, nil
	}
	if filepath.IsAbs(cwd) || strings.HasPrefix(cwd, "/") || strings.Contains(cwd, "\\") {
		return "", fmt.Errorf("cwd 必须是相对工作目录的路径：%q", cwd)
	}
	abs := filepath.Join(dir.Host, filepath.FromSlash(cwd))
	if abs != dir.Host && !strings.HasPrefix(abs, dir.Host+string(os.PathSeparator)) {
		return "", fmt.Errorf("cwd 越界：%q", cwd)
	}
	return abs, nil
}

func (b *WorkspaceBackend) Run(ctx context.Context, dir *TaskDir, spec RunSpec) (*RunResult, error) {
	if len(spec.Command) == 0 {
		return nil, errors.New("command 为空")
	}
	if ctx.Err() != nil {
		return &RunResult{Aborted: true, Code: -1}, nil
	}
	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = time.Hour
	}
	cwd, err := b.resolveCwd(dir, spec.Cwd)
	if err != nil {
		return nil, err
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	home, tmp := filepath.Join(dir.Host, taskHomeName), filepath.Join(dir.Host, taskTmpName)
	if b.taskHome != "" {
		home, tmp = b.taskHome, filepath.Join(b.taskHome, "tmp")
		_ = os.MkdirAll(tmp, 0o755)
	}
	env := append(append([]string(nil), spec.Env...), "HOME="+home, "TMPDIR="+tmp)

	// 每次启动都重新准备输出收集器（装不上过滤而照原方式重来时，第一次尝试留下的输出不要了）
	attempt := func(sealed bool) (*exec.Cmd, *os.File, *os.File, *tailWriter, *tailWriter, error) {
		cmdStdout, cmdStderr, stdout, stderr := outputWriters(spec)
		cmd, statusR, statusW, err := b.command(cctx, spec, cwd, env, cmdStdout, cmdStderr, sealed)
		return cmd, statusR, statusW, stdout, stderr, err
	}
	// sealed = 这一次经 seal 子命令启动（要装过滤、也装得了）。unsealed 非空 = 这一步不带系统调用过滤运行，以及原因：
	// 开关关闭、本平台不支持（见 seal.go 的 unsealedReason），或者下面装不上。unsealed 一开始就是非空时直接照原方式启动。
	sealed := b.sealsSteps(spec)
	unsealed := b.unsealedReason(spec)
	cmd, statusR, statusW, stdout, stderr, err := attempt(sealed)
	if err != nil {
		return nil, err
	}
	start := time.Now()
	restart := false // 装不上：结束这个子进程，照原方式重新启动这一步
	if err := startCmd(cmd); err != nil {
		if statusR == nil {
			// 连进程都没起来（解释器不存在等）：交给调用方按基础设施错误处理
			return nil, fmt.Errorf("进程启动失败：%w", err)
		}
		_ = statusR.Close()
		_ = statusW.Close()
		unsealed, restart = "无法启动 seal 子命令："+err.Error(), true
	} else {
		_ = statusW.Close() // 写入端交给了子进程，自己这份关掉：子进程退出后读端才能看到 EOF
		if statusR != nil {
			reason, ok := waitSealed(statusR, cmd.Process)
			_ = statusR.Close()
			if !ok {
				// 装不上（写来「失败」、管道提前关闭、或等太久）：结束它，照原方式重新启动这一步
				stopStarted(cmd)
				unsealed, restart = reason, true
			}
		}
	}
	if restart {
		if cmd, _, _, stdout, stderr, err = attempt(false); err != nil {
			return nil, err
		}
		start = time.Now()
		if err := startCmd(cmd); err != nil {
			return nil, fmt.Errorf("进程启动失败：%w", err)
		}
	}
	// 这一步的进程组（组号 = 进程号）：任务结束时按它辨认这个任务留下的孤儿
	childStarted(cmd.Process.Pid)
	defer childFinished(cmd.Process.Pid)
	defer afterWait(cmd)
	b.noteStep(dir.TaskID, cmd.Process.Pid)
	res, err := waitStarted(ctx, cctx, cmd, stdout, stderr, start)
	if res != nil && unsealed != "" {
		res.Unsealed, res.UnsealedReason = true, unsealed
	}
	return res, err
}

// command 组装这一次的子进程。sealed=true 时命令行改成 `ohpcd-runner seal --status-fd 3 -- <命令…>`：
// 状态管道的写入端作为子进程的 3 号描述符传进去（ExtraFiles 的第一个），statusR 是 Runner 这边留着读握手的读端。
func (b *WorkspaceBackend) command(cctx context.Context, spec RunSpec, cwd string, env []string, out, errW io.Writer, sealed bool) (
	cmd *exec.Cmd, statusR, statusW *os.File, err error) {
	cmd = exec.CommandContext(cctx, spec.Command[0], spec.Command[1:]...)
	cmd.Dir = cwd
	// HOME / TMPDIR 放在最后：重复键以最后一个为准，作业自己的 env 不能把它们改到别处——
	// 工具链（pip / npm / conan）要有可写的家目录和临时目录，缺省都落进一次性目录，碰不到工位自己的 $HOME
	cmd.Env = env
	if spec.Stdin != nil {
		cmd.Stdin = bytes.NewReader(spec.Stdin)
	}
	cmd.Stdout, cmd.Stderr = out, errW
	setProcessGroup(cmd)
	// 超时 / 中止：杀整个进程组（沙箱里的孙子进程不因父进程先死而残留）；
	// WaitDelay 保证即便有孙子进程还攥着管道，Wait 也会在 3 秒内返回。
	cmd.Cancel = func() error { return killGroup(cmd.Process) }
	cmd.WaitDelay = 3 * time.Second
	if !sealed || cmd.Err != nil {
		// cmd.Err 非空：命令按 Runner 的 PATH 找不到，照原样交回去，让启动时的报错与不过滤时一样
		return cmd, nil, nil, nil
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, nil, nil, err
	}
	// 目标命令用 Runner 的 PATH 解析好的绝对路径（同不过滤时的启动）：不留给目标进程按它自己的 PATH 再找一遍
	argv := append([]string{b.sealProgram, "seal", "--status-fd", "3", "--", cmd.Path}, cmd.Args[1:]...)
	sealedCmd := exec.CommandContext(cctx, argv[0], argv[1:]...)
	sealedCmd.Dir, sealedCmd.Env, sealedCmd.Stdin = cwd, env, cmd.Stdin
	sealedCmd.Stdout, sealedCmd.Stderr = out, errW
	setProcessGroup(sealedCmd)
	sealedCmd.Cancel = func() error { return killGroup(sealedCmd.Process) }
	sealedCmd.WaitDelay = 3 * time.Second
	sealedCmd.ExtraFiles = []*os.File{w}
	return sealedCmd, r, w, nil
}

// startCmd 启动子进程；启动成功之后交给平台做后续处理（Windows 上把它装进作业对象，见 proc_windows.go）。
func startCmd(cmd *exec.Cmd) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	afterStart(cmd)
	return nil
}

// stopStarted 结束一个已经启动的子进程并收尸（杀整个进程组）。
func stopStarted(cmd *exec.Cmd) {
	defer afterWait(cmd)
	_ = killGroup(cmd.Process)
	_ = cmd.Wait()
}

// runCmd 启动子进程、等它结束并整理结果。ctx 是上层上下文（取消 = 中止），cctx 是带超时的那一层。
// bwrap 后端用它启动命令：那边启动时不需要与子进程握手。
func runCmd(ctx, cctx context.Context, cmd *exec.Cmd, stdout, stderr *tailWriter, start time.Time) (*RunResult, error) {
	return finishCmd(ctx, cctx, cmd, cmd.Run(), stdout, stderr, start)
}

// waitStarted 等一个已经启动的子进程结束并整理结果。工作目录后端的 Run 自己启动子进程
// （经 seal 启动时要先读到握手的结论，才知道这一步是不是带着过滤在跑），所以这里不再启动。
func waitStarted(ctx, cctx context.Context, cmd *exec.Cmd, stdout, stderr *tailWriter, start time.Time) (*RunResult, error) {
	return finishCmd(ctx, cctx, cmd, cmd.Wait(), stdout, stderr, start)
}

// finishCmd 把启动、等待子进程的结果整理成 RunResult。ctx 是上层上下文（取消 = 中止），cctx 是带超时的那一层。
func finishCmd(ctx, cctx context.Context, cmd *exec.Cmd, err error, stdout, stderr *tailWriter, start time.Time) (*RunResult, error) {
	res := &RunResult{Code: -1, Duration: time.Since(start), Stdout: stdout.bytes(), Stderr: stderr.bytes()}
	if ctx.Err() != nil {
		res.Aborted = true
		return res, nil
	}
	if cctx.Err() == context.DeadlineExceeded {
		res.TimedOut = true
		return res, nil
	}
	// 进程已经退出，只是有孙子进程攥着管道到 WaitDelay 才被关掉：退出码以 ProcessState 为准
	if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil {
		err = &exec.ExitError{ProcessState: cmd.ProcessState}
	}
	if err == nil {
		res.Code = 0
		return res, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		res.Code = ee.ExitCode() // 被信号杀死时为 -1
		res.Signal = exitSignal(ee)
		return res, nil
	}
	// 连进程都没起来（解释器不存在等）：交给调用方按基础设施错误处理
	return nil, fmt.Errorf("进程启动失败：%w", err)
}

func (b *WorkspaceBackend) Cleanup(dir *TaskDir) bool {
	cleaned, _ := b.CleanupWithProblem(dir)
	return cleaned
}

// CleanupWithProblem 同 Cleanup，另外给出没清干净的原因（哪些路径还在、删除时的错误，见 cleanup.go）。
// 可以重复调用：残留进程只在第一次调用时处理一遍，之后只删目录。
func (b *WorkspaceBackend) CleanupWithProblem(dir *TaskDir) (bool, string) {
	if !ValidTaskID(dir.TaskID) {
		// 说明里不带路径：路径里有任务号原文，写法不对的任务号不回显（见 ValidTaskID）
		return false, "任务号不合规，没有清理任务目录"
	}
	// 先结束这个任务留下的残留进程（后台进程、孤儿），再删目录（见 reaper.go）
	b.stopStray(dir)
	return removeTaskDirs(dir.Host, dir.AuxDir())
}

func (b *WorkspaceBackend) Evidence(dir *TaskDir) map[string]string { return map[string]string{} }

// SelfCheck：按任务的真实形状跑一次探针。工作目录后端三件硬条件一件都不成立，如实报。
func (b *WorkspaceBackend) SelfCheck(ctx context.Context) (Caps, map[string]string, error) {
	shell := Shell()
	if shell == "" {
		return Caps{}, map[string]string{"error": "no /bin/sh"}, errors.New("没有 /bin/sh：无法执行任务")
	}
	dir, err := b.Prepare("selfcheck-" + fmt.Sprint(time.Now().UnixNano()))
	if err != nil {
		return Caps{}, nil, err
	}
	defer b.Cleanup(dir)
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	r, err := b.Run(cctx, dir, RunSpec{Command: []string{shell, "-c", "exit 0"}, Env: b.BaseEnv(), Timeout: 10 * time.Second})
	if err != nil || r.Code != 0 {
		detail := map[string]string{"error": "self check failed"}
		if err != nil {
			detail["error"] = err.Error()
		}
		return Caps{}, detail, fmt.Errorf("自评探针失败：%v", err)
	}
	return Caps{}, map[string]string{"shell": shell, "exit": "0"}, nil
}

/* ───────── 输出 ───────── */

// outputWriters 给子进程的 stdout / stderr 接收集器，两个后端共用。各自的 tailWriter 照旧收尾巴（RunResult 带回的
// 还是它）；RunSpec.Output 给了就每路再多接一个写入器，按到达顺序交给它。没给时两个收集器就是 tailWriter 本身，
// 只收尾巴，不另交一份。
func outputWriters(spec RunSpec) (cmdStdout, cmdStderr io.Writer, stdout, stderr *tailWriter) {
	stdout, stderr = &tailWriter{max: outputCap}, &tailWriter{max: outputCap}
	if noOutput(spec.Output) {
		return stdout, stderr, stdout, stderr
	}
	return io.MultiWriter(stdout, streamWriter{sink: spec.Output, stream: StreamOut}),
		io.MultiWriter(stderr, streamWriter{sink: spec.Output, stream: StreamErr}), stdout, stderr
}

// noOutput：没有合并输出入口。除了接口本身为 nil，装着 nil 指针的接口也算——那种接口不等于 nil，
// 照常接上去的话输出会送到一个空指针上，在抄输出的协程里崩掉。
func noOutput(sink OutputSink) bool {
	if sink == nil {
		return true
	}
	v := reflect.ValueOf(sink)
	return v.Kind() == reflect.Pointer && v.IsNil()
}

// streamWriter 是 OutputSink 在某一路上的 io.Writer 形态：永远报写成功——收不下是收的事，不关子进程。
type streamWriter struct {
	sink   OutputSink
	stream string
}

func (w streamWriter) Write(p []byte) (int, error) {
	w.sink.WriteOutput(w.stream, p)
	return len(p), nil
}

// tailWriter 只保留末尾 max 字节（步骤输出只取尾部）。
type tailWriter struct {
	buf []byte
	max int
}

func (t *tailWriter) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	// 攒到两倍上限才一次性截掉头部：输出洪水时别每写一次就拷一遍
	if len(t.buf) > 2*t.max {
		t.buf = append([]byte(nil), t.buf[len(t.buf)-t.max:]...)
	}
	return len(p), nil
}

func (t *tailWriter) bytes() []byte {
	if len(t.buf) > t.max {
		return bytes.Clone(t.buf[len(t.buf)-t.max:])
	}
	return bytes.Clone(t.buf)
}

var _ Backend = (*WorkspaceBackend)(nil)
