// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

// Package isolation：隔离后端的选择与「工作目录」实现。
//
// 工作目录后端：一次性目录 + 清理 + 子进程环境从零开始，没有内核边界，如实登记 workspace / degraded。
// Linux 上另有 bwrap 后端（命名空间 + 用户级 scope + 无网络，见 bwrap.go），自评三件齐备才登记 strong
// （ADR-004：不得虚报）。启动时由 Select 选定后端，登记用的级别来自实测。
package isolation

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/config"
)

// Caps 是 strong 的三件硬条件各自是否成立。
type Caps struct {
	Namespaces      bool `json:"namespaces"`
	CgroupLimits    bool `json:"cgroup_limits"`
	NetworkIsolated bool `json:"network_isolated"`
}

const (
	// Strong：bubblewrap 沙箱，每个任务一个带资源上限的 scope（Linux strong 工位）。
	Strong = "strong"
	// Workspace：没有内核边界，每个任务一个一次性目录。
	Workspace = "workspace"
	// Degraded：按工作目录后端运行，登记为更低的级别（鸿蒙构建的缺省值）。
	Degraded = "degraded"
)

// Rank 让级别可比：strong > workspace > degraded。
func Rank(level string) int {
	switch level {
	case Strong:
		return 2
	case Workspace:
		return 1
	}
	return 0
}

// LevelFor 三件齐备才是 strong，否则取 fallback。
func LevelFor(c Caps, fallback string) string {
	if c.Namespaces && c.CgroupLimits && c.NetworkIsolated {
		return Strong
	}
	return fallback
}

// SandboxWork 是 bwrap 后端把任务目录挂进沙箱的挂载点。
const SandboxWork = "/work"

// TaskDir 是一个任务的一次性目录。同一个目录有两条路径，别混用：
//   - Host：Runner 进程眼里的（读写产物、建子目录、清理都用它）
//   - Guest：任务进程眼里的（交给任务命令的参数、环境变量里的路径只能用它）
//
// 工作目录后端两者相同；bwrap 后端里任务目录挂在沙箱的 /work，宿主路径在沙箱里不存在。
type TaskDir struct {
	TaskID string
	Host   string
	// Guest 为空 = 与 Host 相同
	Guest string

	// 任务目录在宿主侧的根句柄：一次任务里打开一次、用到任务结束（见 Root、CloseRoot）
	rootMu     sync.Mutex
	root       *os.Root
	rootClosed bool
}

// HostPath 是 Runner 进程眼里的 rel（相对任务目录）的绝对路径；rel 越出任务目录返回错误。
func (d *TaskDir) HostPath(rel string) (string, error) {
	return pathUnder(d.Host, rel)
}

// AuxDir 是任务目录**旁边**的辅助目录（<任务目录>.etc）：Runner 自己放东西的地方，两个后端都会在 Prepare 时
// 建好、Cleanup 时一并清掉。它不在任务工作目录里——bwrap 沙箱只挂了任务目录，这里面的文件任务进程看不到；
// 工作目录后端没有内核边界，只是不放在任务目录里（同一个系统用户）。作业日志（ci.actions）写在这里。
func (d *TaskDir) AuxDir() string { return d.Host + ".etc" }

// TaskPath 是任务进程眼里的 rel 的绝对路径；rel 越出任务目录返回错误。
func (d *TaskDir) TaskPath(rel string) (string, error) {
	root := d.Guest
	if root == "" {
		root = d.Host
	}
	return pathUnder(filepath.Clean(root), rel)
}

// pathUnder：root 下的相对路径 → 绝对路径；filepath.Join 会消掉 ".."，所以事后核对没跑出 root。
func pathUnder(root, rel string) (string, error) {
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if abs != root && !strings.HasPrefix(abs, root+string(os.PathSeparator)) {
		return "", fmt.Errorf("路径越界：%s", rel)
	}
	return abs, nil
}

