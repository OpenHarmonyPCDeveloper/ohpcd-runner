// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
)

/* ───────── tar.gz 安全解包 ─────────
 *
 * 源码包（控制面给的）和动作包（从 GitHub 之类下载的）都是任务指定的内容，按不可信数据对待：全部由 Runner 在
 * 沙箱之外解包（强隔离的沙箱没有网络），解完的东西通过任务目录交给沙箱。
 *
 * 拒收的写法（都是这一步的失败，不是任务失败）：
 *   - 路径越界：绝对路径、..、反斜杠、NUL；Windows 上还有保留设备名之类的（filepath.IsLocal）；
 *   - 硬链接、设备文件、管道、未知类型的条目；符号链接只能指向解包目录之内（按已经建出来的链接逐段解析，
 *     链接套链接、经过目录的间接指向也算），而且任何文件 / 目录都不建在符号链接底下；
 *   - 全局扩展头（git archive 写在压缩包最前面的 pax_global_header，GitHub 的动作包里就有）不是文件，直接跳过——
 *     不然剥包装目录时会把它的名字当成包装目录；
 *   - 覆盖已有的东西（文件一律新建，不覆盖；已存在的目录必须是真目录），也不许碰 Runner 自己的目录（.ohpcd-ci）；
 *   - 超限：压缩后 / 解压后 / 条目数 / 用时，见 archiveLimits。
 * 权限位统一整理：目录 0755，文件 0644（带执行位的 0755），setuid / setgid / sticky 一律去掉。
 */

// archiveLimits 是一次解包的各项上限（自定，防的是拿畸形包耗光磁盘、inode 或时间）。
type archiveLimits struct {
	compressed int64         // 压缩后的字节
	plain      int64         // 解压后的字节合计
	entries    int           // 条目个数（文件 + 目录 + 链接）
	time       time.Duration // 整个解包的用时
}

var (
	// sourceArchiveLimits：控制面给的源码包。压缩上限与单文件下载上限同量级（任务层 256 MiB）；
	// 解压后 2 GiB——大型仓库（Linux 内核的工作区约 1.4 GiB）也放得下；20 万个条目——内核源码树约 8 万个文件。
	sourceArchiveLimits = archiveLimits{compressed: 256 << 20, plain: 2 << 30, entries: 200000, time: 15 * time.Minute}
	// actionArchiveLimits：动作包只有 action.yml 和脚本，正常不到 1 MiB；留到压缩 32 MiB / 解压 128 MiB / 2 万个条目。
	actionArchiveLimits = archiveLimits{compressed: 32 << 20, plain: 128 << 20, entries: 20000, time: 3 * time.Minute}
)

// maxLinkHops 是解析符号链接时最多的替换轮数：超过它说明链接在绕圈。
const maxLinkHops = 40

// archiveSpec 是一次解包的参数。
type archiveSpec struct {
	limits   archiveLimits
	protect  []string     // 不许碰的顶层名字（不分大小写）
	stripTop bool         // 压缩包一定带一层包装目录（GitHub 的仓库压缩包都这样）：剥掉它，顶层不是单一目录就拒收
	log      func(string) // 解包过程中的说明（可空）
}

// archiveFault 是压缩包本身的问题（解包目录里已有的东西造成的也算）：是那一步的失败，不是任务失败。
type archiveFault struct{ msg string }

func (a *archiveFault) Error() string { return a.msg }

func fault(format string, a ...any) error { return &archiveFault{msg: fmt.Sprintf(format, a...)} }

// extractTarGz 把一个 tar.gz 流解到 dest（主机侧的绝对路径），返回写入的文件个数。只给测试用：执行器走 extractTarGzIn，
// 解到任务目录里、经任务目录的根句柄落盘。其余含义同 extractTarGzIn。
func extractTarGz(ctx context.Context, r io.Reader, dest string, spec archiveSpec) (files int, problem string, err error) {
	dir := &isolation.TaskDir{TaskID: "extract", Host: dest}
	defer dir.CloseRoot()
	return extractTarGzIn(ctx, r, dir, "", spec)
}

