// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

// 工作流命令（PROTOCOL §3.13「工作流命令」）的测试：解析与处理器单独测（不起进程，任何平台都跑），
// 再对着真 shell 跑整个执行器——日志里留下什么、::set-output:: 传出去的输出、::add-mask:: 的作用范围、
// 处理出错时这一步的结论、stop-commands、复合动作的子步骤。

import (
	"strings"
	"testing"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
)

/* ───────── 解析 ───────── */

func TestParseWorkflowCommand(t *testing.T) {
	type want struct {
		ok    bool
		name  string
		props map[string]string
		data  string
	}
	ok := func(name string, props map[string]string, data string) want {
		return want{ok: true, name: name, props: props, data: data}
	}
	notCommand := want{}
	cases := []struct {
		line, stop string
		want       want
	}{
		{"::add-mask::s3cr3t value", "", ok("add-mask", nil, "s3cr3t value")},
		{"   ::add-mask::x", "", ok("add-mask", nil, "x")}, // 行首的空白
		{"::ADD-Mask::x", "", ok("add-mask", nil, "x")},    // 命令名不分大小写
		{"::add-mask::", "", ok("add-mask", nil, "")},      // 数据可以是空的
		// 数据里只还原 %0D %0A %25（属性里另外还原 %3A %2C）
		{"::set-output name=a::x%3Ay%2Cz%25", "", ok("set-output", map[string]string{"name": "a"}, "x%3Ay%2Cz%")},
		{"::set-output name=a::line1%0D%0Aline2", "", ok("set-output", map[string]string{"name": "a"}, "line1\r\nline2")},
		{"::set-output name=a,b=2::data", "", ok("set-output", map[string]string{"name": "a", "b": "2"}, "data")},
		{"::set-output Name=a::v", "", ok("set-output", map[string]string{"name": "a"}, "v")}, // 属性名不分大小写
		{"::warning file=a.js,line=3,col=1,title=T%3A1::broken%0Aagain", "",
			ok("warning", map[string]string{"file": "a.js", "line": "3", "col": "1", "title": "T:1"}, "broken\nagain")},
		{"::group::", "", ok("group", nil, "")},
		{"::endgroup::", "", ok("endgroup", nil, "")},
		{"::echo::on", "", ok("echo", nil, "on")},
		{"::set-output  name=a::v", "", ok("set-output", map[string]string{"name": "a"}, "v")}, // 命令名后多个空白
		{"::set-output name=,x=1::v", "", ok("set-output", map[string]string{"x": "1"}, "v")},  // 键或值缺了的项不算
		{"::set-output name=a=b::v", "", ok("set-output", map[string]string{"name": "a=b"}, "v")},
		{"::add-mask::x%0a%0d", "", ok("add-mask", nil, "x%0a%0d")}, // 只认大写的转义
		{"::add-mask::%250A", "", ok("add-mask", nil, "%0A")},       // %25 最后还原：%250A 是字面的 %0A
		{"::endgroup", "", notCommand},                              // 没有结尾的 :: 不是命令
		{"::unknown::x", "", notCommand},                            // 不在命令表里的不是命令
		{"not ::add-mask::x", "", notCommand},
		{"x::add-mask::y", "", notCommand},
		{"::add-mask", "", notCommand},
		{"", "", notCommand},
		{"::", "", notCommand},
		{"::MY-TOKEN::", "", notCommand},
		{"::MY-TOKEN::", "MY-TOKEN", ok("my-token", nil, "")}, // 正在等的那个恢复记号
		{"::my-token::", "MY-TOKEN", ok("my-token", nil, "")}, // 记号不分大小写
		{"::add-mask::x", "MY-TOKEN", ok("add-mask", nil, "x")},
	}
	for _, tc := range cases {
		got, is := parseWorkflowCommand(tc.line, tc.stop)
		if is != tc.want.ok || got.name != tc.want.name || got.data != tc.want.data {
			t.Errorf("%q（stop=%q）：got %+v is=%v；want %+v", tc.line, tc.stop, got, is, tc.want)
			continue
		}
		if len(got.props) != len(tc.want.props) {
			t.Errorf("%q 的属性：%v；want %v", tc.line, got.props, tc.want.props)
			continue
		}
		for k, v := range tc.want.props {
			if got.props[k] != v {
				t.Errorf("%q 的属性 %q：got %q；want %q", tc.line, k, got.props[k], v)
			}
		}
	}
}

