// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
)

/* ───────── 问题匹配器 ───────── */

// 问题匹配器（PROTOCOL §3.13「工作流命令」的 add-matcher / remove-matcher），做法同 actions/runner 的
// IssueMatcher 与 OutputManager：
//
//	::add-matcher::<文件>              登记。之后这个作业的输出逐行拿它的正则去比对：命中了，这一行在日志里换成一行提示
//	                                  （##[error] / ##[warning] / ##[notice] + 去掉终端颜色码的原行），原行不再另写
//	::remove-matcher::owner=<名字>     移除；也可以 ::remove-matcher::<文件>，按文件里的 owner 移除
//
// 登记在整个作业上（后面的步骤继续生效）；新登记的排在前面（先比对），同名（不分大小写）的旧匹配器被顶掉。
//
// 与 GitHub 不同的地方（有意）：
//   - 命中的文件在工作目录里时写成相对工作目录的路径，其余的不带上 Runner 这边的绝对路径（GitHub 补成绝对路径，
//     存在且在仓库里才改成相对路径）；每个作业记下的注解有上限（见 ciactions_annotation.go）
//   - 匹配器文件只能在工作目录里（GitHub 也接受任意绝对路径）；一个文件至多 maxMatcherFile 字节，一个作业同时
//     登记的匹配器至多 maxMatchers 个；超过 maxCommandLine 的超长输出行不做匹配（这类行本来也不当命令处理）
//   - 正则是 Go 的 RE2：不支持前瞻、后顾、反向引用，写了的登记时报错（这一步因此失败）。RE2 没有回溯，不会像
//     .NET 的正则那样超时，所以没有「超时重试、多次超时后移除匹配器」那一段

const (
	maxMatcherFile = 256 << 10 // 一个匹配器文件至多这么大（自定）
	maxMatchers    = 64        // 一个作业同时登记的匹配器至多这么多个（自定）
)

// 提示的三种级别（提示行写成 ##[级别]）
const (
	issueError   = "error"
	issueWarning = "warning"
	issueNotice  = "notice"
)

// ansiColorRe 是终端颜色码（同 actions/runner 的 _colorCodeRegex）：比对之前先去掉，提示行里也不带。
var ansiColorRe = regexp.MustCompile("\x1b\\[[0-9;]*m?")

/* ───────── 定义文件 ───────── */

// matcherFileConfig 是匹配器文件的 JSON 形状：problemMatcher 是一个数组，每项是一个匹配器。
// 捕获组的序号（file、line、column、severity、code、message、fromPath）没写的是 nil。
type matcherFileConfig struct {
	Matchers []*matcherFileItem `json:"problemMatcher"`
}

type matcherFileItem struct {
	Owner    string             `json:"owner"`
	Severity string             `json:"severity"`
	Pattern  []*patternFileItem `json:"pattern"`
	FromPath string             `json:"fromPath"`
}

type patternFileItem struct {
	Regexp   string `json:"regexp"`
	File     *int   `json:"file"`
	Line     *int   `json:"line"`
	Column   *int   `json:"column"`
	Severity *int   `json:"severity"`
	Code     *int   `json:"code"`
	Message  *int   `json:"message"`
	FromPath *int   `json:"fromPath"`
	Loop     bool   `json:"loop"`
}

