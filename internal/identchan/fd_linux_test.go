// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package identchan

// 在 Linux 上验证身份通道与描述符有关的几件事（只能在 Linux 上跑）：
//
//	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go test -c -o identchan.test ./internal/identchan
//	TMPDIR=<可写的目录> ./identchan.test -test.run 'TestFromFD|TestChild' -test.v
//
// 测试二进制自己充当三个角色（由环境变量 OHPCD_IDCHAN_TEST_ROLE 指定，只在这个测试二进制的 TestMain 里认，
// 产品的代码不读它）：
//
//	runner     相当于「带着 3 号描述符启动的 Runner」：经 FromFD 把它包成身份存储、用一次，再启动子进程
//	child      相当于「Runner 启动的子进程」（作业步骤）：看自己手里的 3 号描述符是不是那条通道
//	fd-check   带着「不是套接字的 3 号描述符」启动：FromFD 应当拒绝
//
// 3 号描述符由父进程经 exec.Cmd.ExtraFiles 交进来——子进程一启动它就在 3 号上，与工位应用启动 Runner 时一样。

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	roleEnv  = "OHPCD_IDCHAN_TEST_ROLE"
	inodeEnv = "OHPCD_IDCHAN_TEST_CHANNEL_INODE"
	leakEnv  = "OHPCD_IDCHAN_TEST_LEAK"
)

func TestMain(m *testing.M) {
	if role := os.Getenv(roleEnv); role != "" {
		os.Exit(helper(role))
	}
	os.Exit(m.Run())
}

func helper(role string) int {
	switch role {
	case "runner":
		return runnerHelper()
	case "child":
		return childHelper()
	case "fd-check":
		if _, err := FromFD(3); err != nil {
			fmt.Printf("fromfd_error=%v\n", err)
			return 0
		}
		fmt.Println("fromfd_error=<没有报错>")
		return 1
	}
	return 99
}

// fileAt 把一个描述符包成 *os.File，并取消它的回收动作（回收会把描述符关掉；这里由调用方决定什么时候关）。
func fileAt(fd uintptr, name string) *os.File {
	f := os.NewFile(fd, name)
	runtime.SetFinalizer(f, nil)
	return f
}

// runnerHelper：3 号描述符是身份通道。经 FromFD 包成存储、请求一次，然后启动两个子进程——
// 一个照常启动（Runner 启动的作业步骤都是这样），另一个故意把通道交过去（对照：证明子进程那一侧认得出来）。
func runnerHelper() int {
	store, err := FromFD(3)
	if err != nil {
		fmt.Printf("fromfd_error=%v\n", err)
		return 2
	}
	if _, err := store.Load(); err != nil {
		fmt.Printf("load_error=%v\n", err)
		return 3
	}
	fmt.Println("load=ok")
	var st syscall.Stat_t
	if err := syscall.Fstat(3, &st); err != nil {
		fmt.Printf("fstat_error=%v\n", err)
		return 4
	}
	self, err := os.Executable()
	if err != nil {
		fmt.Printf("self_error=%v\n", err)
		return 5
	}
	channel := fileAt(3, "channel")
	for _, c := range []struct {
		name   string
		leaked bool
	}{{name: "child"}, {name: "leaked", leaked: true}} {
		cmd := exec.Command(self)
		cmd.Env = append(os.Environ(), roleEnv+"=child",
			inodeEnv+"="+strconv.FormatUint(st.Ino, 10), leakEnv+"="+strconv.FormatBool(c.leaked))
		if c.leaked {
			cmd.ExtraFiles = []*os.File{channel} // 把通道原样交给子进程：下面的检查应当认出它来
		}
		out, err := cmd.CombinedOutput()
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			if line != "" {
				fmt.Printf("%s_%s\n", c.name, line)
			}
		}
		if err != nil {
			fmt.Printf("%s_exit_error=%v\n", c.name, err)
		}
	}
	return 0
}