/* ───────── 宿主侧读写任务目录 ─────────
 *
 * 任务目录对作业是可写的：强隔离里它以可写方式挂进沙箱，工作目录后端里作业直接以 Runner 的系统用户操作它，作业可以
 * 在里面放符号链接。Runner 进程在宿主侧按「任务目录里的路径」读写文件时一律经根句柄（os.Root，以任务目录的真实路径
 * 为根）：指向任务目录之外的链接跟不出去，读到的必须是普通文件。不要「先 Lstat 再打开」——检查与使用之间有时间差。
 */

var (
	// ErrTaskDirMoved：任务目录已经不是真实目录（被移走，或者被换成了符号链接）——根句柄打不开，或者打开之后不再经它读写。
	ErrTaskDirMoved = errors.New("task directory is not a real directory")
	// ErrTaskDirClosed：根句柄已经关掉（任务结束、清理任务目录之前），不再经这个任务目录读写。
	ErrTaskDirClosed = errors.New("task directory root handle is closed")
)

// TaskPathError：任务目录里的 Rel 这个相对路径用不了——经符号链接指向了任务目录之外（Escape），或者不是普通文件。
// 这是作业改动任务目录里的内容造成的，按作业失败处理。错误信息里只有任务目录里的相对路径，不带链接目标在宿主机上的路径。
type TaskPathError struct {
	Rel    string // 任务目录里的相对路径（/ 分隔）
	Escape bool
	// Why 另外写明的原因（空 = 不是普通文件）：上级不是目录、没有访问权限这两种也按作业的失败处理，原因各是各的。
	Why string
}

func (e *TaskPathError) Error() string {
	switch {
	case e.Escape:
		return e.Rel + " 指向了任务目录之外"
	case e.Why != "":
		return e.Rel + " " + e.Why
	}
	return e.Rel + " 不是普通文件"
}

// Root 返回任务目录在宿主侧的根句柄。任务层在 Backend.Prepare 之后、作业开始之前就调一次把它打开（那时还没有这个任务
// 的作业进程，目录不会被抢在检查与打开之间换掉），之后整个任务期间复用同一个句柄：句柄钉在打开时的那个目录上，任务目录
// 在任务进行中被移走或者换成符号链接，也不会顺着新出现的链接跟到别处。没有事先打开的（直接调用执行器的测试）第一次用到时
// 再打开，做法相同：先确认任务目录本身是真实目录（Lstat），再按真实路径打开，打开之后核对打开的就是刚才查看的那个目录
// （查看与打开之间目录被换成链接时，打开的会在别处）。
//
// 句柄打开之后任务目录被移走、或者换成了符号链接：不再经它读写（与原先按路径访问时一样），返回 ErrTaskDirMoved。
// 这一步核对只是为了让任务及时按「任务目录被移走」失败，不是安全上的关口——核对完目录又被移走也不要紧，句柄指向的仍是
// 当初那个目录。CloseRoot 之后返回 ErrTaskDirClosed。并发调用是安全的，os.Root 也是。
func (d *TaskDir) Root() (*os.Root, error) {
	d.rootMu.Lock()
	defer d.rootMu.Unlock()
	if d.root != nil {
		return d.root, d.inPlace()
	}
	if d.rootClosed {
		return nil, ErrTaskDirClosed
	}
	fi, err := os.Lstat(d.Host)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrTaskDirMoved
		}
		return nil, err
	}
	if !fi.IsDir() {
		return nil, ErrTaskDirMoved
	}
	real, err := filepath.EvalSymlinks(d.Host)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(real)
	if err != nil {
		return nil, err
	}
	// 打开的是不是刚才查看过的那个目录：查看、解析链接、打开这三步之间目录被换成指向别处的链接时，打开的就在别处了。
	// 不一致就关掉，按任务目录被移走处理。
	if !rootIs(root, fi) {
		_ = root.Close()
		return nil, ErrTaskDirMoved
	}
	d.root = root
	return root, nil
}