// extractTarGzIn 把一个 tar.gz 流解到任务目录里的 dest（相对任务目录；空 = 任务目录本身），返回写入的文件个数。
// 落盘的每一步（建目录、写文件、建链接、失败后回滚删除）都经任务目录的根句柄：解包目录的某一级在查看与使用之间被换成
// 指向任务目录之外的链接时，os.Root 自己就不跟过去，不会写到任务目录之外。
// 源码包（没写 stripTop）原样解：协议规定仓库根目录就在压缩包顶层，这里不猜、也不剥所谓的包装目录——
// 顶层只有一个目录的仓库是有的（例如只有 .github/），照「只有一个顶层目录就是包装」去剥，仓库就被解错了。
// problem 非空 = 包本身有问题（见文件开头的清单），是那一步的失败；err 非空 = 工位自己的问题（磁盘满、读写失败），
// 是基础设施错误。上下文被取消时 err 是它的原因。失败时把这次解出来的东西尽量删掉。
func extractTarGzIn(ctx context.Context, r io.Reader, dir *isolation.TaskDir, dest string, spec archiveSpec) (files int, problem string, err error) {
	tctx, cancel := context.WithTimeout(ctx, spec.limits.time)
	defer cancel()
	x := &extractor{dir: dir, dest: path.Clean(dest), spec: spec, links: map[string]string{}}
	defer func() {
		if problem != "" || err != nil {
			x.rollback()
		}
	}()
	src := &countingReader{r: io.LimitReader(r, spec.limits.compressed+1)}
	var entries int
	entries, _, problem, err = walkTarGz(tctx, ctx, src, spec.limits, x.entry(""))
	if err != nil {
		return 0, "", err
	}
	if problem == "" && entries == 0 {
		problem = "压缩包是空的"
	}
	if problem == "" && src.n > spec.limits.compressed {
		problem = overLimit("压缩后", spec.limits.compressed)
	}
	return x.files, problem, nil
}

func overLimit(what string, n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%s超过 %d GiB", what, n>>30)
	case n >= 1<<20:
		return fmt.Sprintf("%s超过 %d MiB", what, n>>20)
	}
	return fmt.Sprintf("%s超过 %d KiB", what, n>>10)
}