// childHelper：「Runner 启动的子进程」里看到的情况，一行一个「键=值」。
//
//	fd3     3 号描述符是什么：closed（不存在）/ other（开着，但不是通道）/ channel
//	fd3link 3 号描述符是 other 时它指向哪里（/proc/self/fd/3 的链接目标）
//	read3   对 3 号描述符读一次：eof、eagain（非阻塞的套接字上暂时没有数据）、error（别的错误，立刻返回）或 data；
//	        等了 1 秒还没返回是 blocked
//	any     自己的任何描述符里有没有那条通道（按套接字的节点号比对）
//	procfd  经 /proc/<父进程的进程号>/fd/3 重新打开父进程的 3 号描述符：opened 或 error:<原因>
func childHelper() int {
	kv := func(k, v string) { fmt.Printf("%s=%s\n", k, v) }
	want, _ := strconv.ParseUint(os.Getenv(inodeEnv), 10, 64)
	if os.Getenv(leakEnv) == "true" {
		kv("leaked", "true")
	}
	var st syscall.Stat_t
	fd3 := "closed"
	if err := syscall.Fstat(3, &st); err == nil {
		fd3 = "other"
		if st.Mode&syscall.S_IFMT == syscall.S_IFSOCK && st.Ino == want {
			fd3 = "channel"
		}
	} else if err != syscall.EBADF {
		fd3 = "error:" + err.Error()
	}
	kv("fd3", fd3)
	if fd3 == "other" {
		if link, err := os.Readlink("/proc/self/fd/3"); err == nil {
			kv("fd3link", link)
		}
	}

	done := make(chan string, 1)
	go func() {
		var one [1]byte
		n, err := syscall.Read(3, one[:])
		switch {
		case err == syscall.EAGAIN:
			// 非阻塞的套接字上暂时没有数据：net.FileConn 把这条连接设成了非阻塞，这个标志由指向同一个套接字的各个描述符共用
			done <- "eagain"
		case err != nil:
			done <- "error:" + err.Error()
		case n == 0:
			done <- "eof"
		default:
			done <- "data"
		}
	}()
	select {
	case got := <-done:
		kv("read3", got)
	case <-time.After(time.Second):
		kv("read3", "blocked")
	}

	any := "no"
	for fd := 0; fd < 1024 && any == "no"; fd++ {
		var s syscall.Stat_t
		if syscall.Fstat(fd, &s) == nil && s.Mode&syscall.S_IFMT == syscall.S_IFSOCK && s.Ino == want {
			any = "yes"
		}
	}
	kv("any", any)

	if f, err := os.Open("/proc/" + strconv.Itoa(os.Getppid()) + "/fd/3"); err != nil {
		kv("procfd", "error:"+err.Error())
	} else {
		_ = f.Close()
		kv("procfd", "opened")
	}
	return 0
}

// serveApp 在 a 这一端应答身份通道的请求（只回「没有身份」），答满 count 个请求就返回；对端提前关闭时带着错误返回。
// 返回答过的请求个数。
//
// 这里不等「对端关闭」：通道的这一端在测试进程里还有一份（交给辅助进程的那一份之外），对端进程退出了，
// 这边也读不到文件结束。工位应用要在 Runner 退出后看到文件结束，就得在启动 Runner 之后关掉自己手里那一端。
func serveApp(a *os.File, count int) (int, error) {
	br := bufio.NewReader(a)
	n := 0
	for n < count {
		line, err := br.ReadString('\n')
		if err != nil {
			return n, err
		}
		var req struct {
			ID int `json:"id"`
		}
		if json.Unmarshal([]byte(line), &req) != nil {
			return n, fmt.Errorf("请求不是合法 JSON：%s", line)
		}
		n++
		if _, err := a.WriteString(fmt.Sprintf("{\"id\":%d,\"ok\":true,\"identity\":null}\n", req.ID)); err != nil {
			return n, err
		}
	}
	return n, nil
}