// rootIs：root 打开的是不是 fi 这个目录（同一个文件系统对象）。
func rootIs(root *os.Root, fi fs.FileInfo) bool {
	st, err := root.Stat(".")
	return err == nil && os.SameFile(fi, st)
}

// CloseRoot 关掉根句柄。任务结束、清理任务目录之前必须调一次：Windows 上握着目录的句柄时任务目录删不掉。
// 关掉之后不再经这个任务目录读写。关闭时还在进行的读写会照常做完，之后发起的读写得到 ErrTaskDirClosed。
func (d *TaskDir) CloseRoot() {
	d.rootMu.Lock()
	defer d.rootMu.Unlock()
	d.rootClosed = true
	if d.root != nil {
		_ = d.root.Close()
		d.root = nil
	}
}

// OpenFile 以只读方式打开任务目录里的 rel，确认它是普通文件之后交回（用完要关）。
// rel 经符号链接指向任务目录之外、或者不是普通文件时返回 *TaskPathError；文件不在了返回包裹着 fs.ErrNotExist 的错误。
func (d *TaskDir) OpenFile(rel string) (*os.File, error) {
	root, name, err := d.locate(rel)
	if err != nil {
		return nil, err
	}
	f, err := openRegular(root, name)
	if err != nil {
		if errors.Is(err, fs.ErrInvalid) {
			return nil, &TaskPathError{Rel: rel}
		}
		return nil, taskPathFault(rel, err)
	}
	return f, nil
}

// openRegular 以只读、非阻塞的方式打开 root 里的 name，确认它是普通文件之后交回（用完要关）。
// 非阻塞：作业可以把任务目录里的文件换成命名管道，按普通方式打开它的读端会一直等到有写端接上来，Runner 这边的处理没有
// 超时；非阻塞打开立即返回，随后确认它不是普通文件。普通文件上这个标志没有影响。
// 打开了但不是普通文件时返回 fs.ErrInvalid；打开失败的错误原样交回，由调用方归类。
func openRegular(root *os.Root, name string) (*os.File, error) {
	f, err := root.OpenFile(name, os.O_RDONLY|openNonBlock, 0)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err == nil && !st.Mode().IsRegular() {
		err = fs.ErrInvalid
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// OpenRegularFile 在任务目录的根句柄里以只读方式打开 name（相对任务目录，按本机的路径分隔符），确认它是普通文件之后交回
// （用完要关）。Runner 这边按宿主机上的路径找到任务目录里的文件、要从根句柄里读它的地方用它：打开的方式与
// [TaskDir.OpenFile] 相同（非阻塞，命名管道这类不是普通文件的一律不开）。
// 不是普通文件时返回 *TaskPathError；其余失败原样交回，由调用方归类。
func OpenRegularFile(root *os.Root, name string) (*os.File, error) {
	f, err := openRegular(root, name)
	if errors.Is(err, fs.ErrInvalid) {
		return nil, &TaskPathError{Rel: filepath.ToSlash(name)}
	}
	return f, err
}

// ReadFile 读出任务目录里的普通文件 rel（同 OpenFile 的限制）。
func (d *TaskDir) ReadFile(rel string) (data []byte, err error) {
	f, err := d.OpenFile(rel)
	if err != nil {
		return nil, err
	}
	data, err = io.ReadAll(f)
	cerr := f.Close()
	if err == nil {
		err = cerr
	}
	return data, err
}

// WriteFile 往任务目录里写一个新文件 rel：所在的各级目录经根句柄建出来（没有的才建）；rel 上已有的同名项先删掉
// （不存在就不管）——符号链接删掉的是链接本身，跟不出去；非空的目录删不掉，报 *TaskPathError。然后以
// O_CREATE|O_EXCL 新建，不覆盖、不跟随链接。
func (d *TaskDir) WriteFile(rel string, data []byte, perm fs.FileMode) error {
	f, err := d.Create(rel, perm)
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	return cerr
}

// Create 在任务目录里新建文件 rel、打开供写入（用完要关），做法同 WriteFile：先删同名项，再以 O_CREATE|O_EXCL 新建。
// 下载的文件、续做的准备这些要边收边写的用它：先写 .part，写完再用 Rename 换成正式的名字。
func (d *TaskDir) Create(rel string, perm fs.FileMode) (*os.File, error) {
	root, name, err := d.locate(rel)
	if err != nil {
		return nil, err
	}
	if err := root.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		return nil, taskPathFault(rel, err)
	}
	if err := root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, taskPathFault(rel, err)
	}
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return nil, taskPathFault(rel, err)
	}
	return f, nil
}

