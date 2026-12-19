// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

package isolation

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// withFailingRemove 让删除 path 时失败——制造「删了却仍然在」（目录被别的程序占着之类本机不靠特权造不出来的情形），
// 直到测试放开；别的路径照常删。返回到目前为止失败的次数与放开它的函数。
func withFailingRemove(t *testing.T, path string) (tries func() int, release func()) {
	t.Helper()
	var (
		mu   sync.Mutex
		n    int
		held = true
	)
	orig := removeTree
	removeTree = func(p string) error {
		mu.Lock()
		defer mu.Unlock()
		if p == path && held {
			n++
			return errors.New("测试：目录被占着")
		}
		return orig(p)
	}
	t.Cleanup(func() { removeTree = orig })
	return func() int {
			mu.Lock()
			defer mu.Unlock()
			return n
		}, func() {
			mu.Lock()
			defer mu.Unlock()
			held = false
		}
}

// holdDirectory 让目录 dir 暂时删不掉（制造「清理失败」），返回放开它的函数：Windows 上握着目录的句柄（同一个用户删不掉
// 被打开的目录）。别的平台做不到时返回 false，调用方跳过——类 Unix 上同一个用户没有不靠特权就能造出删不掉的目录的办法，
// 把目录权限去掉这个办法行不通：删不掉时权限会被补回来（TestCleanRemovesDirectoryWithoutOwnerAccess）。
func holdDirectory(t *testing.T, dir string) (release func(), ok bool) {
	t.Helper()
	if runtime.GOOS != "windows" {
		return func() {}, false
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "keep"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return func() { _ = f.Close() }, true
}

// makeDir 建一个目录并在里面放一个文件。
func makeDir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "x"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// presentPath 说明路径上有没有东西（不跟随符号链接）。
func presentPath(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// 删不掉时 Clean 给出原因（哪个路径还在、系统报了什么错）；放开之后再清就干净了。重复调用 Clean 是安全的。
func TestCleanReportsWhatIsLeft(t *testing.T) {
	root := filepath.Join(t.TempDir(), "work")
	b, err := New(root, "", "auto", Workspace)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := b.Prepare("stuck1")
	if err != nil {
		t.Fatal(err)
	}
	tries, release := withFailingRemove(t, dir.Host)

	out := Clean(b, dir)
	if out.Cleaned {
		t.Fatalf("任务目录删不掉时不应报清干净了：%+v", out)
	}
	if !strings.Contains(out.Problem, dir.Host) || !strings.Contains(out.Problem, "测试：目录被占着") {
		t.Errorf("原因里应有还在的路径 %s 与系统的错误文字：%q", dir.Host, out.Problem)
	}
	if tries() != 1 {
		t.Errorf("清一次应只删一次，实际 %d 次", tries())
	}
	if b.Cleanup(dir) {
		t.Error("后端自己的 Cleanup 同样应报没清干净")
	}
	release()
	if out := Clean(b, dir); !out.Cleaned || out.Problem != "" {
		t.Errorf("放开之后应清干净，且不带原因：%+v", out)
	}
	if presentPath(dir.Host) || presentPath(dir.AuxDir()) {
		t.Error("清干净之后任务目录与辅助目录都不该还在")
	}
}

// Windows 上握着目录的句柄：这种删不掉补权限也解决不了，Clean 如实给出原因；放开之后清得掉。
func TestCleanReportsOpenDirectoryOnWindows(t *testing.T) {
	root := filepath.Join(t.TempDir(), "work")
	b, err := New(root, "", "auto", Workspace)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := b.Prepare("held1")
	if err != nil {
		t.Fatal(err)
	}
	release, ok := holdDirectory(t, filepath.Join(dir.Host, "inner"))
	if !ok {
		t.Skip("本平台造不出这种删不掉的目录")
	}
	t.Cleanup(release) // 断言失败时也要放开，临时目录才清得掉

	if out := Clean(b, dir); out.Cleaned || !strings.Contains(out.Problem, dir.Host) {
		t.Errorf("目录被占着时应报没清干净，原因里带还在的路径：%+v", out)
	}
	release()
	if out := Clean(b, dir); !out.Cleaned || out.Problem != "" {
		t.Errorf("放开之后应清干净，且不带原因：%+v", out)
	}
}

// 作业把任务目录里的目录改成属主自己也读不了的样子（权限 000）：删了之后它还在，Clean 先把权限补回来再删，结果照常是清干净。
// 以 root 运行时权限挡不住 root，验证不了。
func TestCleanRemovesDirectoryWithoutOwnerAccess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 上没有这组权限位")
	}
	if os.Geteuid() == 0 {
		t.Skip("以 root 运行时权限挡不住 root，验证不了")
	}
	root := filepath.Join(t.TempDir(), "work")
	b, err := New(root, "", "auto", Workspace)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := b.Prepare("locked1")
	if err != nil {
		t.Fatal(err)
	}
	deep := filepath.Join(dir.Host, "a", "b")
	makeDir(t, deep)
	makeDir(t, filepath.Join(dir.Host, "a"))
	for _, d := range []string{deep, filepath.Join(dir.Host, "a")} {
		if err := os.Chmod(d, 0); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { // 断言失败时也要把权限放回来，临时目录才清得掉
		_ = os.Chmod(filepath.Join(dir.Host, "a"), 0o755)
		_ = os.Chmod(deep, 0o755)
	})
	if err := os.RemoveAll(dir.Host); err == nil {
		t.Fatal("权限去掉之后 os.RemoveAll 本应失败，测试的前提不成立")
	}

	out := Clean(b, dir)
	if !out.Cleaned || out.Problem != "" {
		t.Errorf("补上属主权限之后应清干净，且不带原因：%+v", out)
	}
	if presentPath(dir.Host) || presentPath(dir.AuxDir()) {
		t.Error("清干净之后任务目录与辅助目录都不该还在")
	}
}