// 旧的写法 `##[命令 属性=值;…]数据`（actions/runner 的 ActionCommand.TryParse）：一行里任何位置出现都算，右括号之后的文字是数据。
func TestParseLegacyWorkflowCommand(t *testing.T) {
	type want struct {
		ok    bool
		name  string
		props map[string]string
		data  string
	}
	ok := func(name string, props map[string]string, data string) want {
		return want{ok: true, name: name, props: props, data: data}
	}
	notCommand := want{}
	cases := []struct {
		line, stop string
		want       want
	}{
		{"##[warning]legacy warning", "", ok("warning", nil, "legacy warning")},
		{"before ##[warning]after", "", ok("warning", nil, "after")}, // 整行是一条命令：命令之前的文字不属于数据
		{"##[WARNING]x", "", ok("warning", nil, "x")},                // 命令名不分大小写
		{"##[set-output name=a]v", "", ok("set-output", map[string]string{"name": "a"}, "v")},
		{"##[set-output name=a;x=2]v", "", ok("set-output", map[string]string{"name": "a", "x": "2"}, "v")}, // 属性用分号隔开
		{"##[set-output Name=a;]v", "", ok("set-output", map[string]string{"name": "a"}, "v")},
		{"##[set-output name=;x=1]v", "", ok("set-output", map[string]string{"x": "1"}, "v")},                         // 键或值缺了的项不算
		{"##[warning file=a.js,line=3]broken", "", ok("warning", map[string]string{"file": "a.js,line=3"}, "broken")}, // 逗号不是分隔符：旧写法只认分号
		// 数据与属性值是同一套转义：分号、回车、换行、右括号、百分号（没有 %3A %2C）
		{"##[set-output name=a%3Bb%5Dc]x%25y%0Dz%3Ap", "", ok("set-output", map[string]string{"name": "a;b]c"}, "x%y\rz%3Ap")},
		{"##[add-mask]a%3Bb", "", ok("add-mask", nil, "a;b")},
		{"x ##[debug]hidden y", "", ok("debug", nil, "hidden y")},
		{"##[unknown]x", "", notCommand},
		{"##[warning no closing bracket", "", notCommand},
		{"##[warning]x", "MY-TOKEN", ok("warning", nil, "x")},
		{"##[MY-TOKEN]resume", "my-token", ok("my-token", nil, "resume")}, // 正在等的那个恢复记号
	}
	for _, tc := range cases {
		got, is := parseLegacyWorkflowCommand(tc.line, tc.stop)
		if is != tc.want.ok || got.name != tc.want.name || got.data != tc.want.data || len(got.props) != len(tc.want.props) {
			t.Errorf("%q（stop=%q）：got %+v is=%v；want %+v", tc.line, tc.stop, got, is, tc.want)
			continue
		}
		for k, v := range tc.want.props {
			if got.props[k] != v {
				t.Errorf("%q 的属性 %q：got %q；want %q", tc.line, k, got.props[k], v)
			}
		}
	}
}

/* ───────── 处理器（不起进程） ───────── */

// sinkRecorder 把交给它的字节按流拼起来。
type sinkRecorder map[string]string

func (r sinkRecorder) WriteOutput(stream string, p []byte) { r[stream] += string(p) }

func testFilter(next isolation.OutputSink, m *masker) *commandFilter {
	return &commandFilter{mask: m, next: next, partial: map[string][]byte{}, overlong: map[string]bool{},
		outputs: map[string]string{}}
}

// 输出一段一段到达：命令被切在接缝上也认得；不是命令的行一字不差地过；stderr 上的命令照样处理；
// 结尾没有换行的最后一行在进程结束时也处理。
func TestCommandFilterChunking(t *testing.T) {
	rec := sinkRecorder{}
	var m masker
	f := testFilter(rec, &m)
	f.WriteOutput(streamOut, []byte("hello\r\n::add-ma"))
	f.WriteOutput(streamOut, []byte("sk::my-secret-value\nwor"))
	f.WriteOutput(streamOut, []byte("ld\n\nlast line"))
	f.WriteOutput(streamErr, []byte("::add-mask::err-secret\nseen err-secret\n"))
	f.finish()
	if rec[streamOut] != "hello\r\nworld\n\nlast line" {
		t.Errorf("stdout：%q", rec[streamOut])
	}
	if rec[streamErr] != "seen err-secret\n" {
		t.Errorf("stderr：%q", rec[streamErr])
	}
	for _, v := range []string{"my-secret-value", "err-secret"} {
		if got := string(m.mask([]byte("x " + v + " y"))); got != "x *** y" {
			t.Errorf("两个流上的 add-mask 都登记了：%q → %q", v, got)
		}
	}
	if f.problem != "" {
		t.Errorf("不该有处理错误：%q", f.problem)
	}
}