// CreateNew 在任务目录里新建文件 rel、打开供写入（用完要关）：以 O_CREATE|O_EXCL 新建，上级目录必须已经存在；
// rel 上已经有东西（文件、目录、符号链接，一律不覆盖、不跟随）时返回包裹着 fs.ErrExist 的错误。
// 解包器用它：压缩包里的东西一律新建。
func (d *TaskDir) CreateNew(rel string, perm fs.FileMode) (*os.File, error) {
	root, name, err := d.locate(rel)
	if err != nil {
		return nil, err
	}
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		if pe := escapeFault(rel, err); pe != nil {
			return nil, pe
		}
		return nil, err
	}
	return f, nil
}

// Symlink 在任务目录里建一个符号链接 rel，指向 oldname（相对链接所在的目录写）。rel 上已有东西时返回包裹着 fs.ErrExist 的错误；
// rel 的上级经符号链接指向任务目录之外时不建。
func (d *TaskDir) Symlink(oldname, rel string) error {
	root, name, err := d.locate(rel)
	if err != nil {
		return err
	}
	if err := root.Symlink(oldname, name); err != nil {
		if pe := escapeFault(rel, err); pe != nil {
			return pe
		}
		return err
	}
	return nil
}

// Remove 删掉任务目录里的 rel（文件、符号链接、空目录；不存在时返回包裹着 fs.ErrNotExist 的错误）。
func (d *TaskDir) Remove(rel string) error {
	root, name, err := d.locate(rel)
	if err != nil {
		return err
	}
	return taskPathFault(rel, root.Remove(name))
}

// Rename 把任务目录里的 oldrel 改名为 newrel：两个路径都限定在任务目录之内；newrel 上已有的符号链接被换成
// 改名后的文件（改名不跟随链接），不会写到任务目录之外。
func (d *TaskDir) Rename(oldrel, newrel string) error {
	root, err := d.Root()
	if err != nil {
		return err
	}
	if err := root.Rename(filepath.FromSlash(oldrel), filepath.FromSlash(newrel)); err != nil {
		return taskPathFault(newrel, err)
	}
	return nil
}

// Mkdir 在任务目录里建一个目录 rel（上级必须已经存在）。路径经符号链接指向任务目录之外时返回 *TaskPathError。
func (d *TaskDir) Mkdir(rel string, perm fs.FileMode) error {
	root, name, err := d.locate(rel)
	if err != nil {
		return err
	}
	return taskPathFault(rel, root.Mkdir(name, perm))
}

// Lstat 看任务目录里的 rel 本身（不跟随最后一段的符号链接）。rel 的上级目录经符号链接指向任务目录之外时返回 *TaskPathError。
func (d *TaskDir) Lstat(rel string) (fs.FileInfo, error) {
	root, name, err := d.locate(rel)
	if err != nil {
		return nil, err
	}
	st, err := root.Lstat(name)
	if err != nil {
		return nil, taskPathFault(rel, err)
	}
	return st, nil
}

