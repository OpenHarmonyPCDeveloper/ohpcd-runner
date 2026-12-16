// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

// hashFiles 的宿主实现（说明第 8 节）：在任务的工作目录（Runner 进程这一侧的路径）里按 glob 找文件，算一份结果确定的摘要。
// 引擎包本身不读文件——它把每个参数转成文本交过来，找文件与算摘要都在这里。
//
// 规则（与 PROTOCOL §3.13「hashFiles」一节一致）：
//   - 模式相对于搜索根目录：* 匹配一段里任意一串字符（不含 /），? 匹配一个字符，[abc] / [a-z] / [!abc] 匹配一个字符，
//     {a,b} 是几种写法任选其一；开头的 ./ 可以省略。单独占一段的 ** 匹配任意多层目录（也可以是零层）；
//     与别的字符写在同一段里的 ** 只是普通的 *。
//   - 只算普通文件，目录不算；不进入任何名叫 .git 的目录，也不进入 Runner 自己的目录 .ohpcd-ci（步骤脚本、结果文件、
//     事件文件这些不是构建输入；上游 Runner 的这些文件都在工作目录之外）。
//   - 缺省不跟随符号链接（符号链接的文件与目录都跳过）；带 --follow-symbolic-links 时跟随，但目标在任务目录之内才算。
//   - 按相对路径（/ 分隔）的字节顺序排序后，每个文件算一次内容的 SHA-256，把这些 32 字节依次喂给外层的 SHA-256，
//     结果是外层摘要的 64 位十六进制文本。没有匹配的文件就是空串。
//   - 整个计算限时 120 秒；超时、读不了都算求值出错。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
)

const (
	// hashFilesTimeout 是一次 hashFiles() 计算的时间上限
	hashFilesTimeout = 120 * time.Second
	// hashFilesChunk 是算摘要时一次读多少字节
	hashFilesChunk = 1 << 20
	// hashFilesMaxBraces 是 {a,b} 展开之后的写法数上限（防 {1..9}{1..9}{1..9}… 这种写法把内存撑爆）
	hashFilesMaxBraces = 1000
)

var errHashFilesTimeout = fmt.Errorf("hashFiles() 超过 %d 秒没有算完", int(hashFilesTimeout/time.Second))

// hashFilesAfterWalk 只给测试用：找完文件、读文件之前被调用一次（模拟这期间任务里的代码改动了目录）
var hashFilesAfterWalk func()

// hashFilesDir 是 hashFilesRoot 按路径打开任务目录的写法，只给测试用：执行器走的是 hashFilesHost，用任务期间一直握着的那个根句柄。
func hashFilesDir(ctx context.Context, root, taskDir string, patterns []string, follow bool) (string, error) {
	taskReal, err := filepath.EvalSymlinks(taskDir)
	if err != nil {
		return "", errors.New("hashFiles() 找不到任务目录：" + osReason(err))
	}
	taskRoot, err := os.OpenRoot(taskReal)
	if err != nil {
		return "", errors.New("hashFiles() 打不开任务目录：" + osReason(err))
	}
	defer taskRoot.Close()
	return hashFilesRoot(ctx, root, taskRoot, patterns, follow)
}