// parseMatchers 解析一个匹配器文件。validate 时另外校验，规则与报错文字同 actions/runner 的
// IssueMatchersConfig.Validate：owner 必填；缺省级别只能是 error / warning / notice；至少一个 pattern；
// loop 只能写在多行匹配器的最后一个 pattern 上，而且那一个必须设 message；同一个属性不能设两次，捕获组序号不能
// 超出正则的分组数；至少一个 pattern 设 message；一个文件里 owner 不能重复（不分大小写）。
// 按 owner 移除时只认 owner，不校验（同 actions/runner）。problem 非空 = 文件有问题。
func parseMatchers(data []byte, validate bool) (matchers []issueMatcher, problem string) {
	var file matcherFileConfig
	if err := json.Unmarshal(bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF}), &file); err != nil {
		return nil, "匹配器文件读不懂（不是合法的 JSON，或者结构与匹配器定义不符）：" + clipRunes(err.Error(), 300)
	}
	if !validate {
		for _, item := range file.Matchers {
			if item != nil && item.Owner != "" {
				matchers = append(matchers, issueMatcher{owner: item.Owner})
			}
		}
		return matchers, ""
	}
	seen := map[string]bool{}
	for _, item := range file.Matchers {
		if item == nil {
			return nil, "匹配器文件里有一项是空的"
		}
		m, problem := item.compile()
		if problem != "" {
			return nil, problem
		}
		if seen[strings.ToLower(m.owner)] {
			return nil, fmt.Sprintf("Duplicate owner name '%s'", m.owner)
		}
		seen[strings.ToLower(m.owner)] = true
		matchers = append(matchers, m)
	}
	return matchers, ""
}

// compile 把定义里的一个匹配器变成能用的：正则都编译出来，属性逐个校验。
func (item *matcherFileItem) compile() (issueMatcher, string) {
	if item.Owner == "" {
		return issueMatcher{}, "Owner must not be empty"
	}
	switch strings.ToUpper(item.Severity) {
	case "", "ERROR", "WARNING", "NOTICE":
	default:
		return issueMatcher{}, fmt.Sprintf("Matcher '%s' contains unexpected default severity '%s'", item.Owner, item.Severity)
	}
	if len(item.Pattern) == 0 {
		return issueMatcher{}, fmt.Sprintf("Matcher '%s' does not contain any patterns", item.Owner)
	}
	m := issueMatcher{owner: item.Owner, severity: item.Severity, fromPath: item.FromPath,
		state: make([]*issueMatch, len(item.Pattern)-1)}
	set, hasMessage := map[string]bool{}, false
	for i, p := range item.Pattern {
		if p == nil {
			return issueMatcher{}, fmt.Sprintf("Matcher '%s'：第 %d 个 pattern 是空的", item.Owner, i+1)
		}
		first, last := i == 0, i == len(item.Pattern)-1
		if p.Loop && (first || !last) {
			return issueMatcher{}, "Only the last pattern in a multiline matcher may set 'loop'"
		}
		if p.Loop && p.Message == nil {
			return issueMatcher{}, "The 'loop' pattern must set 'message'"
		}
		re, err := regexp.Compile(p.Regexp)
		if err != nil {
			return issueMatcher{}, fmt.Sprintf("Matcher '%s'：第 %d 个正则在这里用不了（这里是 Go 的正则，不支持前瞻、后顾、反向引用）：%s",
				item.Owner, i+1, clipRunes(err.Error(), 200))
		}
		compiled := issuePattern{re: re, file: p.File, line: p.Line, column: p.Column, severity: p.Severity,
			code: p.Code, message: p.Message, fromPath: p.FromPath, loop: p.Loop}
		for _, prop := range compiled.properties() {
			if prop.index == nil {
				continue
			}
			if set[prop.name] {
				return issueMatcher{}, fmt.Sprintf("The property '%s' is set twice", prop.name)
			}
			// 捕获组从 0 数起（0 是整个匹配），至多到正则的分组数
			if *prop.index < 0 || *prop.index > re.NumSubexp() {
				return issueMatcher{}, fmt.Sprintf("The property '%s' is set to %d which is out of range", prop.name, *prop.index)
			}
			set[prop.name] = true
			hasMessage = hasMessage || prop.name == "message"
		}
		m.patterns = append(m.patterns, compiled)
	}
	if !hasMessage {
		return issueMatcher{}, "At least one pattern must set 'message'"
	}
	return m, ""
}

/* ───────── 比对 ───────── */

// issuePattern 是匹配器里的一个正则，以及从它的第几个捕获组取哪个属性。
type issuePattern struct {
	re                                                    *regexp.Regexp
	file, line, column, severity, code, message, fromPath *int
	loop                                                  bool
}