// MkdirAll 在任务目录里建出目录 rel（连同没有的各级上级目录）。rel 或它的上级经符号链接指向任务目录之外时
// 返回 *TaskPathError。
func (d *TaskDir) MkdirAll(rel string, perm fs.FileMode) error {
	root, name, err := d.locate(rel)
	if err != nil {
		return err
	}
	if err := root.MkdirAll(name, perm); err != nil {
		return taskPathFault(rel, err)
	}
	return nil
}

// inPlace：任务目录还在不在原来的位置上（还是不是一个真实目录）。不在了、成了符号链接 → ErrTaskDirMoved；
// 状态一时读不到（上一级目录不让看，不是因为它不在了）判断不了，按还在处理，之后的读写出错再按出错的原因归类。
// 只看它还是不是一个普通目录，不比对目录的身份：作业把它整个换成另一个真实目录识别不出来。
func (d *TaskDir) inPlace() error {
	fi, err := os.Lstat(d.Host)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return ErrTaskDirMoved
		}
		return nil
	}
	if !fi.IsDir() {
		return ErrTaskDirMoved
	}
	return nil
}

// locate 给出根句柄，以及交给它用的名字（相对任务目录，按本机的路径分隔符）。
func (d *TaskDir) locate(rel string) (*os.Root, string, error) {
	root, err := d.Root()
	if err != nil {
		return nil, "", err
	}
	return root, filepath.FromSlash(rel), nil
}

// pathEscapes 是 os.Root 在路径（经符号链接）跳出根目录时返回的那个错误。os 包没有把它导出：这里向 os.Root 自己要一次
// （对根目录外面的路径做一次 Lstat），之后用 errors.Is 比对。
// 只记住拿到了的那一个：取的时候失败（例如进程的当前目录所在的文件系统读不到了）返回 nil，下次用到再取。要是把失败也记住，
// 之后指向任务目录之外的路径就都认不出来，会按别的原因归类。
var pathEscapesValue atomic.Value // 存 error

func pathEscapes() error {
	if v := pathEscapesValue.Load(); v != nil {
		return v.(error)
	}
	err := probePathEscapes()
	if err != nil {
		pathEscapesValue.CompareAndSwap(nil, err)
	}
	return err
}

// probePathEscapes 取一次（见 askPathEscapes）。做成变量只是为了让测试能换掉它。
var probePathEscapes = askPathEscapes

// askPathEscapes 随便以一个打得开的目录为根，对根目录外面的路径做一次 Lstat。先试进程的当前目录；打不开时（当前目录已经不在了，
// 或者这个用户读不了它）改用临时目录，再不行用根目录。都打不开才返回 nil。
func askPathEscapes() error {
	for _, dir := range []string{".", os.TempDir(), "/"} {
		if err := escapesOf(dir); err != nil {
			return err
		}
	}
	return nil
}

// escapesOf 以 dir 为根取那个错误；dir 打不开时返回 nil。
func escapesOf(dir string) error {
	r, err := os.OpenRoot(dir)
	if err != nil {
		return nil
	}
	defer r.Close()
	_, err = r.Lstat("..")
	var pe *os.PathError
	for errors.As(err, &pe) {
		err = pe.Err
	}
	return err
}

// windowsDirNotEmpty 是 Windows 上「目录非空」的错误码（ERROR_DIR_NOT_EMPTY）。Go 在 Windows 上不把它折成 ENOTEMPTY，
// 要按错误码比对；其余系统上不会出现这个值。
const windowsDirNotEmpty = syscall.Errno(145)

