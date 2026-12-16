// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

// 问题匹配器的测试：定义文件的解析与校验、单行与多行比对（含 loop）、逐行输出换成提示行、命令的几种出错、
// 作用范围（整个作业）、文件只能在工作目录里。都不起进程，任何平台都跑。

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
)

func matcherFileJSON(items ...string) string {
	return `{"problemMatcher":[` + strings.Join(items, ",") + `]}`
}

func oneMatcher(owner, patterns string) string {
	return `{"owner":"` + owner + `","pattern":[` + patterns + `]}`
}

func mustMatchers(t *testing.T, file string) []issueMatcher {
	t.Helper()
	matchers, problem := parseMatchers([]byte(file), true)
	if problem != "" {
		t.Fatalf("这份定义应当能登记，却报了：%s\n%s", problem, file)
	}
	return matchers
}

/* ───────── 定义文件 ───────── */

// 校验的规则与报错文字同 actions/runner；这里另外报正则在这里用不了。
func TestParseMatchers(t *testing.T) {
	good := oneMatcher("tsc", `{"regexp":"^(.+?)\\((\\d+),(\\d+)\\): error (.*)$","file":1,"line":2,"column":3,"message":4}`)
	twoLines := `{"regexp":"^start","line":0},{"regexp":"^\\s.*$","message":0,"loop":true}`
	cases := []struct {
		name    string
		file    string
		problem string
		count   int
	}{
		{"单行匹配器", matcherFileJSON(good), "", 1},
		{"带 BOM", "\xEF\xBB\xBF" + matcherFileJSON(good), "", 1},
		{"没有 problemMatcher 这一项 = 空文件", `{}`, "", 0},
		{"多行匹配器带 loop", matcherFileJSON(`{"owner":"m","pattern":[` + twoLines + `]}`), "", 1},
		{"捕获组 0 是整个匹配", matcherFileJSON(`{"owner":"m","pattern":[{"regexp":"^.*$","message":0}]}`), "", 1},
		{"一个文件里 owner 重复（不分大小写）", matcherFileJSON(good, strings.Replace(good, `"owner":"tsc"`, `"owner":"TSC"`, 1)),
			"Duplicate owner name 'TSC'", 0},
		{"没有 owner", matcherFileJSON(`{"pattern":[{"regexp":"x","message":0}]}`), "Owner must not be empty", 0},
		{"缺省级别不认识", matcherFileJSON(`{"owner":"x","severity":"fatal","pattern":[{"regexp":"x","message":0}]}`),
			"Matcher 'x' contains unexpected default severity 'fatal'", 0},
		{"没有 pattern", matcherFileJSON(`{"owner":"x"}`), "Matcher 'x' does not contain any patterns", 0},
		{"pattern 是 null", matcherFileJSON(`{"owner":"x","pattern":null}`), "Matcher 'x' does not contain any patterns", 0},
		{"pattern 里有一项是空的", matcherFileJSON(`{"owner":"x","pattern":[null]}`), "第 1 个 pattern 是空的", 0},
		{"多行匹配器的两个 pattern 都设了 message", matcherFileJSON(`{"owner":"x","pattern":[{"regexp":"a","message":0},{"regexp":"b","message":0}]}`),
			"The property 'message' is set twice", 0},
		{"loop 写在单行匹配器上", matcherFileJSON(`{"owner":"x","pattern":[{"regexp":"x","message":0,"loop":true}]}`),
			"Only the last pattern in a multiline matcher may set 'loop'", 0},
		{"loop 写在多行匹配器的第一个上", matcherFileJSON(`{"owner":"x","pattern":[{"regexp":"x","message":0,"loop":true},{"regexp":"y","message":0}]}`),
			"Only the last pattern in a multiline matcher may set 'loop'", 0},
		{"带 loop 的 pattern 没设 message", matcherFileJSON(`{"owner":"x","pattern":[{"regexp":"x","message":0},{"regexp":"y","loop":true}]}`),
			"The 'loop' pattern must set 'message'", 0},
		{"前瞻在这里用不了", matcherFileJSON(`{"owner":"x","pattern":[{"regexp":"a(?=b)","message":0}]}`), "在这里用不了", 0},
		{"反向引用在这里用不了", matcherFileJSON(`{"owner":"x","pattern":[{"regexp":"(a)\\1","message":0}]}`), "在这里用不了", 0},
		{"同一个属性设了两次", matcherFileJSON(`{"owner":"x","pattern":[{"regexp":"(a)","file":1},{"regexp":"b","file":0}]}`),
			"The property 'file' is set twice", 0},
		{"捕获组序号超出分组数", matcherFileJSON(`{"owner":"x","pattern":[{"regexp":"(a)","message":9}]}`),
			"The property 'message' is set to 9 which is out of range", 0},
		{"捕获组序号是负的", matcherFileJSON(`{"owner":"x","pattern":[{"regexp":"(a)","message":-1}]}`), "which is out of range", 0},
		{"没有 pattern 设 message", matcherFileJSON(`{"owner":"x","pattern":[{"regexp":"(a)","file":1}]}`),
			"At least one pattern must set 'message'", 0},
		{"不是 JSON", `{oops`, "匹配器文件读不懂", 0},
		{"pattern 写成了单个对象", matcherFileJSON(`{"owner":"x","pattern":{"regexp":"a","message":0}}`), "匹配器文件读不懂", 0},
		{"捕获组序号写成了字符串", matcherFileJSON(`{"owner":"x","pattern":[{"regexp":"(a)","message":"1"}]}`), "匹配器文件读不懂", 0},
		{"owner 不是字符串", matcherFileJSON(`{"owner":5,"pattern":[{"regexp":"a","message":0}]}`), "匹配器文件读不懂", 0},
	}
	for _, tc := range cases {
		matchers, problem := parseMatchers([]byte(tc.file), true)
		if !strings.Contains(problem, tc.problem) || len(matchers) != tc.count {
			t.Errorf("%s：problem=%q（应含 %q），登记了 %d 个（应为 %d）", tc.name, problem, tc.problem, len(matchers), tc.count)
		}
	}
	// 登记好的匹配器：owner、缺省级别、pattern 的个数
	m := mustMatchers(t, matcherFileJSON(`{"owner":"gcc","severity":"Warning","pattern":[{"regexp":"x","message":0}]}`))[0]
	if m.owner != "gcc" || m.severity != "Warning" || len(m.patterns) != 1 || m.patterns[0].message == nil || *m.patterns[0].message != 0 {
		t.Errorf("登记好的匹配器：%+v", m.patterns)
	}

	// 按 owner 移除时只认 owner，不校验定义
	owners, problem := parseMatchers([]byte(matcherFileJSON(`{"owner":"a"}`, `{"owner":"b","pattern":[{"regexp":"(","message":0}]}`)), false)
	if problem != "" || len(owners) != 2 || owners[0].owner != "a" || owners[1].owner != "b" {
		t.Errorf("不校验的解析：%v / %q", owners, problem)
	}
}