// 一行长得不可能是命令（超过上限）：到换行为止原样放出去、不再攒着，也不当成命令处理；之后的行照常。
func TestCommandFilterOverlongLine(t *testing.T) {
	rec := sinkRecorder{}
	f := testFilter(rec, nil)
	long := "::debug::" + strings.Repeat("x", maxCommandLine+100)
	f.WriteOutput(streamOut, []byte(long))
	if rec[streamOut] != long {
		t.Fatalf("没到换行就超了上限：这一行原样放出去（%d 字节），实际 %d 字节", len(long), len(rec[streamOut]))
	}
	f.WriteOutput(streamOut, []byte("\n::debug::hidden\n::warning::after\n"))
	f.finish()
	if rec[streamOut] != long+"\n##[warning]after\n" {
		t.Errorf("超长的那一行原样输出，之后的命令照常处理：末尾 %q", rec[streamOut][len(rec[streamOut])-40:])
	}
}

// stop-commands：到恢复记号为止，其余的行（看着像命令的也是）都照普通输出走；记号登记打码（这里没有作业日志，
// 打码由它做，见对着真 shell 的用例）。
func TestCommandFilterStopCommands(t *testing.T) {
	rec := sinkRecorder{}
	var m masker
	f := testFilter(rec, &m)
	f.WriteOutput(streamOut, []byte("::stop-commands::my-stop-token-1\n::set-output name=ignored::x\n::warning::ignored too\nplain\n::MY-STOP-TOKEN-1::\n::set-output name=resumed::y\n"))
	f.finish()
	if rec[streamOut] != "::stop-commands::my-stop-token-1\n::set-output name=ignored::x\n::warning::ignored too\nplain\n::MY-STOP-TOKEN-1::\n" {
		t.Errorf("stop-commands 生效期间的行照普通输出走：%q", rec[streamOut])
	}
	if len(f.outputs) != 1 || f.outputs["resumed"] != "y" {
		t.Errorf("只有恢复之后的那条 set-output 生效：%v", f.outputs)
	}
	if f.stopToken != "" {
		t.Errorf("恢复之后应该继续处理命令")
	}
	if string(m.mask([]byte("my-stop-token-1"))) != "***" {
		t.Errorf("超过 6 个字符的记号登记打码：%v", m.values)
	}
	// 记号不超过 6 个字符：不登记打码（同 actions/runner）
	rec = sinkRecorder{}
	f = testFilter(rec, &m)
	f.WriteOutput(streamOut, []byte("::stop-commands::tok\n::tok::\n"))
	if rec[streamOut] != "::stop-commands::tok\n::tok::\n" || string(m.mask([]byte("tok"))) != "tok" {
		t.Errorf("短记号不登记打码、原样进日志：%q", rec[streamOut])
	}
}

// 记号不能是空的、pause-logging、或一个命令名（都不分大小写）：同 actions/runner 报错（这一步因此失败）；打开了不安全开关就不检查。
func TestCommandFilterStopTokenValidation(t *testing.T) {
	for _, token := range []string{"", "pause-logging", "PAUSE-LOGGING", "add-mask", "Add-Mask", "set-output"} {
		rec := sinkRecorder{}
		f := testFilter(rec, nil)
		f.WriteOutput(streamOut, []byte("::stop-commands::"+token+"\n::warning::still processed\n"))
		f.finish()
		if f.problem != stopTokenInvalidMessage || f.stopToken != "" {
			t.Errorf("记号 %q 应报错：%q（stopToken=%q）", token, f.problem, f.stopToken)
		}
		if !strings.HasPrefix(rec[streamOut], "##[error]Unable to process command '::stop-commands::"+token+"' successfully.\n##[error]You cannot use a endToken") || !strings.HasSuffix(rec[streamOut], "##[warning]still processed\n") {
			t.Errorf("记号 %q：日志里是两行错误，之后的命令照常处理：%q", token, rec[streamOut])
		}
	}
	rec := sinkRecorder{}
	f := testFilter(rec, nil)
	f.allowStop = true
	f.WriteOutput(streamOut, []byte("::stop-commands::pause-logging\n::warning::ignored\n::pause-logging::\n::warning::seen\n"))
	f.finish()
	if f.problem != "" || rec[streamOut] != "::stop-commands::pause-logging\n::warning::ignored\n::pause-logging::\n##[warning]seen\n" {
		t.Errorf("ACTIONS_ALLOW_UNSECURE_STOPCOMMAND_TOKENS=true 时不检查记号：%q / %q", f.problem, rec[streamOut])
	}
}