// taskPathFault：根句柄报的是下面几种作业改动任务目录造成的错误时，换成 TaskPathError（作业的失败）——
// 「指向了任务目录之外」；「不是普通文件」（位置上是个目录、非空的目录删不掉、同名项还在、符号链接成环）；上级不是目录；
// 没有访问权限。其余错误（文件不在了、磁盘满）原样交回，由调用方归类。
func taskPathFault(rel string, err error) error {
	if pe := escapeFault(rel, err); pe != nil {
		return pe
	}
	switch {
	// Windows 上「路径里的某一级目录不存在」报的错误同时算作「不是目录」：它是文件不在了，要留给调用方按不存在处理
	case errors.Is(err, syscall.ENOTDIR) && !errors.Is(err, fs.ErrNotExist):
		return &TaskPathError{Rel: rel, Why: "的上级不是目录"}
	case errors.Is(err, fs.ErrPermission):
		return &TaskPathError{Rel: rel, Why: "没有访问权限（通常是作业改了任务目录里的权限）"}
	case errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, windowsDirNotEmpty) ||
		errors.Is(err, syscall.EEXIST) || errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.EISDIR):
		return &TaskPathError{Rel: rel}
	}
	return err
}

// PathFault 把根句柄（以任务目录为根）报的错按 TaskDir 各个方法相同的规则归类：作业改动任务目录造成的（路径经符号链接指向了
// 任务目录之外、不是普通文件、上级不是目录、没有访问权限）换成 *TaskPathError，其余原样交回。
// 直接调用 *os.Root 的方法（FS、RemoveAll 这些）拿到错误的地方用它；TaskDir 自己的方法返回的错误已经归过类，不用再调。
// rel 是出错的路径（相对任务目录），写进说明里。
func PathFault(rel string, err error) error {
	return taskPathFault(rel, err)
}

// escapeFault：路径经符号链接指向了任务目录之外时给出 *TaskPathError，否则 nil。其余错误不归这里管——
// 「已存在」之类要原样留给调用方自己判断的场合（新建文件、不许覆盖）用它。
func escapeFault(rel string, err error) *TaskPathError {
	if pathEscapes() != nil && errors.Is(err, pathEscapes()) {
		return &TaskPathError{Rel: escapePath(err, rel), Escape: true}
	}
	return nil
}

// escapePath 取逃出错误里最里层的那一段路径（相对任务目录；外面还套着 openat / mkdirat 一层的，路径是整条，里层的
// 才是出问题的那一级）；取不到时用 fallback。
func escapePath(err error, fallback string) string {
	var pe *os.PathError
	for errors.As(err, &pe) {
		var inner *os.PathError
		if !errors.As(pe.Err, &inner) {
			if pe.Path != "" {
				return filepath.ToSlash(pe.Path)
			}
			break
		}
		err = pe.Err
	}
	return fallback
}

// RunSpec 是一次子进程执行：命令、相对工作目录、完整的环境变量（不从父进程继承）、超时。
type RunSpec struct {
	Command []string
	Cwd     string
	Env     []string
	Timeout time.Duration
	Stdin   []byte // 给子进程的标准输入（外部执行器用它收任务描述）
	// Output 是可选的合并输出入口。不传（nil）时行为与没有这个字段时完全一样；传了，子进程的 stdout 与 stderr
	// 除了照旧各自进 RunResult 的尾巴之外，还按到达顺序多交一份给它（stream 区分是哪一路）。
	Output OutputSink
	// NoSeal：这一次执行不装作业进程的系统调用过滤。外部执行器的处理程序用它——那是宿主集成的程序，不是作业步骤
	//（它可能要用调试器一类的工具）。作业步骤不要设它。
	NoSeal bool
}

// OutputSink 收子进程某一刻的输出：stream 是 StreamOut（stdout）或 StreamErr（stderr），p 是刚到达的那一段
// 原始字节（用完即弃，要留就得自己拷）。stdout 与 stderr 各有一个协程在抄，所以它会被并发调用。
//
// 这里不返回错误：收不下来的输出丢掉就是了，不能让子进程因此出错——实现自己记下失败、不再收。
// 装着 nil 指针的接口算作没有入口（后端按 Output 为 nil 处理）。
type OutputSink interface {
	WriteOutput(stream string, p []byte)
}

// stream 的取值。
const (
	StreamOut = "out"
	StreamErr = "err"
)