type issueProperty struct {
	name  string
	index *int
}

func (p *issuePattern) properties() []issueProperty {
	return []issueProperty{{"file", p.file}, {"line", p.line}, {"column", p.column}, {"severity", p.severity},
		{"code", p.code}, {"message", p.message}, {"fromPath", p.fromPath}}
}

// issueMatch 是一次匹配取到的值：没取到的属性是 nil；取到了但内容是空的，是指向空串的指针（同 actions/runner 里
// null 与 "" 的区别——多行匹配器里，前一个 pattern 取到的空值也算数）。
type issueMatch struct {
	file, line, column, severity, code, message, fromPath *string
}

// newIssueMatch 取值：先取进行中的那次匹配（多行匹配器前面几个 pattern）取到的，没有才取这一次正则分组的。
// 级别、取相对路径的起点没取到时用匹配器的缺省值——只有出结果的那一次才补（进行中的匹配不补，同 actions/runner）。
func newIssueMatch(running *issueMatch, p *issuePattern, groups []string, defaultSeverity, defaultFromPath string) *issueMatch {
	if running == nil {
		running = &issueMatch{}
	}
	group := func(index *int) *string {
		if index == nil || *index >= len(groups) {
			return nil
		}
		s := groups[*index]
		return &s
	}
	pick := func(fromRunning, now *string) *string {
		if fromRunning != nil {
			return fromRunning
		}
		return now
	}
	m := &issueMatch{
		file:     pick(running.file, group(p.file)),
		line:     pick(running.line, group(p.line)),
		column:   pick(running.column, group(p.column)),
		severity: pick(running.severity, group(p.severity)),
		code:     pick(running.code, group(p.code)),
		message:  pick(running.message, group(p.message)),
		fromPath: pick(running.fromPath, group(p.fromPath)),
	}
	if (m.severity == nil || *m.severity == "") && defaultSeverity != "" {
		m.severity = &defaultSeverity
	}
	if (m.fromPath == nil || *m.fromPath == "") && defaultFromPath != "" {
		m.fromPath = &defaultFromPath
	}
	return m
}

// level 是这个命中写成哪一级提示。说明是空白的、或者级别不是 error / warning / notice 的，返回空串：
// 这一行照普通输出走（同 actions/runner 的 ConvertToIssue 返回空）。
func (m *issueMatch) level() string {
	if m.message == nil || strings.TrimSpace(*m.message) == "" {
		return ""
	}
	severity := ""
	if m.severity != nil {
		severity = *m.severity
	}
	switch {
	case severity == "" || strings.EqualFold(severity, issueError):
		return issueError
	case strings.EqualFold(severity, issueWarning):
		return issueWarning
	case strings.EqualFold(severity, issueNotice):
		return issueNotice
	}
	return ""
}

// issueMatcher 是一个登记好的匹配器。只有一个 pattern 的是单行匹配；多个的是多行匹配：后面的 pattern 要等前面的
// 依次命中才接着比，记在 state 里（state[i] 是第 i 个 pattern 进行中的那次匹配）。
type issueMatcher struct {
	owner, severity, fromPath string
	patterns                  []issuePattern
	state                     []*issueMatch
}

func (m *issueMatcher) reset() { clear(m.state) }