// 旧的写法在整个处理器上同样生效；新写法已经解析出来的一行不再按旧写法解析（数据里带着旧写法的标记也原样是数据）。
func TestCommandFilterLegacySyntax(t *testing.T) {
	rec := sinkRecorder{}
	f := testFilter(rec, nil)
	f.WriteOutput(streamOut, []byte("##[warning]legacy warning\nx ##[debug]hidden\n##[set-output name=a;b=2]value\n##[group]G\nin G\n##[endgroup]\n"+
		"##[not-a-command]plain\n::set-output name=v::##[warning]still data\n"))
	f.finish()
	if rec[streamOut] != "##[warning]legacy warning\n##[group]G\nin G\n##[endgroup]\n##[not-a-command]plain\n" {
		t.Errorf("旧写法的命令照样处理，认不得的名字照普通输出走：%q", rec[streamOut])
	}
	if len(f.outputs) != 2 || f.outputs["a"] != "value" || f.outputs["v"] != "##[warning]still data" {
		t.Errorf("两种写法的 set-output 都生效：%v", f.outputs)
	}
	if f.problem != "" {
		t.Errorf("不该有处理错误：%q", f.problem)
	}
	// 回显打开时，旧写法的命令行也照原样回显（不回显的仍是那几个）；打开回显的那一行自己不回显
	rec = sinkRecorder{}
	f = testFilter(rec, nil)
	f.WriteOutput(streamOut, []byte("##[echo]on\nbefore ##[set-output name=a]v\n##[add-mask]s3cr3t value\n"))
	f.finish()
	if rec[streamOut] != "before ##[set-output name=a]v\n::add-mask::***\n" || f.outputs["a"] != "v" {
		t.Errorf("回显打开时旧写法的命令行照原样进日志：%q", rec[streamOut])
	}
}

// echo：缺省不回显命令行；::echo::on 之后的命令行回显（add-mask 回显成 ::add-mask::***，warning 这些不回显）；
// ::echo::on 那一行自己不回显（当时还关着），::echo::off 那一行回显（当时还开着）。
func TestCommandFilterEcho(t *testing.T) {
	rec := sinkRecorder{}
	var m masker
	f := testFilter(rec, &m)
	f.WriteOutput(streamOut, []byte("::set-output name=a::b\n::echo::on\n::set-output name=c::d\n::add-mask::v\n::warning::w\n::debug::x\n::echo::off\n::set-output name=e::f\n"))
	f.finish()
	if rec[streamOut] != "::set-output name=c::d\n::add-mask::***\n##[warning]w\n::echo::off\n" {
		t.Errorf("echo 开关：%q", rec[streamOut])
	}
	if len(f.outputs) != 3 || f.echo {
		t.Errorf("echo 不影响命令本身：%v echo=%v", f.outputs, f.echo)
	}
}

// 各个命令往日志里写的行（同 GitHub 原始日志的写法）；add-mask 的登记方式；不是命令的行原样保留。
func TestCommandFilterWritesToLog(t *testing.T) {
	rec := sinkRecorder{}
	var m masker
	f := testFilter(rec, &m)
	f.WriteOutput(streamOut, []byte(strings.Join([]string{
		"::add-mask::",
		"::add-mask::   ",
		"::add-mask::line1%0Aline2",
		"::debug::hidden",
		"::warning::be careful",
		"::error file=a.js,line=1::broken",
		"::notice::note",
		"::group::My group",
		"::endgroup::",
		"::add-matcher::problem-matcher.json",
		"::remove-matcher owner=x::",
		"::save-state name=s::v",
		"::set-output name=o::v%25",
		"plain ::not-a-command:: line",
		"##[warning]printed by the script",
	}, "\n")+"\n"))
	f.finish()
	if rec[streamOut] != strings.Join([]string{
		"##[warning]Can't add secret mask for empty string in ##[add-mask] command.",
		"##[warning]Can't add secret mask for empty string in ##[add-mask] command.",
		"##[warning]be careful",
		"##[error]broken",
		"##[notice]note",
		"##[group]My group",
		"##[endgroup]",
		"plain ::not-a-command:: line",
		"##[warning]printed by the script",
	}, "\n")+"\n" {
		t.Errorf("日志：%q", rec[streamOut])
	}
	// 带换行的值：整个值登记一次，各行（去掉首尾空白）再各登记一次
	if got := string(m.mask([]byte("line1\nline2 | line1 | line2"))); got != "*** | *** | ***" {
		t.Errorf("add-mask 的登记：%q（%v）", got, m.values)
	}
	if len(f.outputs) != 1 || f.outputs["o"] != "v%" {
		t.Errorf("set-output：%v", f.outputs)
	}
	if f.problem != "" {
		t.Errorf("这些都不该让这一步失败：%q", f.problem)
	}
	// 说明至多 4096 个字符
	rec = sinkRecorder{}
	f = testFilter(rec, nil)
	f.WriteOutput(streamOut, []byte("::warning::"+strings.Repeat("告", maxIssueMessage+5)+"\n"))
	f.finish()
	if got := rec[streamOut]; got != "##[warning]"+strings.Repeat("告", maxIssueMessage)+"\n" {
		t.Errorf("说明截到 %d 个字符：%d", maxIssueMessage, len([]rune(got)))
	}
}