// RunResult 是子进程的结果。
type RunResult struct {
	Code     int
	Signal   string
	TimedOut bool
	Aborted  bool // 父上下文被取消（租约丢失 / 工位关停）
	Duration time.Duration
	Stdout   []byte // 尾部，最多 1MiB
	Stderr   []byte
	// Unsealed：这一次执行本该带着系统调用过滤运行，却没能装上，是照原方式（不过滤）重新启动的；
	// UnsealedReason 说明原因。后端没有配置过滤（或这一次不要求过滤）时两者为零值。
	Unsealed       bool
	UnsealedReason string
}

// Backend 是隔离后端：准备任务目录、在它的隔离环境里运行一步命令、清理，并如实报告自己做得到哪个级别。实现有 bwrap（Linux strong 工位）与 workspace（工作目录后端）两种。
type Backend interface {
	// Kind 是后端名：bwrap 或 workspace。
	Kind() string
	// Level 是如实的隔离级别——注册工位时用它
	Level() string
	// MaxLevel 是这个后端在本机自评能做到的最高级别（与显式往低报无关）
	MaxLevel() string
	// SetLevel 显式指定的级别只能往低报；后端自己决定接不接受
	SetLevel(level string)
	// SetTaskHome 让任务子进程的 HOME 用这个目录（宿主集成的执行器要操作用户真实环境时用）；
	// 空 = 每个任务一次性目录里的 .home / tmp（缺省，任务之间互不可见）
	SetTaskHome(dir string)
	Caps() Caps
	// BaseEnv 给子进程的基础环境变量（PATH 等），执行器在其上叠加作业自己的 env
	BaseEnv() []string
	Prepare(taskID string) (*TaskDir, error)
	Run(ctx context.Context, dir *TaskDir, spec RunSpec) (*RunResult, error)
	// Cleanup 清理一次性目录；返回是否确实清干净了
	Cleanup(dir *TaskDir) bool
	// Evidence 是这个任务的隔离证据（随最后一次进度上报进审计链）；没有就返回空
	Evidence(dir *TaskDir) map[string]string
	// SelfCheck 启动时自评
	SelfCheck(ctx context.Context) (Caps, map[string]string, error)
}

// Assessment 是启动时选定后端那一次自评的结果（self-check / 日志用）。
type Assessment struct {
	Backend string            `json:"backend"`
	Level   string            `json:"isolation_level"`
	Caps    Caps              `json:"caps"`
	Detail  map[string]string `json:"checks,omitempty"`
	// Notes 是降级过程中的人话说明（没有降级就是空）
	Notes []string `json:"notes,omitempty"`
}

// SelectOptions 是选后端需要的配置。
type SelectOptions struct {
	WorkRoot      string
	BasePath      string
	Isolation     string // auto | strong | workspace | degraded
	PlatformLevel string // 平台默认级别（config.DefaultIsolation）
	Limits        config.Limits
	// 下面两个只给测试换路径；空 = /usr/bin/bwrap、/usr/bin/systemd-run
	BwrapPath      string
	SystemdRunPath string
	// SealProgram 是 ohpcd-runner 自己的可执行文件路径：给了它，工作目录后端启动的每个作业步骤就先经
	// `ohpcd-runner seal` 装上系统调用过滤（见 internal/seal）。空 = 不装（直接构造后端的测试默认如此）。
	SealProgram string
	// NoSeal：OHPCD_RUNNER_NO_SEAL=1，完全不装过滤（给了 SealProgram 也不装）。
	NoSeal bool
	// WorkspaceOnly：只用工作目录后端，不去试 bwrap 后端。GitHub 任务来源没有指定隔离级别时用它：作业步骤要联网，
	// bwrap 后端里没有网络；登记的级别是工作目录后端在这个平台上如实达到的级别。显式指定的级别高于它时同样报配置错误。
	WorkspaceOnly bool
}