/* ───────── 比对 ───────── */

func strp(s string) *string { return &s }

func assertMatch(t *testing.T, what string, got *issueMatch, want map[string]*string) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s：应当命中", what)
	}
	for _, name := range []string{"file", "line", "column", "severity", "code", "message", "fromPath"} {
		var have *string
		switch name {
		case "file":
			have = got.file
		case "line":
			have = got.line
		case "column":
			have = got.column
		case "severity":
			have = got.severity
		case "code":
			have = got.code
		case "message":
			have = got.message
		case "fromPath":
			have = got.fromPath
		}
		if (have == nil) != (want[name] == nil) || (have != nil && *have != *want[name]) {
			t.Errorf("%s：%s = %v；应为 %v", what, name, have, want[name])
		}
	}
}

// 单行匹配器：从捕获组取文件、行号、列、级别、说明；没取到级别的用匹配器的缺省级别。
func TestIssueMatcherSingleLine(t *testing.T) {
	m := mustMatchers(t, matcherFileJSON(`{"owner":"gcc","severity":"warning","pattern":[`+
		`{"regexp":"^(.*):(\\d+):(\\d+): (\\w*): (.*)$","file":1,"line":2,"column":3,"severity":4,"message":5}]}`))[0]
	if m.match("nothing here") != nil {
		t.Errorf("不该命中的行命中了")
	}
	assertMatch(t, "取各组", m.match("src/a.c:12:5: error: unused"),
		map[string]*string{"file": strp("src/a.c"), "line": strp("12"), "column": strp("5"), "severity": strp("error"), "message": strp("unused")})
	// 级别那一个组取到的是空串（不是 nil）：级别空 → 用匹配器的缺省级别
	assertMatch(t, "级别取到空串时用缺省值", m.match("b.c:1:2: : x"),
		map[string]*string{"file": strp("b.c"), "line": strp("1"), "column": strp("2"), "severity": strp("warning"), "message": strp("x")})
}