// 处理出错：日志里留两行 ##[error]，这一步因此失败（记第一条）；之后的命令照常处理。
func TestCommandFilterCommandErrors(t *testing.T) {
	for _, tc := range []struct{ line, problem string }{
		{"::set-output::v", "Required field 'name' is missing in ##[set-output] command."},
		{"::set-output name=::v", "Required field 'name' is missing in ##[set-output] command."},
		{"::save-state::v", "Required field 'name' is missing in ##[save-state] command."},
		{"::set-env name=A::b", "The `set-env` command is disabled. Please upgrade to using Environment Files"},
		{"::add-path::/opt/bin", "The `add-path` command is disabled. Please upgrade to using Environment Files"},
		{"::echo::maybe", "Invalid echo command value. Possible values can be: 'on', 'off'. Current value is: 'maybe'."},
		{"::echo::", "Required argument value is null or empty."},
	} {
		rec := sinkRecorder{}
		f := testFilter(rec, nil)
		f.WriteOutput(streamOut, []byte(tc.line+"\n::set-output name=after::ok\n"))
		f.finish()
		if !strings.HasPrefix(f.problem, tc.problem) {
			t.Errorf("%q 的问题应是 %q 开头：%q", tc.line, tc.problem, f.problem)
		}
		if !strings.HasPrefix(rec[streamOut], "##[error]Unable to process command '"+tc.line+"' successfully.\n##[error]"+tc.problem) {
			t.Errorf("%q 的日志应是两行错误：%q", tc.line, rec[streamOut])
		}
		if f.outputs["after"] != "ok" {
			t.Errorf("%q：之后的命令照常处理：%v", tc.line, f.outputs)
		}
	}
	// 出了几个错只记第一个
	f := testFilter(nil, nil)
	f.WriteOutput(streamOut, []byte("::set-output::v\n::echo::x\n"))
	f.finish()
	if !strings.HasPrefix(f.problem, "Required field 'name' is missing in ##[set-output]") {
		t.Errorf("记第一条：%q", f.problem)
	}
}

// ACTIONS_ALLOW_UNSECURE_COMMANDS=true：set-env / add-path 生效（改的是之后步骤的环境）；NODE_OPTIONS 照样不许改。
func TestCommandFilterLegacyCommandsAllowed(t *testing.T) {
	rec := sinkRecorder{}
	var setEnv []string
	var addPath []string
	f := testFilter(rec, nil)
	f.allowLegacy = true
	f.setEnv = func(key, value string) { setEnv = append(setEnv, key+"="+value) }
	f.addPath = func(dir string) { addPath = append(addPath, dir) }
	f.WriteOutput(streamOut, []byte("::set-env name=A::b\n::set-env name=NODE_OPTIONS::--require x\n::add-path::/opt/bin\n::set-env::x\n::add-path::\n"))
	f.finish()
	if strings.Join(setEnv, ";") != "A=b" {
		t.Errorf("set-env 生效，NODE_OPTIONS 不改：%v", setEnv)
	}
	if strings.Join(addPath, ";") != "/opt/bin" {
		t.Errorf("add-path 生效：%v", addPath)
	}
	if !strings.Contains(rec[streamOut], "##[error]Can't update NODE_OPTIONS environment variable using ::set-env:: command.\n") {
		t.Errorf("NODE_OPTIONS 的说明：%q", rec[streamOut])
	}
	if !strings.HasPrefix(f.problem, "Required field 'name' is missing in ##[set-env]") {
		t.Errorf("缺名字的照样报错：%q", f.problem)
	}
}

/* ───────── 对着真 shell ───────── */