// hashFilesRoot 是 hashFiles() 的宿主能力。root 是搜索根目录（任务的工作目录在 Runner 进程这一侧的路径），
// taskRoot 是任务目录的根句柄（任务期间一直是同一个，见 isolation.TaskDir.Root）：跟随符号链接时，目标必须在任务目录里面
// 才算，读文件也一律从它打开。ctx 被取消（工位取消、中止）时计算中断。没有模式、没有匹配的文件都返回空串。
func hashFilesRoot(ctx context.Context, root string, taskRoot *os.Root, patterns []string, follow bool) (string, error) {
	if len(patterns) == 0 {
		return "", nil
	}
	matcher, ok := compileHashPatterns(patterns)
	if !ok {
		return "", nil // 没有一条能用来匹配的模式（越出根目录的写法）
	}
	// 任务目录与搜索根目录都按真实路径走（它们自己也可能在符号链接后面）：根句柄是按任务目录的真实路径打开的
	taskReal := taskRoot.Name()
	rootReal, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", errors.New("hashFiles() 读不了目录（.）：" + osReason(err))
	}
	if !hashInside(taskReal, rootReal) {
		return "", errors.New("hashFiles() 的工作目录不在任务目录里")
	}
	w := &hashWalker{follow: follow, deadline: time.Now().Add(hashFilesTimeout),
		taskDir: taskReal, runnerDir: filepath.Join(taskReal, actionsRunnerDir)} // Runner 自己的目录：不进去
	if follow {
		// 走的都是真实路径：正在走的目录记下来，链接的目标指回其中之一就是成环
		w.chain = []string{rootReal}
	}
	// 相对搜索根目录的路径 → 相对任务目录的路径（读文件时从任务目录里打开）
	matched := map[string]string{}
	err = w.walk(ctx, rootReal, "", func(rel, file string) error {
		if !matcher.match(rel) {
			return nil
		}
		name, err := filepath.Rel(taskReal, file)
		if err != nil || !hashInside(taskReal, file) {
			return fmt.Errorf("hashFiles() 找到的文件不在任务目录里（%s）", displayRel(rel))
		}
		matched[rel] = filepath.ToSlash(name)
		return nil
	})
	if err != nil {
		return "", err
	}
	if hashFilesAfterWalk != nil {
		hashFilesAfterWalk()
	}
	if len(matched) == 0 {
		return "", nil
	}
	files := make([]string, 0, len(matched))
	for rel := range matched {
		files = append(files, rel)
	}
	sort.Strings(files)
	outer := sha256.New()
	for _, rel := range files {
		if err := w.tick(ctx); err != nil {
			return "", err
		}
		if err := hashFileContent(taskRoot, matched[rel], outer); err != nil {
			return "", fmt.Errorf("hashFiles() 读文件失败（%s）：%w", rel, err)
		}
	}
	return hex.EncodeToString(outer.Sum(nil)), nil
}

// hashFileContent 把任务目录里 name 这个文件的内容的 SHA-256（32 字节）写进 outer。
// 从 taskRoot（任务目录）里打开：name 是相对任务目录的路径。打开的方式与任务目录里的其它读取相同（非阻塞，确认是普通文件）。
func hashFileContent(taskRoot *os.Root, name string, outer io.Writer) error {
	f, err := isolation.OpenRegularFile(taskRoot, name)
	if err != nil {
		var pe *isolation.TaskPathError
		if errors.As(err, &pe) && !pe.Escape {
			// 找的时候是普通文件、读的时候已经不是了（被换成了命名管道、目录）：不算
			return nil
		}
		return err
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, hashFilesChunk)
	for {
		n, err := f.Read(buf)
		if n > 0 {
			h.Write(buf[:n])
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
	}
	_, err = outer.Write(h.Sum(nil))
	return err
}

/* ───────── 找文件 ───────── */

// hashWalker 从搜索根目录往下走，把每个普通文件交给 visit（相对路径用 / 分隔）。
type hashWalker struct {
	follow    bool
	taskDir   string // 跟随符号链接时目标必须在这个目录里（真实路径）
	runnerDir string // Runner 自己的目录（任务目录下的 .ohpcd-ci）：不进去
	deadline  time.Time
	// chain 是跟随符号链接时正在走的那些目录（真实路径，从搜索根目录到当前目录）：链接的目标指回其中之一就是成环，不再进去
	chain []string
}

func (w *hashWalker) tick(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if time.Now().After(w.deadline) {
		return errHashFilesTimeout
	}
	return nil
}

func (w *hashWalker) walk(ctx context.Context, dir, rel string, visit func(rel, file string) error) error {
	if err := w.tick(ctx); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("hashFiles() 读不了目录（%s）：%s", displayRel(rel), osReason(err))
	}
	for _, e := range entries {
		name := e.Name()
		sub := name
		if rel != "" {
			sub = rel + "/" + name
		}
		full := filepath.Join(dir, name)
		switch {
		case e.Type()&fs.ModeSymlink != 0:
			if !w.follow || name == ".git" {
				continue // 缺省不跟随符号链接；.git 无论是不是符号链接都不进去
			}
			target, err := filepath.EvalSymlinks(full)
			if err != nil || !hashInside(w.taskDir, target) {
				continue // 断掉的链接、指到任务目录外面的链接：都不算
			}
			info, err := os.Stat(target)
			if err != nil {
				continue
			}
			switch {
			case info.IsDir():
				if slices.Contains(w.chain, target) {
					continue // 指回了正在走的目录：成环
				}
				w.chain = append(w.chain, target)
				err = w.walk(ctx, target, sub, visit)
				w.chain = w.chain[:len(w.chain)-1]
			case info.Mode().IsRegular():
				err = visit(sub, target)
			}
			if err != nil {
				return err
			}
		case e.IsDir():
			if name == ".git" || full == w.runnerDir {
				continue // 版本库内部、Runner 自己的目录：都不是构建输入
			}
			if err := w.walk(ctx, full, sub, visit); err != nil {
				return err
			}
		case e.Type().IsRegular():
			if err := visit(sub, full); err != nil {
				return err
			}
		}
	}
	return nil
}