// 多行匹配器的状态机：最后一个 pattern 要等前面的命中才接着比；出结果时先取前面取到的值；不命中就断；
// 带 loop 时命中之后留着进行中的匹配。
func TestIssueMatcherMultiLine(t *testing.T) {
	// 一个匹配器里只能有一个 pattern 设 message（两个都设算写错，见定义文件那组用例）：开头行取文件、行号、级别，续行取说明
	m := mustMatchers(t, matcherFileJSON(`{"owner":"mypy","pattern":[`+
		`{"regexp":"^([^:]+):(\\d+): (error|warning): (.*)$","file":1,"line":2,"severity":3},`+
		`{"regexp":"^\\s{4}(.*)$","message":1}]}`))[0]
	if m.match("    continuation first") != nil {
		t.Errorf("没有开头行时，续行不该命中")
	}
	if m.match("a.py:3: error: bad") != nil {
		t.Errorf("只有开头行时还没出结果")
	}
	// 文件、行号、级别取自开头行，说明取自续行
	assertMatch(t, "开头行 + 续行", m.match("    more text"),
		map[string]*string{"file": strp("a.py"), "line": strp("3"), "severity": strp("error"), "message": strp("more text")})
	if m.match("    again") != nil {
		t.Errorf("出过结果之后进行中的匹配已经清掉")
	}
	m.match("b.py:9: warning: hmm")
	if m.match("plain line breaks it") != nil || m.match("    late") != nil {
		t.Errorf("中间隔着别的行，续行不该再命中")
	}

	loop := mustMatchers(t, matcherFileJSON(`{"owner":"loop","pattern":[`+
		`{"regexp":"^start (\\d+)$","line":1},{"regexp":"^\\s+(.*)$","message":1,"loop":true}]}`))[0]
	if loop.match("start 7") != nil || loop.match("  one") == nil || loop.match("  two") == nil {
		t.Fatalf("带 loop：开头行不出结果，之后的每一行续行各出一次")
	}
	// 行号取自开头行（进行中的匹配留着），说明是各自的续行
	assertMatch(t, "loop 的续行", loop.match("  three"), map[string]*string{"line": strp("7"), "message": strp("three")})
	loop.match("end")
	if loop.match("  four") != nil {
		t.Errorf("开头行的匹配断掉之后，续行不该再命中")
	}
}

/* ───────── 逐行输出 ───────── */