// handOver 用 self 启动一个子进程，把 f 作为它的 3 号描述符交进去，环境变量加上 extra。返回它的输出与退出码。
func handOver(t *testing.T, self string, f *os.File, extra ...string) (string, int) {
	t.Helper()
	cmd := exec.Command(self)
	cmd.Env = append(os.Environ(), extra...)
	cmd.ExtraFiles = []*os.File{f}
	out, err := cmd.CombinedOutput()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("启动辅助进程：%v", err)
	}
	return string(out), code
}

// Runner 启动的子进程拿不到身份通道：子进程里 3 号描述符不是那条通道，读它立刻返回，自己所有的描述符里也没有它；
// 经 /proc/<Runner 进程号>/fd/3 也打不开。对照组（故意把通道交给子进程）证明这些检查认得出通道。
func TestChildStartedByRunnerDoesNotInheritChannel(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(fds[0])
	appEnd := fileAt(uintptr(fds[1]), "app")
	defer appEnd.Close()

	served := make(chan int, 1)
	go func() { n, _ := serveApp(appEnd, 1); served <- n }()

	out, code := handOver(t, self, fileAt(uintptr(fds[0]), "channel"), roleEnv+"=runner")
	got := map[string]string{}
	for _, l := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(l), "="); ok {
			got[k] = v
		}
	}
	if code != 0 {
		t.Fatalf("辅助进程应以 0 退出，实际 %d；输出：\n%s", code, out)
	}
	if got["load"] != "ok" {
		t.Fatalf("Runner 这一侧应能经 3 号描述符上的通道请求一次，实际 %+v", got)
	}
	if n := <-served; n != 1 {
		t.Errorf("工位应用这一侧应收到 1 个请求，实际 %d", n)
	}

	// 照常启动的子进程：它的任何描述符都不是那条通道（按套接字的节点号比对）
	if got["child_fd3"] == "channel" || got["child_any"] == "yes" {
		t.Errorf("Runner 启动的子进程不该拿到身份通道，实际 fd3=%q any=%q", got["child_fd3"], got["child_any"])
	}
	// 它的 3 号描述符要么根本没有（子进程启动时只带着 0、1、2），要么是它自己的运行时后来打开的别的东西。
	// 没有的时候读它应立刻得到错误；有的时候读它得到什么都与通道无关，不拿来判断
	if got["child_fd3"] == "closed" && !strings.HasPrefix(got["child_read3"], "error:") {
		t.Errorf("子进程里 3 号描述符没有打开，读它应立刻返回错误，实际 %q", got["child_read3"])
	}
	t.Logf("子进程里的 3 号描述符：%s（%s）；读一次：%s；经 /proc 打开父进程的 3 号描述符：%s",
		got["child_fd3"], got["child_fd3link"], got["child_read3"], got["child_procfd"])
	if !strings.HasPrefix(got["child_procfd"], "error:") {
		t.Errorf("子进程经 /proc/<Runner 进程号>/fd/3 不应能打开身份通道，实际 %q", got["child_procfd"])
	}
	if got["child_exit_error"] != "" {
		t.Errorf("子进程应正常退出：%s", got["child_exit_error"])
	}

	// 对照：故意把通道交给子进程时，同样的检查认得出它。读它不会得到文件结束或数据：套接字是阻塞的就一直等着
	// （read3=blocked），被设成非阻塞的就立刻返回「暂时没有数据」（read3=eagain）
	if got["leaked_fd3"] != "channel" || got["leaked_any"] != "yes" ||
		(got["leaked_read3"] != "blocked" && got["leaked_read3"] != "eagain") {
		t.Errorf("对照组里子进程应认出通道（fd3=channel、any=yes、read3=blocked 或 eagain），实际 fd3=%q any=%q read3=%q",
			got["leaked_fd3"], got["leaked_any"], got["leaked_read3"])
	}
}