// match 拿一行（已经去掉终端颜色码）来比对；没命中返回 nil。多行匹配器从最后一个 pattern 往前看：它前面有进行中的
// 匹配才轮得到它，自己命中了才轮得到再前一个；最后一个 pattern 不命中，进行中的匹配就断了。最后一个 pattern 带上
// loop 标记时，命中之后留着进行中的匹配，后面的行可以接着命中（每命中一次出一条结果）。
func (m *issueMatcher) match(line string) *issueMatch {
	if len(m.patterns) == 1 {
		p := &m.patterns[0]
		if g := p.re.FindStringSubmatch(line); g != nil {
			return newIssueMatch(nil, p, g, m.severity, m.fromPath)
		}
		return nil
	}
	last := len(m.patterns) - 1
	for i := last; i >= 0; i-- {
		running := (*issueMatch)(nil)
		if i > 0 {
			if running = m.state[i-1]; running == nil {
				continue
			}
		}
		p := &m.patterns[i]
		g := p.re.FindStringSubmatch(line)
		switch {
		case g == nil:
			if i == last {
				m.state[i-1] = nil // 最后一个 pattern 不命中：进行中的匹配断了
			} else {
				m.state[i] = nil
			}
		case i == last:
			if p.loop {
				m.reset()
				m.state[i-1] = running
			} else {
				m.reset()
			}
			return newIssueMatch(running, p, g, m.severity, m.fromPath)
		default:
			m.state[i] = newIssueMatch(running, p, g, "", "")
		}
	}
	return nil
}

// matcherSet 是一个作业登记的问题匹配器：新的排在前面（先比对），同名（不分大小写）的旧匹配器被顶掉。
type matcherSet struct {
	list []issueMatcher
}

func (s *matcherSet) has(owner string) bool {
	for i := range s.list {
		if strings.EqualFold(s.list[i].owner, owner) {
			return true
		}
	}
	return false
}

// add 登记一批匹配器。
func (s *matcherSet) add(matchers []issueMatcher) {
	for _, m := range matchers {
		kept := s.list[:0]
		for _, old := range s.list {
			if !strings.EqualFold(old.owner, m.owner) {
				kept = append(kept, old)
			}
		}
		s.list = append([]issueMatcher{m}, kept...)
	}
}

// remove 按 owner 移除（不分大小写）。
func (s *matcherSet) remove(owners []string) {
	kept := s.list[:0]
	for _, old := range s.list {
		if !s.contains(owners, old.owner) {
			kept = append(kept, old)
		}
	}
	s.list = kept
}

func (s *matcherSet) contains(owners []string, owner string) bool {
	for _, o := range owners {
		if strings.EqualFold(o, owner) {
			return true
		}
	}
	return false
}

// match 拿一行输出逐个匹配器比对（先去掉终端颜色码）。命中了返回这一行该写成的那一级提示与去掉颜色码的行；
// 没命中、或者命中的那次说明是空白 / 级别不支持，返回空串（这一行照普通输出走）。
// 一个匹配器命中之后，别的匹配器记着的进行中的匹配都清掉（同 actions/runner）。
func (s *matcherSet) match(line string) (level, stripped string) {
	level, stripped, _ = s.matchIssue(line)
	return level, stripped
}

// matchIssue 同 match，另外把命中的那一次匹配带出来（记注解要用它取到的文件、行列）。
func (s *matcherSet) matchIssue(line string) (level, stripped string, hit *issueMatch) {
	if s == nil || len(s.list) == 0 {
		return "", "", nil
	}
	stripped = line
	if strings.Contains(line, "\x1b[") {
		stripped = ansiColorRe.ReplaceAllString(line, "")
	}
	for i := range s.list {
		hit = s.list[i].match(stripped)
		if hit == nil {
			continue
		}
		for j := range s.list {
			if j != i {
				s.list[j].reset()
			}
		}
		if level = hit.level(); level != "" {
			return level, stripped, hit
		}
	}
	return "", "", nil
}

/* ───────── 读文件 ───────── */

// workspaceHost 是工作目录在 Runner 进程这边的路径（检出到了子目录时不是任务目录本身）。
func (r *actionsRun) workspaceHost() string {
	if r.workspaceRel == "" {
		return r.c.Dir.Host
	}
	return filepath.Join(r.c.Dir.Host, filepath.FromSlash(r.workspaceRel))
}