// Windows 上作业可以把任务目录里的目录改成不让自己读：删了之后它还在，Clean 先把权限恢复成从上级继承来的再删。
func TestCleanRestoresACLsOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("只在 Windows 上有这组权限")
	}
	// 交给 icacls 的当前登录名用 whoami 取：输出形如「机器\用户」或只有用户名，icacls 两种写法都认。
	nameOut, err := exec.Command("whoami").Output()
	login := strings.TrimSpace(string(nameOut))
	if err != nil || login == "" {
		t.Skipf("取不到当前登录名（%v），本机验证不了", err)
	}
	root := filepath.Join(t.TempDir(), "work")
	b, err := New(root, "", "auto", Workspace)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := b.Prepare("acl1")
	if err != nil {
		t.Fatal(err)
	}
	inner := filepath.Join(dir.Host, "inner")
	makeDir(t, inner)
	t.Cleanup(func() { _ = exec.Command("icacls", root, "/reset", "/T", "/C", "/Q").Run() })
	if out, err := exec.Command("icacls", inner, "/deny", login+":(OI)(CI)(F)").CombinedOutput(); err != nil {
		t.Skipf("改不了目录的权限（%v），本机验证不了：%s", err, out)
	}
	if err := os.RemoveAll(dir.Host); err == nil {
		t.Skip("这台机器上权限挡不住删除，验证不了")
	}

	if out := Clean(b, dir); !out.Cleaned || out.Problem != "" {
		t.Errorf("恢复权限之后应清干净，且不带原因：%+v", out)
	}
	if presentPath(dir.Host) || presentPath(dir.AuxDir()) {
		t.Error("清干净之后任务目录与辅助目录都不该还在")
	}
}

// 只实现 Backend 的后端只回答「没清干净」：Clean 自己核对路径，把还在的路径写成原因；已经不在的路径不写进去。
func TestCleanNamesTheLeftoverOfPlainBackend(t *testing.T) {
	host := filepath.Join(t.TempDir(), "task-plain")
	if err := os.MkdirAll(host, 0o755); err != nil {
		t.Fatal(err)
	}
	b := &refusingBackend{}
	dir := &TaskDir{TaskID: "plain", Host: host}
	out := Clean(b, dir)
	if out.Cleaned || !strings.Contains(out.Problem, host) || !strings.Contains(out.Problem, "仍然存在") {
		t.Errorf("应报没清干净，原因里带还在的路径 %s 与说明：%+v", host, out)
	}
	if strings.Contains(out.Problem, dir.AuxDir()) {
		t.Errorf("辅助目录已经不在了，不该写进原因：%q", out.Problem)
	}
}

// refusingBackend 是一个只回答「没清干净」的假后端（不起进程、不删目录，只有 Cleanup 用得上）。
// 它不嵌入别的后端：嵌入了工作目录后端的话，会连带带上那个给出原因的 CleanupWithProblem。
type refusingBackend struct{}

func (b *refusingBackend) Kind() string       { return "refusing" }
func (b *refusingBackend) Level() string      { return Degraded }
func (b *refusingBackend) MaxLevel() string   { return Degraded }
func (b *refusingBackend) SetLevel(string)    {}
func (b *refusingBackend) SetTaskHome(string) {}
func (b *refusingBackend) Caps() Caps         { return Caps{} }
func (b *refusingBackend) BaseEnv() []string  { return nil }
func (b *refusingBackend) Prepare(string) (*TaskDir, error) {
	return nil, errors.New("测试后端不建目录")
}
func (b *refusingBackend) Run(context.Context, *TaskDir, RunSpec) (*RunResult, error) {
	return nil, errors.New("测试后端不运行命令")
}
func (b *refusingBackend) Cleanup(*TaskDir) bool               { return false }
func (b *refusingBackend) Evidence(*TaskDir) map[string]string { return nil }
func (b *refusingBackend) SelfCheck(context.Context) (Caps, map[string]string, error) {
	return Caps{}, nil, errors.New("测试后端不自评")
}

var _ Backend = (*refusingBackend)(nil)