// 命中的行换成提示行、原行不再输出；说明空白或级别不支持时照普通输出；比对之前去掉终端颜色码；
// 新登记的排在前面、同名的旧匹配器被顶掉；一个命中之后别的匹配器进行中的匹配清掉。
func TestMatcherSetMatchLine(t *testing.T) {
	one := func(owner, regexp, severity string) string {
		return `{"owner":"` + owner + `","severity":"` + severity + `","pattern":[{"regexp":"` + regexp + `","message":0}]}`
	}
	s := &matcherSet{}
	s.add(mustMatchers(t, matcherFileJSON(one("errors", "^error: .*$", ""))))
	if level, _ := s.match("all good"); level != "" {
		t.Errorf("没命中：%q", level)
	}
	if level, stripped := s.match("\x1b[31merror: boom\x1b[0m"); level != issueError || stripped != "error: boom" {
		t.Errorf("命中的行去掉颜色码、缺省级别是 error：%q / %q", level, stripped)
	}
	if level, stripped := s.match("\x1b[32mjust fine"); level != "" || stripped != "" {
		t.Errorf("没命中的行：%q / %q", level, stripped)
	}

	// 级别取自捕获组：notice / warning 认，别的不认（那一行照普通输出走）
	s = &matcherSet{}
	s.add(mustMatchers(t, matcherFileJSON(`{"owner":"lvl","pattern":[{"regexp":"^(error|warning|notice|hint): x$","severity":1,"message":0}]}`)))
	for text, want := range map[string]string{"error: x": issueError, "warning: x": issueWarning, "notice: x": issueNotice, "hint: x": ""} {
		if level, _ := s.match(text); level != want {
			t.Errorf("%q → %q；应为 %q", text, level, want)
		}
	}
	// 说明是空白：不出提示
	s = &matcherSet{}
	s.add(mustMatchers(t, matcherFileJSON(`{"owner":"blank","pattern":[{"regexp":"^\\s*$","message":0}]}`)))
	if level, _ := s.match("   "); level != "" {
		t.Errorf("说明是空白时不该出提示：%q", level)
	}

	// 新登记的排在前面：同一个匹配器集合里，新的先比对
	s = &matcherSet{}
	s.add(mustMatchers(t, matcherFileJSON(one("any-line", "^(.*)$", "notice"))))
	if level, _ := s.match("anything"); level != issueNotice {
		t.Errorf("先登记的先比对：%q", level)
	}
	s.add(mustMatchers(t, matcherFileJSON(one("any-word", "^any.*$", "warning"))))
	if level, _ := s.match("anything"); level != issueWarning {
		t.Errorf("新登记的排在前面：%q", level)
	}
	// 同名（不分大小写）的新匹配器顶掉旧的，不占新的位置
	s.add(mustMatchers(t, matcherFileJSON(one("ANY-WORD", "^any.*$", "notice"))))
	level, _ := s.match("anything")
	if len(s.list) != 2 || level != issueNotice || s.list[0].owner != "ANY-WORD" {
		t.Errorf("同名的新匹配器顶掉旧的：%d 个 / %q / %v", len(s.list), level, s.list[0].owner)
	}

	// 一个匹配器命中之后，别的多行匹配器记着的开头行清掉
	s = &matcherSet{}
	s.add(mustMatchers(t, matcherFileJSON(`{"owner":"multi","pattern":[{"regexp":"^begin"},{"regexp":"^end","message":0}]}`)))
	s.add(mustMatchers(t, matcherFileJSON(one("hit", "^hit", ""))))
	s.match("begin")
	if level, _ := s.match("hit"); level != issueError {
		t.Fatalf("单行匹配器应当命中：%q", level)
	}
	if level, _ := s.match("end"); level != "" {
		t.Errorf("别的匹配器命中之后，进行中的开头行应该已经清掉：%q", level)
	}

	// 按 owner 移除（不分大小写）
	s = &matcherSet{}
	s.add(mustMatchers(t, matcherFileJSON(one("a", "^a", ""), one("b", "^b", ""))))
	s.remove([]string{"A"})
	if len(s.list) != 1 || s.list[0].owner != "b" {
		t.Errorf("按 owner 移除：%v", s.list)
	}
	s.remove([]string{"nobody"})
	if len(s.list) != 1 {
		t.Errorf("移除一个没登记过的 owner 不影响别的：%v", s.list)
	}
}

/* ───────── 命令 ───────── */

// matcherRun 建一个作业运行时，工作目录是临时目录 root（宿主与任务进程看到的是同一个路径）。
func matcherRun(t *testing.T, root string) *actionsRun {
	t.Helper()
	dir := &isolation.TaskDir{TaskID: "t-matcher", Host: root}
	t.Cleanup(dir.CloseRoot) // 任务目录的根句柄用完要关（Windows 上握着它，临时目录删不掉）
	return &actionsRun{c: &Context{Dir: dir}, workspace: root}
}

func matcherFilter(run *actionsRun, rec sinkRecorder) *commandFilter {
	f := testFilter(rec, &masker{})
	f.r = run
	return f
}