// 命令行不进日志，要写进日志的照 GitHub 原始日志的写法写；不是命令的行原样保留；stderr 上的命令照样处理；
// ::set-output:: 写的输出后面的步骤取得到（结尾没有换行的那条也算）。
func TestActionsWorkflowCommandsInLog(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"id": "one", "run": strings.Join([]string{
			`echo "::set-output name=from-cmd::hello world"`,
			`echo before`,
			`echo "::add-mask::masked-value-123"`,
			`echo "value=masked-value-123"`,
			`echo "::debug::hidden debug"`,
			`echo "::warning::be careful"`,
			`echo "::error file=app.js,line=3::broken"`,
			`echo "::notice::take note"`,
			`echo "::group::My group"`,
			`echo "inside group"`,
			`echo "::endgroup::"`,
			`echo "plain ::not-a-command:: text"`,
			`echo "##[warning]printed by the script"`,
			`echo "::add-mask::err-secret-42" >&2`,
			`echo "err-secret-42" >&2`,
			`echo "out=err-secret-42"`,
			`printf "::set-output name=last::no-newline"`,
		}, "\n")},
		map[string]any{"id": "two", "run": `echo "cmd=${{ steps.one.outputs.from-cmd }} last=${{ steps.one.outputs.last }}"`},
	}, nil))
	doc := actionsDocOf(t, out)
	if out.Conclusion != "success" || doc.Error != nil {
		t.Fatalf("作业没成功：%s %+v", out.Conclusion, doc.Steps)
	}
	recs, _ := readJobLog(t, out.JobLog)
	want := strings.Join([]string{
		"before",
		"value=***",
		"##[warning]be careful",
		"##[error]broken",
		"##[notice]take note",
		"##[group]My group",
		"inside group",
		"##[endgroup]",
		"plain ::not-a-command:: text",
		"##[warning]printed by the script",
		"out=***",
	}, "\n") + "\n"
	if got := logDataOf(t, recs, 1, streamOut); !strings.HasSuffix(got, want) || strings.Contains(got, "hidden debug") {
		t.Errorf("第 1 步的 stdout：\n got %q\nwant 结尾 %q", got, want)
	}
	if got := logDataOf(t, recs, 1, streamErr); got != "***\n" {
		t.Errorf("第 1 步的 stderr：%q", got)
	}
	if got := logDataOf(t, recs, 2, streamOut); !strings.HasSuffix(got, "cmd=hello world last=no-newline\n") {
		t.Errorf("::set-output:: 写的输出后面的步骤取得到：%q", got)
	}
	// 结果文件（输出尾段）里也没有登记过的值
	for i := range doc.Steps {
		st := actionsStepAt(t, doc, i)
		if tail := actionsStr(st.StdoutTail) + actionsStr(st.StderrTail); strings.Contains(tail, "masked-value-123") || strings.Contains(tail, "err-secret-42") {
			t.Errorf("第 %d 步的输出尾段里不该有登记过的值：%q %q", i+1, actionsStr(st.StdoutTail), actionsStr(st.StderrTail))
		}
	}
}

// ::add-mask:: 登记的值在之后的步骤里也打码，作业级输出里也是 ***；仓库密钥同理。
func TestActionsWorkflowCommandMaskScope(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	h.secrets = map[string]string{"TOKEN": "hunter2-token"}
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"id": "one", "run": "echo '::add-mask::runtime-secret-77'\necho \"v=runtime-secret-77 $TOKEN\" >> \"$GITHUB_OUTPUT\""},
		map[string]any{"name": "later", "run": `echo "later=runtime-secret-77"`},
	}, map[string]any{"env": map[string]any{"TOKEN": "${{ secrets.TOKEN }}"}, "outputs": map[string]any{
		"leak":   "${{ steps.one.outputs.v }}",
		"secret": "${{ secrets.TOKEN }}-suffix",
	}}))
	doc := actionsDocOf(t, out)
	if out.Conclusion != "success" || doc.Error != nil {
		t.Fatalf("作业没成功：%s %+v", out.Conclusion, doc.Steps)
	}
	if doc.Outputs["leak"] != "*** ***" || doc.Outputs["secret"] != "***-suffix" {
		t.Errorf("作业级输出里的密钥与登记过的值都换成 ***：%v", doc.Outputs)
	}
	recs, _ := readJobLog(t, out.JobLog)
	if got := logDataOf(t, recs, 2, streamOut); !strings.HasSuffix(got, "later=***\n") {
		t.Errorf("第 1 步登记的值，第 2 步的输出里也打码：%q", got)
	}
	if tail := actionsStr(actionsStepAt(t, doc, 1).StdoutTail); tail != "later=***\n" {
		t.Errorf("第 2 步的输出尾段：%q", tail)
	}
}