// 3 号描述符不是一对套接字的一端（管道、普通文件、数据报套接字）：FromFD 拒绝，原因里说明要求，
// 并说清楚拿到的是什么；不带系统调用的原始报错。
func TestFromFDRejectsNonSockets(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		make func(t *testing.T) *os.File
		want string
		what string // 原因里对「拿到的是什么」的说法；数据报套接字那一类走另一句报错，没有这一项
	}{
		{"管道", func(t *testing.T) *os.File {
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = w.Close() })
			return r
		}, "不是套接字", "它是管道"},
		{"普通文件", func(t *testing.T) *os.File {
			f, err := os.CreateTemp("", "ohpcd-identchan-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = f.Close(); _ = os.Remove(f.Name()) })
			return f
		}, "不是套接字", "它是普通文件"},
		{"数据报套接字", func(t *testing.T) *os.File {
			fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_DGRAM|syscall.SOCK_CLOEXEC, 0)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = syscall.Close(fds[1]) })
			return fileAt(uintptr(fds[0]), "dgram")
		}, "不是一对字节流套接字", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := c.make(t)
			defer f.Close()
			out, code := handOver(t, self, f, roleEnv+"=fd-check")
			if code != 0 || !strings.Contains(out, "fromfd_error=") {
				t.Fatalf("带着%s启动时应被拒绝，实际退出码 %d；输出：\n%s", c.name, code, out)
			}
			for _, want := range []string{"身份通道必须是一对套接字", c.want, c.what} {
				if want != "" && !strings.Contains(out, want) {
					t.Errorf("原因里应说明「%s」，实际 %q", want, strings.TrimSpace(out))
				}
			}
			// 不带系统调用的原始报错
			for _, raw := range []string{"getsockopt", "socket operation on non-socket", "file+net"} {
				if strings.Contains(out, raw) {
					t.Errorf("拒绝的原因里不该带系统调用的原始报错「%s」：%q", raw, strings.TrimSpace(out))
				}
			}
			// 原因里说的是「哪一种不对」，不回显别的东西
			if strings.Contains(out, "worker") || strings.Contains(out, "token") {
				t.Errorf("拒绝的原因里不该有别的内容：%q", out)
			}
		})
	}
}

// fcntl 是 fcntl(2) 的直接调用（Go 的 syscall 包没有把它导出来）。
func fcntl(fd, cmd, arg uintptr) (uintptr, error) {
	n, _, errno := syscall.Syscall(syscall.SYS_FCNTL, fd, cmd, arg)
	if errno != 0 {
		return 0, errno
	}
	return n, nil
}

// FromFD 给拿到的描述符设上 close-on-exec：即使交进来的描述符原本没有这个标志，Runner 启动的子进程也不会继承它。
// 测试进程里 3 号描述符可能正被 Go 运行时用着（网络轮询器初始化时建的），所以这里把通道放到一个空着的高编号上。
func TestFromFDSetsCloseOnExecOnGivenDescriptor(t *testing.T) {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(fds[1])
	high, err := fcntl(uintptr(fds[0]), syscall.F_DUPFD, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(int(high))
	// 复制出来的描述符不带 close-on-exec（F_DUPFD 不复制这个标志）——正如从启动参数得到的描述符不一定带
	if flags, _ := fcntl(high, syscall.F_GETFD, 0); flags&syscall.FD_CLOEXEC != 0 {
		t.Fatalf("准备阶段：这个描述符应当不带 close-on-exec，实际标志 %d", flags)
	}

	served := make(chan int, 1)
	appEnd := fileAt(uintptr(fds[1]), "app")
	go func() { n, _ := serveApp(appEnd, 1); served <- n }()
	t.Cleanup(func() { _ = appEnd.Close() })

	store, err := FromFD(int(high))
	if err != nil {
		t.Fatalf("FromFD：%v", err)
	}
	flags, err := fcntl(high, syscall.F_GETFD, 0)
	if err != nil || flags&syscall.FD_CLOEXEC == 0 {
		t.Errorf("FromFD 之后这个描述符应带 close-on-exec，实际标志 %d（%v）", flags, err)
	}
	// 设过标志之后通道照常可用
	if _, err := store.Load(); err != nil {
		t.Fatalf("经通道请求一次：%v", err)
	}
	if n := <-served; n != 1 {
		t.Errorf("工位应用这一侧应收到 1 个请求，实际 %d", n)
	}
}