func writeMatcher(t *testing.T, root, name, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(name)), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// 登记、比对、移除的整条链；登记在整个作业上（下一步的输出照样比对）。
func TestCommandFilterProblemMatchers(t *testing.T) {
	root := t.TempDir()
	run := matcherRun(t, root)
	def := matcherFileJSON(`{"owner":"err","pattern":[{"regexp":"^error: (.*)$","message":1}]}`)
	writeMatcher(t, root, ".github/m.json", def)

	rec := sinkRecorder{}
	f := matcherFilter(run, rec)
	f.WriteOutput(streamOut, []byte("::add-matcher::.github/m.json\nerror: one\nplain\n"))
	f.finish()
	if rec[streamOut] != "##[error]error: one\nplain\n" || f.problem != "" {
		t.Errorf("登记之后命中的行换成提示行：%q / %q", rec[streamOut], f.problem)
	}
	// 下一步：新起一个处理器，匹配器还在；移除之后就不再比对
	rec = sinkRecorder{}
	f = matcherFilter(run, rec)
	f.WriteOutput(streamOut, []byte("error: two\n::remove-matcher owner=ERR::\nerror: three\n"))
	f.finish()
	if rec[streamOut] != "##[error]error: two\nerror: three\n" || f.problem != "" || len(run.matchers.list) != 0 {
		t.Errorf("匹配器对后面的步骤生效、移除后不再比对：%q / %q / %v", rec[streamOut], f.problem, run.matchers.list)
	}
	// 按文件移除；绝对路径（工作目录里的）也认
	writeMatcher(t, root, "abs.json", def)
	rec = sinkRecorder{}
	f = matcherFilter(run, rec)
	f.WriteOutput(streamOut, []byte("::add-matcher::"+filepath.ToSlash(filepath.Join(root, "abs.json"))+"\nerror: four\n::remove-matcher::abs.json\nerror: five\n"))
	f.finish()
	if rec[streamOut] != "##[error]error: four\nerror: five\n" || f.problem != "" {
		t.Errorf("绝对路径登记、按文件移除：%q / %q", rec[streamOut], f.problem)
	}

	// 没给路径 / owner 与文件同时给或都没给：只提醒，这一步不算失败（同 actions/runner）
	rec = sinkRecorder{}
	f = matcherFilter(run, rec)
	f.WriteOutput(streamOut, []byte("::add-matcher::\n::remove-matcher owner=a::b.json\n::remove-matcher::\n"))
	f.finish()
	if rec[streamOut] != "##[warning]File path must be specified.\n"+
		"##[warning]Either specify an owner name or a file path in ##[remove-matcher] command. Both values cannot be set.\n"+
		"##[warning]Either an owner name or a file path must be specified in ##[remove-matcher] command.\n" || f.problem != "" {
		t.Errorf("只提醒的几种：%q / %q", rec[streamOut], f.problem)
	}

	// 回显打开：登记命令那一行照原样回显（回显的行与命令自己写的行不比对），之后的输出照样比对
	rec = sinkRecorder{}
	f = matcherFilter(run, rec)
	f.WriteOutput(streamOut, []byte("::echo::on\n::add-matcher::abs.json\nerror: six\n::warning::error: not matched\n"))
	f.finish()
	if rec[streamOut] != "::add-matcher::abs.json\n##[error]error: six\n##[warning]error: not matched\n" {
		t.Errorf("回显与命令自己写的行不比对：%q", rec[streamOut])
	}
	// stop-commands 生效期间看着像命令的行也是普通输出：照样比对；登记与恢复用的那两行照原样进日志
	run.matchers.add(mustMatchers(t, matcherFileJSON(`{"owner":"cmd","pattern":[{"regexp":"^::error::(.*)$","message":1}]}`)))
	rec = sinkRecorder{}
	f = matcherFilter(run, rec)
	f.WriteOutput(streamOut, []byte("::stop-commands::STOP-TOKEN-9\nerror: seven\n::error::eight\n::STOP-TOKEN-9::\nerror: nine\n"))
	f.finish()
	if rec[streamOut] != "::stop-commands::STOP-TOKEN-9\n##[error]error: seven\n##[error]::error::eight\n::STOP-TOKEN-9::\n##[error]error: nine\n" {
		t.Errorf("stop-commands 期间的普通输出照样比对：%q / %q", rec[streamOut], f.problem)
	}

	// 一行长得不可能是命令（分段到达、超过了上限）：原样输出，不做匹配；之后的行照常
	rec = sinkRecorder{}
	f = matcherFilter(run, rec)
	run.matchers.add(mustMatchers(t, matcherFileJSON(`{"owner":"all","pattern":[{"regexp":"^(x|short)","message":0}]}`)))
	long := strings.Repeat("x", maxCommandLine+20)
	f.WriteOutput(streamOut, []byte(long))
	f.WriteOutput(streamOut, []byte("\nshort\n"))
	f.finish()
	if rec[streamOut] != long+"\n##[error]short\n" {
		t.Errorf("超长的那一行原样输出：%d / %d 字节", len(rec[streamOut]), len(long)+1)
	}
}