// hashInside 报告 target（真实路径）是不是 dir 本身或者它里面的路径。
func hashInside(dir, target string) bool {
	if dir == "" || target == "" {
		return false
	}
	target = filepath.Clean(target)
	return target == dir || strings.HasPrefix(target, dir+string(os.PathSeparator))
}

func displayRel(rel string) string {
	if rel == "" {
		return "."
	}
	return rel
}

// osReason 是系统错误的简短原因，不带路径。os 按宿主机上的路径读写时，报的错（os.PathError）文本里有那个路径；hashFiles()
// 的说明是交给作业看的（求值出错的原因），里面只写任务目录里的相对路径和最里层的原因。
func osReason(err error) string {
	var pe *os.PathError
	for errors.As(err, &pe) {
		err = pe.Err
	}
	return err.Error()
}

/* ───────── 模式 ───────── */

// hashPatterns 是一组模式编译之后的形式：每条模式拆成若干段，单独成段的 "**" 匹配任意多层目录。
type hashPatterns [][]string

// compileHashPatterns 把每条模式展开 {a,b}、拆段。返回 false = 没有一条能用的模式。
func compileHashPatterns(patterns []string) (hashPatterns, bool) {
	var out hashPatterns
	for _, raw := range patterns {
		for _, p := range expandHashBraces(raw) {
			var segs []string
			escaped := false
			for _, seg := range strings.Split(p, "/") {
				switch seg {
				case "", ".":
					// 开头的 ./、多余的 / 都不要
				case "..":
					escaped = true // 越出根目录的写法：这条模式不匹配任何文件
				default:
					segs = append(segs, seg)
				}
				if escaped {
					break
				}
			}
			// 绝对路径（以 / 开头）同样不在根目录里
			if escaped || strings.HasPrefix(p, "/") || strings.ContainsRune(p, 0) || len(segs) == 0 {
				continue
			}
			out = append(out, segs)
		}
	}
	return out, len(out) > 0
}

