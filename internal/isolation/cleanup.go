// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

package isolation

// 任务目录的清理与它的结果（PROTOCOL §3.25）。
//
// 清理一个任务 = 删掉任务目录与旁边的辅助目录。删不掉时这里给出原因（哪个路径还在、系统报了什么错），
// 任务层据此快速重试、把原因写进最后一次进度上报；重试之后仍然删不掉的，由 Runner 记下来隔一段时间再清。
// 原因里只有本机的路径与系统的错误文字，不含凭据。
//
// 删不掉的一个常见来由是作业自己：它可以把任务目录里的目录改成属主（也就是运行 Runner 的用户）自己也读不了的样子，
// 或者（Windows 上）改成不让本用户删除。所以删了之后那一项还在时，先把权限补回来再删一次（restoreOwnerAccess）。
// 补了权限仍然删不掉的，隔几轮再清之后由 Runner 改名挪到一边（SetAside），不再占着任务目录的名字。

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// CleanupOutcome 是清理一个任务目录的结果。
type CleanupOutcome struct {
	// Cleaned：任务目录与辅助目录都不在了。
	Cleaned bool
	// Problem 是没清干净时的说明：哪些路径还在、删除它们时报了什么错。清干净了是空串。
	Problem string
}

// problemCleaner 是 Cleanup 之外另给出没清干净原因的后端（两个内置后端都实现）。只实现 Backend 的后端
// 由 Clean 自己核对路径、补上原因。
type problemCleaner interface {
	CleanupWithProblem(dir *TaskDir) (bool, string)
}

// Clean 用后端清理任务目录，并说明结果。后端自己的 Cleanup 只回答「清干净了没有」，这里另外给出没清干净的原因。
func Clean(b Backend, dir *TaskDir) CleanupOutcome {
	if p, ok := b.(problemCleaner); ok {
		cleaned, problem := p.CleanupWithProblem(dir)
		return CleanupOutcome{Cleaned: cleaned, Problem: problem}
	}
	if b.Cleanup(dir) {
		return CleanupOutcome{Cleaned: true}
	}
	return CleanupOutcome{Problem: remainingProblem(dir.Host, dir.AuxDir())}
}

// removeTaskDirs 删除任务目录与辅助目录（两个后端共用的那一步）：都删掉了返回 true；否则返回 false 与原因。
// 原因按路径逐个写：删除它时系统报的错；没有报错却仍然在的，只写路径。
func removeTaskDirs(paths ...string) (bool, string) {
	var left []string
	for _, p := range paths {
		if err := removeTree(p); err != nil {
			left = append(left, p+reasonOf(err))
		}
	}
	if len(left) == 0 {
		return true, ""
	}
	return false, strings.Join(left, "；")
}

// remainingProblem：后端只回答「没清干净」时，按路径核对哪些还在，写成原因。
func remainingProblem(paths ...string) string {
	var left []string
	for _, p := range paths {
		if !gone(p) {
			left = append(left, p+"：删除之后仍然存在")
		}
	}
	if len(left) == 0 {
		// 两个路径都不在了却报没清干净：原因不明，如实说
		return "后端报告没有清理干净，但任务目录与辅助目录都已不在"
	}
	return strings.Join(left, "；")
}

// gone：路径已经不存在。读不到它的状态（不是因为它不在了）按「还在」算。
func gone(p string) bool {
	_, err := os.Lstat(p)
	return errors.Is(err, fs.ErrNotExist)
}

// reasonOf 把删除时的错误写成原因里的一段；没有错误时是空串。
func reasonOf(err error) string {
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return "：删除之后仍然存在"
	}
	return "：" + err.Error()
}

// removeTree 删掉一项（任务目录、辅助目录，或启动清扫留下的项），返回 os.RemoveAll 报的错误；删掉了、或者本来就不在时是 nil。
// 删了之后它还在时，先把里面的权限补回来（restoreOwnerAccess）再删一次。写成变量只是为了让测试能替换。
var removeTree = func(p string) error {
	err := os.RemoveAll(p)
	if gone(p) {
		return nil
	}
	if restoreOwnerAccess(p) {
		err = os.RemoveAll(p)
		if gone(p) {
			return nil
		}
	}
	return err
}

// restoreOwnerAccess 让删不掉的一项可以接着删：类 Unix 上给它之下各层目录（含它自己）补上属主的读写执行权限——作业可以把
// 目录改成 000，属主自己也列不出里面的内容，也就删不掉带内容的它；Windows 上把它之下各项的权限恢复成从上级继承来的
// （resetACLs）。只改权限，不删、不改名，不顺着符号链接走；改不了的项略过，不当作错误。返回是否做过补救——补救之后删不删得掉，
// 由调用方再看。
func restoreOwnerAccess(p string) bool {
	if runtime.GOOS == "windows" {
		return resetACLs(p)
	}
	changed := false
	_ = filepath.WalkDir(p, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.Mode().Perm()&0o700 == 0o700 {
			return nil
		}
		// 先补再往下走：目录本身读不了的话，遍历走不进它
		if os.Chmod(path, info.Mode().Perm()|0o700) == nil {
			changed = true
		}
		return nil
	})
	return changed
}

// SetAsidePrefix 是「搁到一边」的项的名字前缀。删不掉的任务目录隔几轮再清仍然删不掉时，Runner 把它改名成以它开头的名字
// （leftover-<UTC 时间>-<原名>），不再占着任务目录的名字，工位据此恢复接任务。它本身还留在盘上、占着磁盘，Runner 不再把它
// 记进名单：之后只有下一次启动的清扫会顺手再删一次（SweepStale），删不掉也不影响接任务；确认里面没有要留的东西之后可以手动删除。
// 它不以 task- 开头：清扫不会把它当成任务目录，同号任务重试时也不会复用它。
const SetAsidePrefix = "leftover-"

// SetAside 把一项删不掉的任务目录（或辅助目录）改名挪到一边：改成同一个目录里 leftover-<UTC 时间>-<原名>，返回新路径。
// 已经挪过的原样返回；本来就不在的返回空串与 nil。改名失败时返回错误，原来的名字与内容都不动。
func SetAside(path string) (string, error) {
	if gone(path) {
		return "", nil
	}
	base := filepath.Base(path)
	if strings.HasPrefix(base, SetAsidePrefix) {
		return path, nil
	}
	stem := filepath.Join(filepath.Dir(path), SetAsidePrefix+time.Now().UTC().Format("20060102T150405")+"Z-"+base)
	target := stem
	for i := 2; !gone(target); i++ {
		target = fmt.Sprintf("%s-%d", stem, i)
	}
	if err := os.Rename(path, target); err != nil {
		return "", err
	}
	return target, nil
}

// SweepLeft 是启动清扫时没清掉的一项（SweepResult.Failed）：工作目录里一项以 task- 开头的任务目录或辅助目录，
// 以及没清掉的原因。
type SweepLeft struct {
	Path    string
	Problem string
}

// RemoveStale 再清一次启动清扫留下的项（SweepLeft.Path）：删除它，删不掉、或者删了之后它仍然在时返回错误。
// 只按给出的路径删，不顺着符号链接走（os.RemoveAll 删除链接本身）；删了之后它还在时先补权限再删一次（removeTree）。
func RemoveStale(path string) error {
	if err := removeTree(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if !gone(path) {
		return fmt.Errorf("删除之后仍然存在：%s", path)
	}
	return nil
}
