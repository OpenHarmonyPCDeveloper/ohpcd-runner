// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// tgzEntry 是测试用的压缩包条目；typ 为空是普通文件。
type tgzEntry struct {
	name string
	body string
	typ  byte
	link string
	mode int64
}

func buildTarGz(t *testing.T, entries ...tgzEntry) []byte {
	t.Helper()
	return buildTarGzAfter(t, nil, entries...)
}

// buildTarGzAfter 在压缩包最前面先放 lead（原样的头块，可以是不完整的条目），再写 entries。
func buildTarGzAfter(t *testing.T, lead []byte, entries ...tgzEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if lead != nil {
		if _, err := gz.Write(lead); err != nil {
			t.Fatal(err)
		}
	}
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		typ := e.typ
		if typ == 0 {
			typ = tar.TypeReg
		}
		hdr := &tar.Header{Name: e.name, Typeflag: typ, Mode: 0o644, Linkname: e.link}
		if e.mode != 0 {
			hdr.Mode = e.mode
		}
		if typ == tar.TypeReg {
			hdr.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("写 tar 头：%v", err)
		}
		if typ == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatalf("写 tar 内容：%v", err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// paxGlobalHeader 是 git archive 写在压缩包最前面的全局扩展头：一个 512 字节的头块，类型 g，没有内容。
// Go 的写入器不让人写这种条目，所以照 GNU tar 的排法手工拼一个。
func paxGlobalHeader() []byte {
	blk := make([]byte, 512)
	copy(blk[0:100], "pax_global_header")
	for _, at := range []int{100, 108, 116} { // mode、uid、gid
		copy(blk[at:at+8], "0000000\x00")
	}
	copy(blk[124:136], "00000000000\x00") // size = 0
	copy(blk[136:148], "00000000000\x00") // mtime = 0
	blk[156] = 'g'
	copy(blk[257:263], "ustar\x00")
	copy(blk[263:265], "00")
	sum := 0
	for i, b := range blk {
		if i >= 148 && i < 156 {
			b = ' '
		}
		sum += int(b)
	}
	copy(blk[148:156], fmt.Sprintf("%06o\x00 ", sum))
	return blk
}

// runExtract 解到临时目录，返回文件数与 problem（测试按它断言）。
func runExtract(t *testing.T, data []byte, spec archiveSpec) (int, string) {
	t.Helper()
	dest := t.TempDir()
	files, problem, err := extractTarGz(context.Background(), bytes.NewReader(data), dest, spec)
	if err != nil {
		t.Fatalf("extractTarGz 出了工位的错：%v", err)
	}
	return files, problem
}

func extractTo(t *testing.T, data []byte, dest string, spec archiveSpec) (int, string) {
	t.Helper()
	files, problem, err := extractTarGz(context.Background(), bytes.NewReader(data), dest, spec)
	if err != nil {
		t.Fatalf("extractTarGz 出了工位的错：%v", err)
	}
	return files, problem
}

// 源码包原样解（协议 §3.15：仓库根目录在压缩包顶层）：顶层只有一个目录的仓库，这个目录就是仓库的内容，不能当包装目录剥掉。
func TestExtractTarGzKeepsSourceTopLevel(t *testing.T) {
	dest := t.TempDir()
	var lines []string
	spec := archiveSpec{limits: sourceArchiveLimits, protect: []string{actionsRunnerDir},
		log: func(line string) { lines = append(lines, line) }}
	data := buildTarGz(t,
		tgzEntry{name: ".github/", typ: tar.TypeDir},
		tgzEntry{name: ".github/actions/hello/action.yml", body: "runs: {}\n"},
		tgzEntry{name: ".github/workflows/ci.yml", body: "on: [push]\n"},
	)
	files, problem, err := extractTarGz(context.Background(), bytes.NewReader(data), dest, spec)
	if err != nil || problem != "" || files != 2 {
		t.Fatalf("files=%d problem=%q err=%v", files, problem, err)
	}
	if b, err := os.ReadFile(filepath.Join(dest, ".github", "workflows", "ci.yml")); err != nil || string(b) != "on: [push]\n" {
		t.Errorf("顶层唯一的目录要原样留着：%q %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(dest, "workflows")); !os.IsNotExist(err) {
		t.Error("不该把这个目录当包装目录剥掉")
	}
	if len(lines) != 0 {
		t.Errorf("原样解不写说明：%v", lines)
	}
	// 权限位：带执行位的 0755（setuid 去掉），其余 0644
	dest2 := t.TempDir()
	data = buildTarGz(t,
		tgzEntry{name: "README.md", body: "hello\n"},
		tgzEntry{name: "run.sh", body: "echo run\n", mode: 0o4755},
	)
	if files, problem, err := extractTarGz(context.Background(), bytes.NewReader(data), dest2, spec); err != nil || problem != "" || files != 2 {
		t.Fatalf("files=%d problem=%q err=%v", files, problem, err)
	}
	if runtime.GOOS != "windows" {
		if st, err := os.Stat(filepath.Join(dest2, "run.sh")); err != nil || st.Mode().Perm() != 0o755 {
			t.Errorf("带执行位的文件 0755（setuid 去掉）：%v %v", st, err)
		}
		if st, err := os.Stat(filepath.Join(dest2, "README.md")); err != nil || st.Mode().Perm() != 0o644 {
			t.Errorf("其余文件 0644：%v %v", st, err)
		}
	}
}

func TestExtractTarGzPlainAndEmpty(t *testing.T) {
	// 顶层有多个名字：没有包装目录，原样解
	data := buildTarGz(t, tgzEntry{name: "a.txt", body: "a"}, tgzEntry{name: "docs/", typ: tar.TypeDir}, tgzEntry{name: "docs/x.md", body: "x"})
	if files, problem := runExtract(t, data, archiveSpec{limits: sourceArchiveLimits}); problem != "" || files != 2 {
		t.Errorf("没有包装目录：files=%d problem=%q", files, problem)
	}
	dest := t.TempDir()
	if _, problem := extractTo(t, data, dest, archiveSpec{limits: sourceArchiveLimits}); problem != "" {
		t.Fatalf("problem=%q", problem)
	}
	for _, rel := range []string{"a.txt", "docs/x.md"} {
		if _, err := os.Stat(filepath.Join(dest, filepath.FromSlash(rel))); err != nil {
			t.Errorf("解出来的 %s：%v", rel, err)
		}
	}
	// 空包
	if _, problem := runExtract(t, buildTarGz(t), archiveSpec{limits: sourceArchiveLimits}); problem != "压缩包是空的" {
		t.Errorf("空包：%q", problem)
	}
	if _, problem := runExtract(t, buildTarGz(t), archiveSpec{limits: actionArchiveLimits, stripTop: true}); problem != "压缩包是空的" {
		t.Errorf("空的动作包：%q", problem)
	}
}

func TestExtractTarGzActionWrapper(t *testing.T) {
	data := buildTarGz(t, tgzEntry{name: "act-123/", typ: tar.TypeDir}, tgzEntry{name: "act-123/action.yml", body: "runs: {}\n"})
	files, problem := runExtract(t, data, archiveSpec{limits: actionArchiveLimits, stripTop: true})
	if problem != "" || files != 1 {
		t.Fatalf("files=%d problem=%q", files, problem)
	}
	mixed := buildTarGz(t, tgzEntry{name: "act-123/action.yml", body: "x"}, tgzEntry{name: "other/x", body: "y"})
	if _, problem := runExtract(t, mixed, archiveSpec{limits: actionArchiveLimits, stripTop: true}); !strings.Contains(problem, "顶层不是单一的目录") {
		t.Errorf("动作包顶层必须只有一个目录：%q", problem)
	}
	// GitHub 的动作包最前面有一条 git 写的全局扩展头（pax_global_header）：不是文件，也不能当成包装目录
	pax := buildTarGzAfter(t, paxGlobalHeader(),
		tgzEntry{name: "act-123/", typ: tar.TypeDir},
		tgzEntry{name: "act-123/action.yml", body: "runs: {}\n"},
	)
	if files, problem := runExtract(t, pax, archiveSpec{limits: actionArchiveLimits, stripTop: true}); problem != "" || files != 1 {
		t.Errorf("带全局扩展头的动作包：files=%d problem=%q", files, problem)
	}
}

func TestExtractTarGzRejectsDangerousArchives(t *testing.T) {
	cases := []struct {
		what  string
		entry tgzEntry
		want  string
	}{
		{"路径里有 ..", tgzEntry{name: "top/../evil.txt", body: "x"}, "路径里有 .."},
		{"绝对路径", tgzEntry{name: "/etc/passwd", body: "x"}, "绝对路径"},
		{"再往上的 ..", tgzEntry{name: "top/a/../../b", body: "x"}, "路径里有 .."},
		{"反斜杠", tgzEntry{name: `top/a\..\b`, body: "x"}, "反斜杠"},
		{"盘符", tgzEntry{name: "top/C:/x", body: "x"}, "路径里有盘符"},
		{"硬链接", tgzEntry{name: "top/link", typ: tar.TypeLink, link: "top/README.md"}, "硬链接"},
		{"字符设备", tgzEntry{name: "top/dev", typ: tar.TypeChar}, "字符设备"},
		{"块设备", tgzEntry{name: "top/dev", typ: tar.TypeBlock}, "块设备"},
		{"管道", tgzEntry{name: "top/pipe", typ: tar.TypeFifo}, "管道"},
		{"符号链接向上", tgzEntry{name: "top/up", typ: tar.TypeSymlink, link: "../../outside"}, "指向解包目录之外"},
		{"符号链接绝对路径", tgzEntry{name: "top/abs", typ: tar.TypeSymlink, link: "/etc"}, "指向解包目录之外"},
		{"符号链接经过目录再向上", tgzEntry{name: "top/e", typ: tar.TypeSymlink, link: "sub/../../../etc"}, "指向解包目录之外"},
		{"Runner 的目录", tgzEntry{name: ".ohpcd-ci/steps/01.sh", body: "pwn"}, "会覆盖 Runner 的目录"},
		{"Runner 的目录（大小写）", tgzEntry{name: ".OHPCD-CI/x", body: "pwn"}, "会覆盖 Runner 的目录"},
	}
	for _, c := range cases {
		spec := archiveSpec{limits: sourceArchiveLimits, protect: []string{actionsRunnerDir}}
		if _, problem := runExtract(t, buildTarGz(t, tgzEntry{name: "README.md", body: "ok"}, c.entry), spec); !strings.Contains(problem, c.want) {
			t.Errorf("%s：problem=%q，要包含 %q", c.what, problem, c.want)
		}
	}
	// 符号链接套链接：a -> b（b 还不存在，在内），b -> ..（越界）——第二个必须被拒
	chained := buildTarGz(t, tgzEntry{name: "a", typ: tar.TypeSymlink, link: "b"},
		tgzEntry{name: "b", typ: tar.TypeSymlink, link: ".."})
	if _, problem := runExtract(t, chained, archiveSpec{limits: sourceArchiveLimits}); !strings.Contains(problem, "指向解包目录之外") {
		t.Errorf("链接套链接：%q", problem)
	}
	// 链接当目录、再往它底下写文件：任何东西都不能建在符号链接底下
	underLink := buildTarGz(t, tgzEntry{name: "d", typ: tar.TypeSymlink, link: "sub"},
		tgzEntry{name: "d/f", body: "x"})
	if _, problem := runExtract(t, underLink, archiveSpec{limits: sourceArchiveLimits}); !strings.Contains(problem, "不是目录（可能是符号链接）") {
		t.Errorf("建在符号链接底下：%q", problem)
	}
}

func TestExtractTarGzKeepsSafeLinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 上建符号链接要特权")
	}
	dest := t.TempDir()
	data := buildTarGz(t,
		tgzEntry{name: "sub/", typ: tar.TypeDir},
		tgzEntry{name: "sub/real.txt", body: "real"},
		tgzEntry{name: "d", typ: tar.TypeSymlink, link: "sub"},
		tgzEntry{name: "d2", typ: tar.TypeSymlink, link: "./d"},
		tgzEntry{name: "late", typ: tar.TypeSymlink, link: "d/real.txt"},
	)
	if _, problem, _ := extractTarGz(context.Background(), bytes.NewReader(data), dest, archiveSpec{limits: sourceArchiveLimits}); problem != "" {
		t.Fatalf("指向目录之内的链接应该能解：%q", problem)
	}
	if b, err := os.ReadFile(filepath.Join(dest, "late")); err != nil || string(b) != "real" {
		t.Errorf("链接按路径读得到：%q %v", b, err)
	}
}

func TestExtractTarGzNeverOverwrites(t *testing.T) {
	dest := t.TempDir()
	if err := os.WriteFile(filepath.Join(dest, "README.md"), []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	data := buildTarGz(t, tgzEntry{name: "README.md", body: "theirs"})
	if _, problem, _ := extractTarGz(context.Background(), bytes.NewReader(data), dest, archiveSpec{limits: sourceArchiveLimits}); !strings.Contains(problem, "重名") {
		t.Fatalf("problem=%q", problem)
	}
	if b, _ := os.ReadFile(filepath.Join(dest, "README.md")); string(b) != "mine" {
		t.Error("已有的文件不能被覆盖")
	}
	// 解包目录里预先埋一个指向外面的符号链接：条目不能从它底下穿出去
	if runtime.GOOS != "windows" {
		outside := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(dest, "hole")); err == nil {
			data := buildTarGz(t, tgzEntry{name: "hole/evil", body: "x"})
			if _, problem, _ := extractTarGz(context.Background(), bytes.NewReader(data), dest, archiveSpec{limits: sourceArchiveLimits}); !strings.Contains(problem, "不是目录") {
				t.Errorf("穿过已有的符号链接：%q", problem)
			}
			if _, err := os.Stat(filepath.Join(outside, "evil")); !os.IsNotExist(err) {
				t.Error("文件被写到了解包目录之外")
			}
		}
	}
}

func TestExtractTarGzRollsBack(t *testing.T) {
	dest := t.TempDir()
	data := buildTarGz(t, tgzEntry{name: "good/", typ: tar.TypeDir}, tgzEntry{name: "good/a", body: "a"}, tgzEntry{name: "bad/../../x", body: "x"})
	if _, problem, _ := extractTarGz(context.Background(), bytes.NewReader(data), dest, archiveSpec{limits: sourceArchiveLimits}); problem == "" {
		t.Fatal("应该拒收")
	}
	if _, err := os.Stat(filepath.Join(dest, "good")); !os.IsNotExist(err) {
		t.Error("失败之后，这次解出来的东西要删掉")
	}
}

func TestExtractTarGzLimits(t *testing.T) {
	data := buildTarGz(t, tgzEntry{name: "a", body: strings.Repeat("x", 300)}, tgzEntry{name: "b", body: "y"})
	if _, p := runExtract(t, data, archiveSpec{limits: archiveLimits{compressed: 1 << 20, plain: 200, entries: 10, time: time.Minute}}); !strings.Contains(p, "解压后超过") {
		t.Errorf("解压后的大小上限：%q", p)
	}
	if _, p := runExtract(t, data, archiveSpec{limits: archiveLimits{compressed: 1 << 20, plain: 1 << 20, entries: 1, time: time.Minute}}); !strings.Contains(p, "条目超过 1 个") {
		t.Errorf("条目数上限：%q", p)
	}
	if _, p := runExtract(t, data, archiveSpec{limits: archiveLimits{compressed: 40, plain: 1 << 20, entries: 10, time: time.Minute}}); !strings.Contains(p, "压缩后超过") {
		t.Errorf("压缩后的大小上限：%q", p)
	}
	// 用时上限：期限是靠定时器到点生效的，小压缩包在定时器触发之前就解得完，结果会随机器的定时器精度变化
	// （Windows 上没有别的进程把定时器精度调高时，这个用例稳定失败）。所以读每一块之前先等一会儿，让期限一定先到
	slow := slowReader{r: bytes.NewReader(data), delay: 50 * time.Millisecond}
	if _, p, err := extractTarGz(context.Background(), slow, t.TempDir(),
		archiveSpec{limits: archiveLimits{compressed: 1 << 20, plain: 1 << 20, entries: 10, time: time.Nanosecond}}); err != nil ||
		!strings.Contains(p, "没有完成") {
		t.Errorf("用时上限：%q, %v", p, err)
	}
}

// slowReader 每次读之前先等一会儿（测试用时上限）
type slowReader struct {
	r     io.Reader
	delay time.Duration
}

func (s slowReader) Read(p []byte) (int, error) {
	time.Sleep(s.delay)
	return s.r.Read(p)
}

func TestExtractTarGzCorrupt(t *testing.T) {
	data := buildTarGz(t, tgzEntry{name: "a", body: "hello"})
	if _, p := runExtract(t, []byte("not gzip at all"), archiveSpec{limits: sourceArchiveLimits}); !strings.Contains(p, "不是合法的 gzip") {
		t.Errorf("不是 gzip：%q", p)
	}
	if _, p := runExtract(t, data[:len(data)/2], archiveSpec{limits: sourceArchiveLimits}); p == "" {
		t.Error("被截断的包应该拒收")
	}
	broken := append([]byte(nil), data...)
	// 改掉压缩数据里的一个字节：CRC 对不上
	for i := len(broken) / 2; i < len(broken)-8; i++ {
		if broken[i] != 0 {
			broken[i] ^= 0xff
			break
		}
	}
	if _, p := runExtract(t, broken, archiveSpec{limits: sourceArchiveLimits}); p == "" {
		t.Error("校验不对的包应该拒收")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := extractTarGz(ctx, bytes.NewReader(data), t.TempDir(), archiveSpec{limits: sourceArchiveLimits}); !strings.Contains(err.Error(), "cancel") {
		t.Errorf("调用方取消：%v", err)
	}
}

func TestEntryName(t *testing.T) {
	for _, bad := range []string{"", "/abs", "a/../b", `a\b`, "C:/x", "a\x00b", "./.."} {
		if _, err := entryName(bad); err == nil {
			t.Errorf("%q 应该拒收", bad)
		}
	}
	for _, ok := range []string{"./a/b", "dir/", "a//b", ".", "./"} {
		if _, err := entryName(ok); err != nil {
			t.Errorf("%q 应该接受：%v", ok, err)
		}
	}
	if n, _ := entryName("./a//b/"); n != "a/b" {
		t.Errorf("归一化：%q", n)
	}
	if runtime.GOOS == "windows" {
		if _, err := entryName("NUL"); err == nil {
			t.Error("Windows 上保留设备名应该拒收")
		}
	}
}