// 处理出错：这一步以 failure 结案（退出码是 0 也一样），说明是那一条错误；continue-on-error 照常接住；
// 进程本身失败时说明还是进程的失败原因，命令的错误记在提醒里。
func TestActionsWorkflowCommandErrorsFailStep(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"name": "no name", "continue-on-error": "true", "run": "echo '::set-output::novalue'"},
		map[string]any{"name": "set-env", "continue-on-error": "true", "run": "echo '::set-env name=X::1'"},
		map[string]any{"name": "add-path", "continue-on-error": "true", "run": "echo '::add-path::/opt/bin'"},
		map[string]any{"name": "bad echo", "continue-on-error": "true", "run": "echo '::echo::maybe'"},
		map[string]any{"name": "failing too", "continue-on-error": "true", "run": "echo '::set-output::x'\nexit 3"},
		map[string]any{"name": "stops here", "run": "echo '::set-output::x'"},
		map[string]any{"name": "after", "run": "echo still ran"},
	}, nil))
	doc := actionsDocOf(t, out)
	if out.Conclusion != "failure" {
		t.Fatalf("第 6 步失败之后作业的结论应是 failure：%s", out.Conclusion)
	}
	st := actionsStepAt(t, doc, 0)
	if st.Outcome != "failure" || st.Conclusion != "success" || st.Error != "Required field 'name' is missing in ##[set-output] command." || st.ExitCode == nil || *st.ExitCode != 0 {
		t.Errorf("::set-output:: 没写名字：outcome failure、被 continue-on-error 接住、退出码 0：%+v", st)
	}
	for i, prefix := range []string{"The `set-env` command is disabled.", "The `add-path` command is disabled.", "Invalid echo command value."} {
		if st := actionsStepAt(t, doc, i+1); st.Outcome != "failure" || !strings.HasPrefix(st.Error, prefix) {
			t.Errorf("第 %d 步：%+v（说明应以 %q 开头）", i+2, st, prefix)
		}
	}
	if st := actionsStepAt(t, doc, 4); st.Outcome != "failure" || st.Error != "" || st.ExitCode == nil || *st.ExitCode != 3 || len(st.Notes) != 1 || !strings.HasPrefix(st.Notes[0], "Required field 'name' is missing in ##[set-output]") {
		t.Errorf("进程本身也失败了：说明是退出码的（error 留空），命令的错误记在提醒里：%+v", st)
	}
	if st := actionsStepAt(t, doc, 5); st.Outcome != "failure" || st.Conclusion != "failure" || st.Error != "Required field 'name' is missing in ##[set-output] command." {
		t.Errorf("第 6 步：outcome 与 conclusion 都是 failure：%+v", st)
	}
	if st := actionsStepAt(t, doc, 6); st.Conclusion != "skipped" {
		t.Errorf("第 7 步记 skipped：%+v", st)
	}
	recs, _ := readJobLog(t, out.JobLog)
	if got := logDataOf(t, recs, 1, streamOut); !strings.HasSuffix(got, "##[error]Unable to process command '::set-output::novalue' successfully.\n##[error]Required field 'name' is missing in ##[set-output] command.\n") {
		t.Errorf("第 1 步的日志：%q", got)
	}
}

// stop-commands：到恢复记号为止的输出都照普通文本进日志（里面的命令不执行），记号不进日志；恢复之后照常。
func TestActionsWorkflowCommandStopCommands(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"id": "one", "run": strings.Join([]string{
			`echo '::stop-commands::MY-TOKEN-123'`,
			`echo '::set-output name=ignored::x'`,
			`echo '::warning::ignored too'`,
			`echo 'plain line'`,
			`echo '::MY-TOKEN-123::'`,
			`echo '::set-output name=resumed::y'`,
			`echo 'token in text: MY-TOKEN-123'`,
		}, "\n")},
		map[string]any{"run": `echo "out=${{ steps.one.outputs.resumed }} ignored=[${{ steps.one.outputs.ignored }}]"`},
	}, nil))
	doc := actionsDocOf(t, out)
	if out.Conclusion != "success" || doc.Error != nil {
		t.Fatalf("作业没成功：%s %+v", out.Conclusion, doc.Steps)
	}
	recs, _ := readJobLog(t, out.JobLog)
	want := "::stop-commands::***\n::set-output name=ignored::x\n::warning::ignored too\nplain line\n::***::\ntoken in text: ***\n"
	if got := logDataOf(t, recs, 1, streamOut); !strings.HasSuffix(got, want) {
		t.Errorf("第 1 步的 stdout：\n got %q\nwant 结尾 %q", got, want)
	}
	if got := logDataOf(t, recs, 2, streamOut); !strings.HasSuffix(got, "out=y ignored=[]\n") {
		t.Errorf("生效期间的 set-output 不算，恢复之后的算：%q", got)
	}
}