// 命令处理出错的几种：文件不存在、JSON 坏、校验不过、正则用不了、文件在工作目录之外、是符号链接、太大；
// 日志里是两行错误，这一步因此失败，什么都没登记。
func TestCommandFilterProblemMatcherErrors(t *testing.T) {
	root := t.TempDir()
	writeMatcher(t, root, "bad.json", `{oops`)
	writeMatcher(t, root, "invalid.json", matcherFileJSON(`{"owner":"x","severity":"fatal","pattern":[{"regexp":"a","message":0}]}`))
	writeMatcher(t, root, "lookahead.json", matcherFileJSON(`{"owner":"x","pattern":[{"regexp":"a(?=b)","message":0}]}`))
	big, err := os.CreateTemp(root, "big-*.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = big.WriteString(strings.Repeat(" ", maxMatcherFile+1)); err != nil {
		t.Fatal(err)
	}
	big.Close()
	outside := filepath.Join(t.TempDir(), "outside.json")
	if err := os.WriteFile(outside, []byte(matcherFileJSON(`{"owner":"x","pattern":[{"regexp":"a","message":0}]}`)), 0o644); err != nil {
		t.Fatal(err)
	}
	symlinked := filepath.Join(root, "link.json")
	symlinkErr := os.Symlink(outside, symlinked)

	cases := []struct {
		name, arg, want string
	}{
		{"文件不存在", "::add-matcher::nope.json", "匹配器文件不存在"},
		{"相对路径越出工作目录", "::add-matcher::../nope.json", "必须在工作目录里"},
		{"绝对路径在工作目录之外", "::add-matcher::" + filepath.ToSlash(outside), "必须在工作目录里"},
		{"工作目录本身（是个目录）", "::add-matcher::" + filepath.ToSlash(root), "是个目录"},
		{"JSON 坏", "::add-matcher::bad.json", "匹配器文件读不懂"},
		{"校验不过", "::add-matcher::invalid.json", "unexpected default severity"},
		{"正则用不了", "::add-matcher::lookahead.json", "在这里用不了"},
		{"文件太大", "::add-matcher::" + filepath.Base(big.Name()), "匹配器文件太大"},
		{"按文件移除时文件不存在", "::remove-matcher::nope.json", "匹配器文件不存在"},
	}
	if symlinkErr == nil {
		cases = append(cases, struct{ name, arg, want string }{"符号链接", "::add-matcher::link.json", "符号链接"})
	}
	for _, tc := range cases {
		run := matcherRun(t, root)
		rec := sinkRecorder{}
		f := matcherFilter(run, rec)
		f.WriteOutput(streamOut, []byte(tc.arg+"\nerror: after\n"))
		f.finish()
		if !strings.Contains(f.problem, tc.want) || len(run.matchers.list) != 0 {
			t.Errorf("%s：problem=%q（应含 %q），登记了 %d 个", tc.name, f.problem, tc.want, len(run.matchers.list))
		}
		if !strings.HasPrefix(rec[streamOut], "##[error]Unable to process command '"+tc.arg+"' successfully.\n##[error]") || !strings.HasSuffix(rec[streamOut], "\nerror: after\n") {
			t.Errorf("%s：日志里应是两行错误，之后的输出照常：%q", tc.name, rec[streamOut])
		}
	}
	// 工作目录里的子目录也不许借符号链接指到外面去
	if symlinkErr == nil {
		run := matcherRun(t, root)
		writeMatcher(t, root, "real/ok.json", matcherFileJSON(`{"owner":"x","pattern":[{"regexp":"a","message":0}]}`))
		if err := os.Symlink(filepath.Join(root, "real"), filepath.Join(root, "alias")); err != nil {
			t.Fatal(err)
		}
		if _, problem := run.readMatcherFile("alias/ok.json"); !strings.Contains(problem, "符号链接") {
			t.Errorf("路径上的符号链接目录：%q", problem)
		}
	}
}