// expandHashBraces 把模式里的 {a,b} 展开成几种写法（可以嵌套）；没有闭合的 { 按字面留着。
func expandHashBraces(pattern string) []string {
	open := strings.IndexByte(pattern, '{')
	if open < 0 {
		return []string{pattern}
	}
	depth, end := 0, -1
	for i := open; i < len(pattern); i++ {
		switch pattern[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				end = i
			}
		}
		if end >= 0 {
			break
		}
	}
	if end < 0 {
		return []string{pattern}
	}
	var alts []string
	depth, start := 0, open+1
	for i := open + 1; i < end; i++ {
		switch pattern[i] {
		case '{':
			depth++
		case '}':
			depth--
		case ',':
			if depth == 0 {
				alts = append(alts, pattern[start:i])
				start = i + 1
			}
		}
	}
	alts = append(alts, pattern[start:end])
	var out []string
	for _, alt := range alts {
		out = append(out, expandHashBraces(pattern[:open]+alt+pattern[end+1:])...)
		if len(out) > hashFilesMaxBraces {
			return out[:hashFilesMaxBraces]
		}
	}
	return out
}

// match 报告相对路径 rel（/ 分隔）是不是匹配任何一条模式。
func (ps hashPatterns) match(rel string) bool {
	segs := strings.Split(rel, "/")
	for _, pat := range ps {
		if hashSegmentsMatch(pat, segs) {
			return true
		}
	}
	return false
}

// hashSegmentsMatch：模式与路径都是按 / 拆好的段。模式里单独成段的 "**" 吃掉零到多段。
func hashSegmentsMatch(pat, segs []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			for i := 0; i <= len(segs); i++ {
				if hashSegmentsMatch(pat[1:], segs[i:]) {
					return true
				}
			}
			return false
		}
		if len(segs) == 0 || !hashSegmentMatch(pat[0], segs[0]) {
			return false
		}
		pat, segs = pat[1:], segs[1:]
	}
	return len(segs) == 0
}

// hashSegmentMatch 报告一段文件名是否匹配一段模式：* 是一串任意字符，? 是一个字符，[abc] / [a-z] / [!abc] 是一个字符，
// 其余照字面（区分大小写）。与别的字符同在一段里的 ** 按普通的 * 处理。
func hashSegmentMatch(pattern, name string) bool {
	p, n := []rune(pattern), []rune(name)
	var match func(pi, ni int) bool
	match = func(pi, ni int) bool {
		for pi < len(p) {
			switch c := p[pi]; c {
			case '*':
				for pi < len(p) && p[pi] == '*' {
					pi++
				}
				if pi == len(p) {
					return true
				}
				for i := ni; i <= len(n); i++ {
					if match(pi, i) {
						return true
					}
				}
				return false
			case '?':
				if ni == len(n) {
					return false
				}
				pi, ni = pi+1, ni+1
			case '[':
				width, ok := hashClassMatch(p, ni, n)
				if !ok {
					return false
				}
				pi, ni = pi+width, ni+1
			default:
				if ni == len(n) || n[ni] != c {
					return false
				}
				pi, ni = pi+1, ni+1
			}
		}
		return ni == len(n)
	}
	return match(0, 0)
}

// hashClassMatch：p 以 "[" 开头，判断 name[ni] 是否匹配这个字符组。返回字符组在模式里的长度与是否匹配；
// 没有闭合的 ] 时长度为 0（按不匹配处理）。! 或 ^ 开头表示取反；a-z 是范围；紧跟在 [ （或 ! / ^）后面的 ] 是普通的 ]。
func hashClassMatch(p []rune, ni int, name []rune) (int, bool) {
	if ni >= len(name) {
		return 0, false
	}
	i := 1
	negate := false
	if i < len(p) && (p[i] == '!' || p[i] == '^') {
		negate, i = true, i+1
	}
	matched, first := false, true
	for i < len(p) && (first || p[i] != ']') {
		first = false
		lo, hi := p[i], p[i]
		if i+2 < len(p) && p[i+1] == '-' && p[i+2] != ']' {
			hi, i = p[i+2], i+3
		} else {
			i++
		}
		if lo <= name[ni] && name[ni] <= hi {
			matched = true
		}
	}
	if i >= len(p) {
		return 0, false
	}
	return i + 1, matched != negate
}