// ACTIONS_ALLOW_UNSECURE_COMMANDS=true（作业 env）：::set-env:: / ::add-path:: 生效，改的是之后步骤的环境。
func TestActionsWorkflowCommandLegacyAllowed(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"run": "echo '::set-env name=FROMCMD::yes'\necho '::add-path::/opt/custom-bin'\necho '::set-env name=NODE_OPTIONS::--require x'"},
		map[string]any{"run": `echo "from=$FROMCMD"`},
	}, map[string]any{"env": map[string]any{"ACTIONS_ALLOW_UNSECURE_COMMANDS": "true"}}))
	doc := actionsDocOf(t, out)
	if out.Conclusion != "success" || doc.Error != nil {
		t.Fatalf("作业没成功：%s %+v", out.Conclusion, doc.Steps)
	}
	recs, _ := readJobLog(t, out.JobLog)
	if got := logDataOf(t, recs, 2, streamOut); !strings.HasSuffix(got, "from=yes\n") {
		t.Errorf("::set-env:: 的值在下一步的环境里：%q", got)
	}
	if got := logDataOf(t, recs, 1, streamOut); !strings.HasSuffix(got, "##[error]Can't update NODE_OPTIONS environment variable using ::set-env:: command.\n") {
		t.Errorf("NODE_OPTIONS 不许改，也不让这一步失败：%q", got)
	}
}

// 复合动作的子步骤里写的命令同样处理：输出经动作的 outputs 传出去；处理出错时这个子步骤失败、动作跟着失败。
func TestActionsWorkflowCommandInComposite(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	writeTree(t, h, map[string]string{".github/actions/emit/action.yml": strings.Join([]string{
		"name: Emit",
		"outputs:",
		"  o:",
		"    value: ${{ steps.inner.outputs.k }}",
		"runs:",
		"  using: composite",
		"  steps:",
		"    - id: inner",
		"      run: |",
		"        echo '::set-output name=k::from inner'",
		"        echo '::warning::from inner'",
		"      shell: bash",
		"",
	}, "\n")})
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"id": "emit", "uses": "./.github/actions/emit"},
		map[string]any{"run": `echo "o=${{ steps.emit.outputs.o }}"`},
	}, nil))
	doc := actionsDocOf(t, out)
	if out.Conclusion != "success" || doc.Error != nil {
		t.Fatalf("作业没成功：%s %+v", out.Conclusion, doc.Steps)
	}
	recs, _ := readJobLog(t, out.JobLog)
	// 脚本正文照常印在这一步的日志头里（同 GitHub）；命令行本身不进日志
	if got := logDataOf(t, recs, 1, streamOut); !strings.HasSuffix(got, "##[warning]from inner\n") || strings.Contains(got, "\n::set-output name=k::from inner\n") {
		t.Errorf("第 1 步（动作）的 stdout：%q", got)
	}
	if got := logDataOf(t, recs, 2, streamOut); !strings.HasSuffix(got, "o=from inner\n") {
		t.Errorf("子步骤的 ::set-output:: 经 outputs 传到了下一步：%q", got)
	}

	h = newActionsHarness(t, actionsBasePath(t, "bash"))
	writeTree(t, h, map[string]string{".github/actions/broken/action.yml": strings.Join([]string{
		"name: Broken",
		"runs:",
		"  using: composite",
		"  steps:",
		"    - run: |",
		"        echo 'before'",
		"        echo '::set-output::novalue'",
		"      shell: bash",
		"    - run: echo 'never'",
		"      shell: bash",
		"",
	}, "\n")})
	out = h.mustRun(actionsBashPayload([]any{map[string]any{"uses": "./.github/actions/broken"}}, nil))
	doc = actionsDocOf(t, out)
	st := actionsStepAt(t, doc, 0)
	if out.Conclusion != "failure" || st.Outcome != "failure" || !strings.Contains(st.Error, "Required field 'name' is missing in ##[set-output] command.") {
		t.Fatalf("子步骤的命令处理出错：动作以失败结案并说明原因：%s %+v", out.Conclusion, st)
	}
	recs, _ = readJobLog(t, out.JobLog)
	if got := logDataOf(t, recs, 1, streamOut); !strings.HasSuffix(got, "before\n##[error]Unable to process command '::set-output::novalue' successfully.\n##[error]Required field 'name' is missing in ##[set-output] command.\n") {
		t.Errorf("出错的那两行在日志里、后面的子步骤不再执行：%q", got)
	}
}