func topOf(name string) string {
	if i := strings.IndexByte(name, '/'); i >= 0 {
		return name[:i]
	}
	return name
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// ctxReader 让读压缩包的每一步都看得见截止时间。
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// walkTarGz 逐个条目调用 visit：名字已经校验、归一化（相对解包目录的干净路径）。visit 返回 stop = 不用往下看了。
// visit 返回的 error 是包本身的问题（problem）；函数返回的 err 是工位的问题，或者上下文被取消（tctx 是解包自己的
// 截止时间，parent 是调用方的上下文：调用方被取消原样往上抛，解包自己超时算包的问题）。
func walkTarGz(tctx, parent context.Context, src *countingReader, l archiveLimits, visit func(name string, hdr *tar.Header, tr *tar.Reader) (bool, error)) (entries int, stopped bool, problem string, err error) {
	gz, e := gzip.NewReader(ctxReader{tctx, src})
	if e != nil {
		if tctx.Err() != nil {
			problem, err = walkFault(e, tctx, parent, 0, src.n, l)
			return 0, false, problem, err
		}
		return 0, false, "不是合法的 gzip 压缩包（" + e.Error() + "）", nil
	}
	defer gz.Close()
	plain := &countingReader{r: io.LimitReader(ctxReader{tctx, gz}, l.plain+1)}
	// fail：解包中途出错，归类之后按本函数的返回形状交出去
	fail := func(cause error) (int, bool, string, error) {
		p, werr := walkFault(cause, tctx, parent, plain.n, src.n, l)
		return entries, false, p, werr
	}
	tr := tar.NewReader(plain)
	for {
		hdr, e := tr.Next()
		if e == io.EOF {
			break
		}
		if e != nil {
			return fail(e)
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader {
			continue // git archive 写在最前面的全局扩展头（pax_global_header）：是元数据，不是文件
		}
		if entries >= l.entries {
			return entries, false, fmt.Sprintf("压缩包的条目超过 %d 个", l.entries), nil
		}
		entries++
		name, e := entryName(hdr.Name)
		if e != nil {
			return entries, false, "压缩包里有不合法的路径：" + e.Error(), nil
		}
		if name == "" {
			continue // 根目录这一条（「./」）
		}
		stop, ve := visit(name, hdr, tr)
		if ve != nil {
			return fail(ve)
		}
		if stop {
			return entries, true, "", nil
		}
		// 没读完的内容跳过去（限长读取：解压后的总量不会越过上限太多）
		if _, e = io.CopyN(io.Discard, tr, hdr.Size); e != nil && e != io.EOF {
			return fail(e)
		}
		if plain.n > l.plain {
			return entries, false, overLimit("解压后", l.plain), nil
		}
	}
	// 把 gzip 流读到尾：CRC 校验靠这一步（tar 遇到结束标记就停了，自己读不到校验和）
	if _, e = io.Copy(io.Discard, plain); e != nil && e != io.EOF {
		return fail(e)
	}
	if plain.n > l.plain {
		return entries, false, overLimit("解压后", l.plain), nil
	}
	if src.n > l.compressed {
		return entries, false, overLimit("压缩后", l.compressed), nil
	}
	return entries, false, "", nil
}

// walkFault 把解包中途的错误归类：先看是不是超了限，再看是不是解包自己超时 / 调用方取消，
// 然后是包本身的问题（visit 报的）、工位的问题（Infra），最后才是压缩数据损坏。
func walkFault(e error, tctx, parent context.Context, plain, compressed int64, l archiveLimits) (string, error) {
	switch {
	case compressed > l.compressed:
		return overLimit("压缩后", l.compressed), nil
	case plain > l.plain:
		return overLimit("解压后", l.plain), nil
	case tctx.Err() != nil && parent.Err() == nil:
		return fmt.Sprintf("解包在 %s 内没有完成", describeDuration(l.time)), nil
	case tctx.Err() != nil:
		return "", parent.Err()
	}
	var inf *Failure
	if errors.As(e, &inf) {
		return "", e
	}
	var af *archiveFault
	if errors.As(e, &af) {
		return af.msg, nil
	}
	switch {
	case errors.Is(e, io.ErrUnexpectedEOF) || errors.Is(e, io.EOF):
		return "压缩数据不完整（传输被截断，或者文件已经损坏）", nil
	case errors.Is(e, gzip.ErrChecksum):
		return "压缩数据校验不对（文件在传输中损坏了）", nil
	}
	return "压缩包读不出来：" + e.Error(), nil
}

// entryName 校验并归一化条目名，返回相对解包目录的干净路径（"" = 根目录这一条）。
func entryName(raw string) (string, error) {
	clip := clipRunes(raw, 120)
	if raw == "" || strings.ContainsRune(raw, 0) || strings.Contains(raw, "\\") || strings.HasPrefix(raw, "/") || windowsDriveRe.MatchString(raw) {
		return "", errors.New("绝对路径、反斜杠或 NUL：" + clip)
	}
	for _, part := range strings.Split(raw, "/") {
		if part == ".." {
			return "", errors.New("路径里有 ..：" + clip)
		}
		if windowsDriveRe.MatchString(part) {
			return "", errors.New("路径里有盘符（C: 这样的写法在各平台上一律不收）：" + clip)
		}
	}
	name := path.Clean(strings.TrimSuffix(raw, "/"))
	if name == "." {
		return "", nil
	}
	if !filepath.IsLocal(name) {
		return "", errors.New("在这台工位的文件系统上不合法：" + clip)
	}
	return name, nil
}

/* ───────── 落盘 ───────── */

// extractor 是一次解包的状态：已建出来的东西（失败时回滚）、已建出来的符号链接。
type extractor struct {
	dir     *isolation.TaskDir // 解包目录所在的任务目录：落盘一律经它的根句柄
	dest    string             // 解包目录相对任务目录的路径（/ 分隔；"." = 任务目录本身）
	spec    archiveSpec
	created []string          // 建出来的路径（相对任务目录），按先后（回滚时倒着删）
	links   map[string]string // 符号链接的相对路径 → 目标（相对链接所在的目录）
	files   int               // 已写入的文件个数
}

// at 是解包目录里的 rel（/ 分隔的相对路径）相对任务目录的路径。
func (x *extractor) at(rel string) string { return path.Join(x.dest, rel) }

func (x *extractor) logf(format string, a ...any) {
	if x.spec.log != nil {
		x.spec.log(fmt.Sprintf(format, a...))
	}
}

// entry 是每个条目的处理：剥掉包装目录、核对保留名字、按类型落盘。
// top 非空 = 包装目录的名字；stripTop 的包从第一个条目认出它来。
func (x *extractor) entry(top string) func(name string, hdr *tar.Header, tr *tar.Reader) (bool, error) {
	known := top != ""
	return func(name string, hdr *tar.Header, tr *tar.Reader) (bool, error) {
		if x.spec.stripTop {
			t := topOf(name)
			if !known {
				top, known = t, true
				x.logf("Extracted the archive without its top-level directory %s/", top)
			}
			if t != top {
				return false, fault("压缩包的顶层不是单一的目录（%s 与 %s 并列）", clipRunes(top, 60), clipRunes(t, 60))
			}
		}
		if known {
			if name == top {
				return false, nil // 包装目录自己
			}
			name = strings.TrimPrefix(name, top+"/")
		}
		return false, x.create(name, hdr, tr)
	}
}

func (x *extractor) create(rel string, hdr *tar.Header, tr *tar.Reader) error {
	if hdr.Size < 0 {
		return fault("条目 %s 的大小是负数", clipRunes(rel, 120))
	}
	head := topOf(rel)
	for _, p := range x.spec.protect {
		if strings.EqualFold(head, p) {
			return fault("压缩包里的 %s 会覆盖 Runner 的目录 %s", clipRunes(rel, 120), p)
		}
	}
	dir := path.Dir(rel)
	if dir == "." {
		dir = ""
	}
	if e := x.realDir(dir); e != nil {
		return e
	}
	switch hdr.Typeflag {
	case tar.TypeDir:
		return x.realDir(rel)
	case tar.TypeReg:
		return x.file(rel, hdr, tr)
	case tar.TypeSymlink:
		return x.symlink(rel, hdr.Linkname)
	}
	return fault("压缩包里有不支持的条目类型：%s（%s）", clipRunes(rel, 120), typeName(hdr.Typeflag))
}

// realDir 确保解包目录里的 dir 是一个真目录（不是符号链接）：没有就建，建不出来报错。
// 归一化之后的 dir 里没有 . 和 ..，逐段拼出来的路径一定在解包目录之内。查看与建目录都经任务目录的根句柄。
func (x *extractor) realDir(dir string) error {
	cur := ""
	for _, part := range strings.Split(dir, "/") {
		if part == "" {
			continue
		}
		cur = path.Join(cur, part)
		st, e := x.dir.Lstat(x.at(cur))
		if e == nil {
			if !st.IsDir() {
				return fault("解包目录里的 %s 已经存在，而且不是目录（可能是符号链接）", clipRunes(dir, 120))
			}
			continue
		}
		if f := x.outsideFault(e, "解包目录里的 "+clipRunes(dir, 120)); f != nil {
			return f
		}
		if !errors.Is(e, fs.ErrNotExist) {
			return x.hostError("建不出目录 "+clipRunes(dir, 120), e)
		}
		if e = x.dir.Mkdir(x.at(cur), 0o755); e != nil {
			if st, e2 := x.dir.Lstat(x.at(cur)); e2 == nil && st.IsDir() {
				continue
			}
			if f := x.outsideFault(e, "解包目录里的 "+clipRunes(dir, 120)); f != nil {
				return f
			}
			return x.hostError("建不出目录 "+clipRunes(dir, 120), e)
		}
		x.created = append(x.created, x.at(cur))
	}
	return nil
}

// outsideFault：err 是「路径经符号链接指向了任务目录之外」时，给出解不进这个目录的说明（是这一步的失败，不是任务失败）；
// 是「任务目录被移走」「根句柄已关」时给出对应的作业失败（见 taskDirHandleFault）。都不是时返回 nil。
func (x *extractor) outsideFault(err error, what string) error {
	if f := taskDirHandleFault(err); f != err {
		return f
	}
	var pe *isolation.TaskPathError
	if errors.As(err, &pe) {
		return fault("%s：%s", what, pe.Error())
	}
	return nil
}

func (x *extractor) file(rel string, hdr *tar.Header, tr *tar.Reader) error {
	f, e := x.dir.CreateNew(x.at(rel), fileMode(hdr.Mode))
	if e != nil {
		if errors.Is(e, fs.ErrExist) {
			return fault("压缩包里的 %s 与已有的东西重名（不允许覆盖）", clipRunes(rel, 120))
		}
		if f := x.outsideFault(e, "解包目录里的 "+clipRunes(rel, 120)); f != nil {
			return f
		}
		return x.hostError("写不出文件 "+clipRunes(rel, 120), e)
	}
	x.created = append(x.created, x.at(rel))
	buf := make([]byte, 256<<10)
	written, e := io.CopyBuffer(f, io.LimitReader(tr, hdr.Size), buf)
	if e == nil {
		e = f.Close()
	} else {
		f.Close()
	}
	if e != nil {
		if written < hdr.Size {
			return fault("压缩包不完整：%s 的内容不够长", clipRunes(rel, 120))
		}
		return x.hostError("写不出文件 "+clipRunes(rel, 120), e)
	}
	x.files++
	return nil
}

// symlink 建一个符号链接：目标只能是解包目录之内的相对路径（按已建出来的链接解析之后仍然在内）。
func (x *extractor) symlink(rel, target string) error {
	bad := func() error {
		return fault("压缩包里的符号链接 %s 指向解包目录之外（%s）", clipRunes(rel, 120), clipRunes(target, 120))
	}
	if target == "" || strings.ContainsRune(target, 0) || strings.Contains(target, "\\") ||
		strings.HasPrefix(target, "/") || windowsDriveRe.MatchString(target) {
		return bad()
	}
	// 目标是相对链接所在的目录写的：先找出这个目录的真实位置（它自己可能经过符号链接），再接上目标解析
	from := path.Dir(rel)
	if from == "." {
		from = ""
	}
	base, e := x.resolve(from)
	if e != nil || escapes(base) {
		return bad()
	}
	where, e := x.resolve(path.Join(base, target))
	if e != nil || escapes(where) {
		return bad()
	}
	if e := x.dir.Symlink(target, x.at(rel)); e != nil {
		if errors.Is(e, fs.ErrExist) {
			return fault("压缩包里的符号链接 %s 与已有的东西重名（不允许覆盖）", clipRunes(rel, 120))
		}
		if f := x.outsideFault(e, "解包目录里的 "+clipRunes(rel, 120)); f != nil {
			return f
		}
		if pathFault(e) {
			return fault("压缩包里的符号链接 %s 在这台工位上建不了：%v", clipRunes(rel, 120), e)
		}
		return Infra(fmt.Sprintf("符号链接 %s 建不出：%v", clipRunes(rel, 120), e))
	}
	x.created = append(x.created, x.at(rel))
	x.links[rel] = target
	return nil
}

// escapes：解析出来的位置跳出了解包目录。
func escapes(p string) bool { return p == ".." || strings.HasPrefix(p, "../") }

// resolve 把解包目录里的一个相对路径按「已经建出来的符号链接」解析成真实位置：从最靠后的已知链接开始替换，
// 直到路径上没有已知链接为止。跳出解包目录或者绕的圈数太多都报错。
func (x *extractor) resolve(p string) (string, error) {
	for hops := 0; len(x.links) > 0; hops++ {
		if hops > maxLinkHops {
			return "", errors.New("符号链接绕圈或者套得太深")
		}
		comps := strings.Split(p, "/")
		replaced := false
		for i := len(comps); i > 0 && !replaced; i-- {
			target, ok := x.links[strings.Join(comps[:i], "/")]
			if !ok {
				continue
			}
			joined := target
			if i > 1 {
				joined = strings.Join(comps[:i-1], "/") + "/" + target
			}
			if i < len(comps) {
				joined += "/" + strings.Join(comps[i:], "/")
			}
			p = path.Clean(joined)
			replaced = true
		}
		if !replaced {
			break
		}
		if escapes(p) {
			return "", errors.New("符号链接指到了解包目录之外")
		}
	}
	if escapes(p) {
		return "", errors.New("符号链接指到了解包目录之外")
	}
	return p, nil
}

// hostError：路径本身在这台工位上不合法（名字太长之类）算包的问题；其余（磁盘满、权限、读写失败）是基础设施错误。
func (x *extractor) hostError(what string, e error) error {
	if pathFault(e) {
		return fault("%s：%v", what, e)
	}
	return Infra(fmt.Sprintf("解包时%s：%v", what, e))
}

// pathFault：路径本身的问题（名字太长、路径段不是目录、不合法）。
func pathFault(e error) bool {
	return errors.Is(e, syscall.ENAMETOOLONG) || errors.Is(e, syscall.ENOTDIR) || errors.Is(e, syscall.EINVAL)
}

// rollback 倒着删掉这次解包建出来的东西（文件、链接，最后是空目录）。
func (x *extractor) rollback() {
	for i := len(x.created) - 1; i >= 0; i-- {
		_ = x.dir.Remove(x.created[i])
	}
	x.created, x.links, x.files = nil, map[string]string{}, 0
}

// fileMode：文件只区分「带不带执行位」，其余权限位与 setuid / setgid / sticky 一律不给。
func fileMode(mode int64) os.FileMode {
	if mode&0o111 != 0 {
		return 0o755
	}
	return 0o644
}

func typeName(t byte) string {
	switch t {
	case tar.TypeLink:
		return "硬链接"
	case tar.TypeChar:
		return "字符设备"
	case tar.TypeBlock:
		return "块设备"
	case tar.TypeFifo:
		return "管道"
	}
	return fmt.Sprintf("类型 0x%02x", t)
}
