// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package isolation

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
)

// 打开任务目录里的文件：位置上是目录（或者别的不是普通文件的东西）时不去读，按作业的失败处理，说明里只有任务目录里的路径。
func TestTaskDirOpenFileRejectsNonRegular(t *testing.T) {
	host := t.TempDir()
	dir := &TaskDir{TaskID: "1", Host: host}
	t.Cleanup(dir.CloseRoot) // Windows 上握着目录的句柄时临时目录删不掉
	if err := os.Mkdir(filepath.Join(host, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	var pe *TaskPathError
	_, err := dir.OpenFile("d")
	if !errors.As(err, &pe) || pe.Escape {
		t.Fatalf("位置上是目录应是作业的失败：%v", err)
	}
	if err.Error() != "d 不是普通文件" {
		t.Errorf("说明：%q", err.Error())
	}
	if _, err := dir.ReadFile("d"); !errors.As(err, &pe) {
		t.Errorf("ReadFile：%v", err)
	}
	// 文件不在了：照旧是「不存在」，调用方按自己的需要对待
	if _, err := dir.OpenFile("absent"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("文件不在了：%v", err)
	}
	// 普通文件照常读
	if err := os.WriteFile(filepath.Join(host, "f.txt"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if data, err := dir.ReadFile("f.txt"); err != nil || string(data) != "ok" {
		t.Errorf("普通文件：%q，%v", data, err)
	}
	// 从根句柄直接打开（hashFiles 用）：同一个规则
	root, err := os.OpenRoot(host)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if _, err := OpenRegularFile(root, "d"); !errors.As(err, &pe) || pe.Escape {
		t.Errorf("OpenRegularFile 遇到目录：%v", err)
	}
	if f, err := OpenRegularFile(root, "f.txt"); err != nil {
		t.Errorf("OpenRegularFile 读普通文件：%v", err)
	} else {
		_ = f.Close()
	}
}

// 作业改动任务目录造成的几种错误（位置上是个目录、上级不是目录、没有访问权限）都按作业的失败处理，说明里不带宿主机上的
// 路径；磁盘满、文件不在了这些不是作业造成的照旧原样交回。
func TestTaskPathFaultClassification(t *testing.T) {
	hostPath := filepath.Join(string(os.PathSeparator), "runner", "work", "task-1", "x")
	wrapped := func(e error) error {
		return &os.PathError{Op: "rename", Path: hostPath, Err: e}
	}
	noAccess := "没有访问权限（通常是作业改了任务目录里的权限）"
	type row struct {
		cause error
		rel   string
		want  string
	}
	// Windows 上没有单独的「不是目录」错误码：路径里的某一级不存在（或者是个文件）报的都是同一个「找不到路径」，
	// 按文件不在了处理，留给调用方
	rows := []row{
		{syscall.EISDIR, "out/a", "out/a 不是普通文件"},
		{syscall.EACCES, "out/a", "out/a " + noAccess},
		{syscall.EPERM, "out/a", "out/a " + noAccess},
	}
	kept := []error{syscall.ENOSPC, syscall.ENOENT, syscall.EROFS}
	if runtime.GOOS == "windows" {
		kept = append(kept, syscall.ENOTDIR)
	} else {
		rows = append(rows, row{syscall.ENOTDIR, "out/a/b", "out/a/b 的上级不是目录"})
	}
	var pe *TaskPathError
	for _, tc := range rows {
		err := taskPathFault(tc.rel, wrapped(tc.cause))
		if !errors.As(err, &pe) || pe.Escape || err.Error() != tc.want {
			t.Errorf("%v：得到 %v", tc.cause, err)
		}
		if strings.Contains(err.Error(), hostPath) {
			t.Errorf("说明里不该有宿主机上的路径：%q", err.Error())
		}
	}
	// 文件不在了、磁盘满、文件系统只读：不是作业造成的，原样交回（带原来那条路径）
	for _, keep := range kept {
		if got := taskPathFault("out/a/b", wrapped(keep)); !errors.Is(got, keep) || errors.As(got, &pe) {
			t.Errorf("%v 不是作业造成的，应原样交回：得到 %v", keep, got)
		}
	}
}

// 向 os.Root 自己要来的那个错误，就是它在路径跳出根目录时报的那个；路径没有跳出根目录时报的不是它。
func TestAskPathEscapesMatchesRoot(t *testing.T) {
	got := askPathEscapes()
	if got == nil {
		t.Fatal("没有取到")
	}
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if _, err := root.Lstat(".."); !errors.Is(err, got) {
		t.Fatalf("与 os.Root 在路径跳出根目录时报的对不上：%v", err)
	}
	if _, err := root.Lstat("absent"); err == nil || errors.Is(err, got) {
		t.Fatalf("路径没有跳出根目录时报的不是这个错误：%v", err)
	}
}

// 以打不开的目录为根取不到：返回 nil，不报错。当前目录打不开时用到的两个备选，在各个平台上都取得到。
func TestEscapesOfUnusableRoot(t *testing.T) {
	if got := escapesOf(filepath.Join(t.TempDir(), "absent")); got != nil {
		t.Fatalf("目录打不开时应当返回 nil，得到 %v", got)
	}
	want := askPathEscapes()
	for _, dir := range []string{os.TempDir(), "/"} {
		if got := escapesOf(dir); got == nil || !errors.Is(got, want) {
			t.Errorf("以 %s 为根取到的与以当前目录为根取到的不一致：%v", dir, got)
		}
	}
}

// 取不到时不把失败记住：下一次用到再取；取到了才记住，之后不再取。
func TestPathEscapesRetriesAfterFailure(t *testing.T) {
	pathEscapesValue = atomic.Value{}
	t.Cleanup(func() { pathEscapesValue = atomic.Value{} })
	saved := probePathEscapes
	t.Cleanup(func() { probePathEscapes = saved })
	asked := 0
	var answer error // 第一次：取不到
	probePathEscapes = func() error {
		asked++
		return answer
	}
	if got := pathEscapes(); got != nil || asked != 1 {
		t.Fatalf("取不到时应返回 nil：%v（取了 %d 次）", got, asked)
	}
	if pathEscapesValue.Load() != nil {
		t.Fatal("取不到的时候不应记住失败")
	}
	answer = errors.New("os.Root 在路径跳出根目录时报的错误")
	if got := pathEscapes(); got != answer || asked != 2 {
		t.Fatalf("下一次用到应重新取：%v（取了 %d 次）", got, asked)
	}
	_ = pathEscapes()
	if asked != 2 {
		t.Fatalf("取到之后应记住，不再取：取了 %d 次", asked)
	}
}

// 直接拿根句柄的方法报的错也按同样的规则归类。
func TestPathFaultClassifiesRootErrors(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	var pe *TaskPathError
	if _, err := root.Lstat(".."); !errors.Is(err, pathEscapes()) {
		t.Skipf("这里复现不了路径跳出根目录的错误：%v", err)
	} else if got := PathFault("link/child", err); !errors.As(got, &pe) || !pe.Escape || got.Error() != ".. 指向了任务目录之外" {
		t.Errorf("路径跳出根目录（说明里是出问题的那一段路径）：%v", got)
	}
	if _, err := root.Lstat("absent"); err == nil {
		t.Fatal("不存在的路径应报错")
	} else if got := PathFault("absent", err); !errors.Is(got, fs.ErrNotExist) || errors.As(got, &pe) {
		t.Errorf("文件不在了应原样交回：%v", got)
	}
}

// 根句柄的身份核对：句柄打开的目录与事先查看的目录不是同一个时不认。
func TestRootIsComparesDirectoryIdentity(t *testing.T) {
	base := t.TempDir()
	a, b := filepath.Join(base, "a"), filepath.Join(base, "b")
	for _, d := range []string{a, b} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	fiA, err := os.Lstat(a)
	if err != nil {
		t.Fatal(err)
	}
	rootA, err := os.OpenRoot(a)
	if err != nil {
		t.Fatal(err)
	}
	defer rootA.Close()
	rootB, err := os.OpenRoot(b)
	if err != nil {
		t.Fatal(err)
	}
	defer rootB.Close()
	if !rootIs(rootA, fiA) {
		t.Error("打开的与查看的是同一个目录：应核对通过")
	}
	if rootIs(rootB, fiA) {
		t.Error("打开的是另一个目录：应核对不通过")
	}
	// 经 TaskDir 打开：核对通过的照常交回句柄
	d := &TaskDir{TaskID: "1", Host: a}
	t.Cleanup(d.CloseRoot)
	if got, err := d.Root(); err != nil || got == nil {
		t.Errorf("Root()：%v", err)
	}
}