// readMatcherFile 读 ::add-matcher:: / ::remove-matcher:: 指的文件，由 Runner 进程这边读。相对路径从工作目录算；
// 绝对路径必须是工作目录里的（任务进程眼里的工作目录、宿主这边的，两个都认）。problem 非空 = 读不了，原因在里头。
func (r *actionsRun) readMatcherFile(name string) (data []byte, problem string) {
	outside := "匹配器文件必须在工作目录里：" + clipRunes(name, 200)
	rel := filepath.ToSlash(name)
	if strings.ContainsRune(rel, 0) {
		return nil, "匹配器文件的路径里有空字符"
	}
	if filepath.IsAbs(name) {
		inside := false
		for _, dir := range []string{r.workspace, r.workspaceHost()} {
			dir = strings.TrimSuffix(filepath.ToSlash(dir), "/")
			if dir == "" {
				continue
			}
			if samePath(rel, dir, r.windows) {
				rel, inside = ".", true
				break
			}
			if underPath(rel, dir, r.windows) {
				rel, inside = strings.TrimPrefix(rel, dir+"/"), true
				break
			}
		}
		if !inside {
			return nil, outside
		}
	}
	if rel != "" && !insideWorkspace(rel) {
		return nil, outside
	}
	if rel = path.Clean(rel); r.workspaceRel != "" {
		rel = path.Join(r.workspaceRel, rel)
	}
	// 路径上已有的每一段都得是普通目录：作业能在工作目录里建链接，不能借 Runner 的手读到外面的文件
	if err := checkRealDirs(r.c.Dir, path.Dir(rel), false); err != nil {
		if f, ok := AsFailure(err); ok {
			return nil, "匹配器文件的路径用不了：" + f.Msg
		}
		return nil, "匹配器文件读不了（" + clipRunes(name, 200) + "）：" + err.Error()
	}
	st, err := r.c.Dir.Lstat(rel)
	switch {
	case err != nil && errors.Is(err, fs.ErrNotExist):
		return nil, "匹配器文件不存在：" + clipRunes(name, 200)
	case errors.Is(err, isolation.ErrTaskDirMoved) || errors.Is(err, isolation.ErrTaskDirClosed):
		return nil, taskDirHandleFault(err).Error()
	case err != nil:
		return nil, "匹配器文件查不了（" + clipRunes(name, 200) + "）：" + err.Error()
	case st.Mode()&os.ModeSymlink != 0:
		return nil, "匹配器文件是符号链接，不读它：" + clipRunes(name, 200)
	case st.IsDir():
		return nil, "匹配器文件不是文件（是个目录）：" + clipRunes(name, 200)
	case st.Size() > maxMatcherFile:
		return nil, fmt.Sprintf("匹配器文件太大（超过 %d 字节）：%s", maxMatcherFile, clipRunes(name, 200))
	}
	// 读的时候经任务目录的根句柄：查看与读取之间这一刻文件被换成指向任务目录之外的链接，也读不出去。
	// 先看大小再读（同上）：查看之后文件变大了，也不整份读进内存
	if data, err = readTaskFileLimited(r.c.Dir, rel, maxMatcherFile); err != nil {
		if errors.Is(err, errTaskFileTooBig) {
			return nil, fmt.Sprintf("匹配器文件太大（超过 %d 字节）：%s", maxMatcherFile, clipRunes(name, 200))
		}
		var pe *isolation.TaskPathError
		if errors.As(err, &pe) {
			switch {
			case pe.Escape:
				return nil, "匹配器文件是符号链接，不读它：" + clipRunes(name, 200)
			case pe.Why != "":
				return nil, "匹配器文件读不了（" + clipRunes(name, 200) + "）：" + pe.Error()
			}
			return nil, "匹配器文件不是文件：" + clipRunes(name, 200)
		}
		return nil, "匹配器文件读不了（" + clipRunes(name, 200) + "）：" + err.Error()
	}
	return data, ""
}

func samePath(a, b string, fold bool) bool {
	if fold {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// underPath：s 是 dir 里面的一项（dir 自己不算）。
func underPath(s, dir string, fold bool) bool {
	if len(s) <= len(dir) || s[len(dir)] != '/' {
		return false
	}
	return samePath(s[:len(dir)], dir, fold)
}