// SetAside 把一项改名挪到一边：新名字以 leftover- 开头、与原来在同一个目录里，内容不动；已经挪过的原样返回；
// 本来就不在的返回空串；同一个名字已经有东西时换一个名字。
func TestSetAsideRenamesNextToItself(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "task-x")
	makeDir(t, path)

	moved, err := SetAside(path)
	if err != nil {
		t.Fatalf("改名挪到一边：%v", err)
	}
	name := filepath.Base(moved)
	if presentPath(path) || filepath.Dir(moved) != root || !strings.HasPrefix(name, SetAsidePrefix) || !strings.HasSuffix(name, "-task-x") {
		t.Errorf("原来的名字不应再在，新路径应在同一个目录里、以 %s 开头、以原名为结尾：旧路径还在=%v 新路径=%s", SetAsidePrefix, presentPath(path), moved)
	}
	if data, err := os.ReadFile(filepath.Join(moved, "x")); err != nil || string(data) != "x" {
		t.Errorf("内容应原样挪过去：data=%q err=%v", data, err)
	}
	if again, err := SetAside(moved); err != nil || again != moved {
		t.Errorf("已经挪过的应原样返回：%q %v", again, err)
	}
	if none, err := SetAside(filepath.Join(root, "task-none")); err != nil || none != "" {
		t.Errorf("本来就不在的应返回空串：%q %v", none, err)
	}

	// 同一秒内的名字都先占上：这次挪到一边要换一个名字
	second := filepath.Join(root, "task-y")
	makeDir(t, second)
	now := time.Now().UTC()
	for _, ts := range []time.Time{now.Add(-time.Second), now, now.Add(time.Second)} {
		makeDir(t, filepath.Join(root, SetAsidePrefix+ts.Format("20060102T150405")+"Z-task-y"))
	}
	moved2, err := SetAside(second)
	if err != nil {
		t.Fatalf("名字被占用时也应能挪到一边：%v", err)
	}
	if presentPath(second) || !strings.HasSuffix(filepath.Base(moved2), "-task-y-2") {
		t.Errorf("名字被占用时应换一个名字：旧路径还在=%v 新路径=%s", presentPath(second), moved2)
	}
}

// 启动清扫：删了却仍然在的项记进 Failed（带路径与原因），别的项照常清掉；之后用 RemoveStale 再清，放开后清得掉。
// 上一回运行时被挪到一边的项（leftover- 开头）这一遍顺手删掉，不算进失败。
func TestSweepStaleRecordsWhatItCouldNotRemove(t *testing.T) {
	root := t.TempDir()
	markWorkRoot(root)
	stuck := filepath.Join(root, "task-stale")
	plain := filepath.Join(root, "task-plain")
	aside := filepath.Join(root, SetAsidePrefix+"20261217T000000Z-task-old")
	for _, d := range []string{stuck, plain, aside} {
		makeDir(t, d)
	}
	tries, release := withFailingRemove(t, stuck)

	res := sweepStale(root, func(string) bool { return true })
	if res.Directories != 2 || len(res.Failed) != 1 {
		t.Fatalf("应清掉 2 项、记下 1 项没清掉，实际 %+v", res)
	}
	if res.Failed[0].Path != stuck || res.Failed[0].Problem == "" {
		t.Errorf("没清掉的那一项应记下路径与原因：%+v", res.Failed[0])
	}
	if presentPath(plain) || presentPath(aside) {
		t.Error("没有被占住的项（包括挪到一边的项）应已清掉")
	}
	if tries() != 1 {
		t.Errorf("这一遍对删不掉的项只删一次（这一遍不重试），实际 %d 次", tries())
	}
	if err := RemoveStale(res.Failed[0].Path); err == nil {
		t.Error("被占着时 RemoveStale 应报错")
	}
	release()
	if err := RemoveStale(res.Failed[0].Path); err != nil {
		t.Fatalf("放开之后应清得掉：%v", err)
	}
	if presentPath(stuck) {
		t.Error("RemoveStale 成功之后路径不该还在")
	}
	if err := RemoveStale(stuck); err != nil {
		t.Errorf("已经不在的路径再清一次应返回 nil：%v", err)
	}
}

// 工作目录里没有标记文件时（工作目录指到了别的目录上）：leftover- 开头的项也不动——认不出是本 Runner 建的。
func TestSweepStaleLeavesSetAsideEntriesInUnmarkedRoot(t *testing.T) {
	root := t.TempDir()
	aside := filepath.Join(root, SetAsidePrefix+"20261217T000000Z-task-old")
	makeDir(t, aside)

	if res := sweepStale(root, func(string) bool { return true }); res.Directories != 0 || len(res.Failed) != 0 {
		t.Errorf("没有标记文件时不应动任何项，实际 %+v", res)
	}
	if !presentPath(aside) {
		t.Error("没有标记文件时挪到一边的项应原样留着")
	}
	// 补上标记文件之后再扫一遍：这时才删它
	if res := sweepStale(root, func(string) bool { return true }); res.Directories != 1 || presentPath(aside) {
		t.Errorf("有了标记文件应顺手删掉挪到一边的项，实际 %+v", res)
	}
}