// 一个作业同时登记的匹配器有上限：按真正会多出来的个数算（顶掉同名旧匹配器的不算）；超了的时候这一步失败、这一个文件里的都不登记。
func TestCommandFilterProblemMatcherLimit(t *testing.T) {
	root := t.TempDir()
	run := matcherRun(t, root)
	items := make([]string, maxMatchers)
	for i := range items {
		items[i] = `{"owner":"m` + strconv.Itoa(i) + `","pattern":[{"regexp":"x","message":0}]}`
	}
	writeMatcher(t, root, "max.json", matcherFileJSON(items...))
	writeMatcher(t, root, "over.json", matcherFileJSON(append(append([]string{}, items...), `{"owner":"extra","pattern":[{"regexp":"x","message":0}]}`)...))
	writeMatcher(t, root, "same.json", matcherFileJSON(`{"owner":"M5","pattern":[{"regexp":"y","message":0}]}`))
	rec := sinkRecorder{}
	f := matcherFilter(run, rec)
	f.WriteOutput(streamOut, []byte("::add-matcher::max.json\n"))
	if f.problem != "" || len(run.matchers.list) != maxMatchers {
		t.Fatalf("正好到上限可以登记：%q / %d", f.problem, len(run.matchers.list))
	}
	f.WriteOutput(streamOut, []byte("::add-matcher::over.json\n"))
	if !strings.Contains(f.problem, "最多 64 个") || len(run.matchers.list) != maxMatchers {
		t.Errorf("超过上限：%q / %d", f.problem, len(run.matchers.list))
	}
	// 再登记一个同名的（顶掉旧的）不算多出来
	rec = sinkRecorder{}
	f = matcherFilter(run, rec)
	f.WriteOutput(streamOut, []byte("::add-matcher::same.json\n"))
	if f.problem != "" || len(run.matchers.list) != maxMatchers || run.matchers.list[0].owner != "M5" {
		t.Errorf("顶掉同名的不占新的名额：%q / %d", f.problem, len(run.matchers.list))
	}
}

// 对着真的 shell 跑一遍：匹配器文件在工作目录里，登记之后命中的输出行在作业日志里换成提示行（带颜色码的行去掉颜色码），
// 下一步继续生效；匹配器文件有问题时这一步以 failure 结案（退出码是 0 也一样），后面的步骤不再跑。
func TestActionsProblemMatcherInLog(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	writeTree(t, h, map[string]string{
		"pm.json":  matcherFileJSON(`{"owner":"gcc","pattern":[{"regexp":"^(.*):(\\d+): (warning|error): (.*)$","file":1,"line":2,"severity":3,"message":4}]}`),
		"bad.json": matcherFileJSON(`{"owner":"x","severity":"fatal","pattern":[{"regexp":"x","message":0}]}`),
	})
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"name": "register", "run": strings.Join([]string{
			`echo '::add-matcher::pm.json'`,
			`echo 'ok line'`,
			`echo 'src/a.c:12: warning: unused variable'`,
			`printf '\033[31msrc/b.c:3: error: boom\033[0m\n'`,
		}, "\n")},
		map[string]any{"name": "later", "run": `echo 'src/c.c:3: error: still matched'`},
		map[string]any{"name": "bad", "run": "echo '::add-matcher::bad.json'\necho 'after the error'"},
		map[string]any{"name": "never", "run": "echo no"},
	}, nil))
	doc := actionsDocOf(t, out)
	if out.Conclusion != "failure" {
		t.Fatalf("第 3 步失败之后作业的结论应是 failure：%s %+v", out.Conclusion, doc.Steps)
	}
	recs, _ := readJobLog(t, out.JobLog)
	for step, want := range map[int]string{
		1: "ok line\n##[warning]src/a.c:12: warning: unused variable\n##[error]src/b.c:3: error: boom\n",
		2: "##[error]src/c.c:3: error: still matched\n",
	} {
		if got := logDataOf(t, recs, step, streamOut); !strings.HasSuffix(got, want) {
			t.Errorf("第 %d 步的日志：\n got %q\nwant 结尾 %q", step, got, want)
		}
	}
	// 命令处理出错不打断进程：后面的输出照常进日志，这一步在进程退出后以 failure 结案
	if got := logDataOf(t, recs, 3, streamOut); !strings.HasSuffix(got, "##[error]Unable to process command '::add-matcher::bad.json' successfully.\n##[error]Matcher 'x' contains unexpected default severity 'fatal'\nafter the error\n") {
		t.Errorf("第 3 步的日志：%q", got)
	}
	if st := actionsStepAt(t, doc, 2); st.Outcome != "failure" || st.Conclusion != "failure" || st.Error != "Matcher 'x' contains unexpected default severity 'fatal'" || st.ExitCode == nil || *st.ExitCode != 0 {
		t.Errorf("第 3 步：%+v", st)
	}
	if st := actionsStepAt(t, doc, 3); st.Conclusion != "skipped" {
		t.Errorf("第 4 步记 skipped：%+v", st)
	}
}
