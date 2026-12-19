// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// 取一行命令收集到的注解（不起作业：r 为 nil，注解记在处理器自己身上）。
func annotationsOf(lines ...string) []annotation {
	f := testFilter(nil, &masker{})
	for _, line := range lines {
		f.WriteOutput(streamOut, []byte(line+"\n"))
	}
	f.finish()
	return f.annotations
}

// 工作流命令 ::warning:: / ::error:: / ::notice:: 各记一条注解；行与列按 actions/runner 的 ValidateLinesAndColumns 整理。
func TestAnnotationCommandLinesAndColumns(t *testing.T) {
	cases := []struct {
		name string
		line string
		want annotation
	}{
		{"文件、行、列、标题都给了", "::error file=app.js,line=10,col=5,endLine=10,endColumn=7,title=Boom::broken",
			annotation{Level: "failure", Message: "broken", Path: "app.js", StartLine: intPtrOf(10), EndLine: intPtrOf(10),
				StartColumn: intPtrOf(5), EndColumn: intPtrOf(7), Title: "Boom", Source: "command"}},
		{"只给了起始行；warning 的等级还是 warning", "::warning line=3::careful",
			annotation{Level: "warning", Message: "careful", StartLine: intPtrOf(3), Source: "command"}},
		{"只给了结束行：起始行按结束行算", "::error endLine=4::x",
			annotation{Level: "failure", Message: "x", StartLine: intPtrOf(4), EndLine: intPtrOf(4), Source: "command"}},
		{"只给了结束列：起始列按结束列算", "::error line=4,endColumn=6::x",
			annotation{Level: "failure", Message: "x", StartLine: intPtrOf(4), StartColumn: intPtrOf(6), EndColumn: intPtrOf(6), Source: "command"}},
		{"只给了结束行和列：起始行先补上，列留着", "::error endLine=2,col=5::x",
			annotation{Level: "failure", Message: "x", StartLine: intPtrOf(2), EndLine: intPtrOf(2), StartColumn: intPtrOf(5), Source: "command"}},
		{"没有起始行却给了列：列与结束列都去掉", "::error col=5,endColumn=6::x",
			annotation{Level: "failure", Message: "x", Source: "command"}},
		{"起始行与结束行不同却给了列：列与结束列都去掉", "::error line=1,endLine=2,col=3::x",
			annotation{Level: "failure", Message: "x", StartLine: intPtrOf(1), EndLine: intPtrOf(2), Source: "command"}},
		{"起始行与结束行的写法不同（5 与 05）也算不同：列去掉，行按整数记", "::error line=5,endLine=05,col=1::x",
			annotation{Level: "failure", Message: "x", StartLine: intPtrOf(5), EndLine: intPtrOf(5), Source: "command"}},
		{"结束行比起始行小：两个行都去掉", "::error line=9,endLine=3::x",
			annotation{Level: "failure", Message: "x", Source: "command"}},
		{"结束列比起始列小：两个列都去掉，行留着", "::error line=2,col=7,endColumn=3::x",
			annotation{Level: "failure", Message: "x", StartLine: intPtrOf(2), Source: "command"}},
		{"起始行不是数字：按只给了结束行处理", "::error line=abc,endLine=4::x",
			annotation{Level: "failure", Message: "x", StartLine: intPtrOf(4), EndLine: intPtrOf(4), Source: "command"}},
		{"行号不是数字：丢掉", "::error line=abc::x",
			annotation{Level: "failure", Message: "x", Source: "command"}},
		{"首尾空白与负号都认（int.TryParse）", "::error line= -7,endLine=-1::x",
			annotation{Level: "failure", Message: "x", StartLine: intPtrOf(-7), EndLine: intPtrOf(-1), Source: "command"}},
		{"notice 带标题", "::notice title=Deprecation::soon",
			annotation{Level: "notice", Message: "soon", Title: "Deprecation", Source: "command"}},
		{"旧写法（##[命令 属性=值;…]）也记", "##[warning file=a.js;line=1;col=2]legacy message",
			annotation{Level: "warning", Message: "legacy message", Path: "a.js", StartLine: intPtrOf(1), StartColumn: intPtrOf(2), Source: "command"}},
		{"说明里的转义还原", "::error title=A%2CB::x%0Ay",
			annotation{Level: "failure", Message: "x\ny", Title: "A,B", Source: "command"}},
	}
	for _, tc := range cases {
		got := annotationsOf(tc.line)
		if len(got) != 1 || !reflect.DeepEqual(got[0], tc.want) {
			t.Errorf("%s：%q\n got %+v\nwant %+v", tc.name, tc.line, got, tc.want)
		}
	}
	// 说明至多 4096 个字符（同 actions/runner）
	if got := annotationsOf("::warning::" + strings.Repeat("告", maxIssueMessage+5)); len(got) != 1 || len([]rune(got[0].Message)) != maxIssueMessage {
		t.Errorf("注解的说明截到 %d 个字符：%d", maxIssueMessage, len(got))
	}
	// stop-commands 生效期间的行是普通输出：不记
	if got := annotationsOf("::stop-commands::PAUSE-9", "::error::ignored", "::PAUSE-9::", "::error::seen"); len(got) != 1 || got[0].Message != "seen" {
		t.Errorf("stop-commands 期间的命令不记注解，恢复之后照记：%+v", got)
	}
	// 普通输出、别的命令、没有注解的命令不记
	if got := annotationsOf("plain text", "::debug::hidden", "::group::g", "::set-output name=a::b", "::not-a-command::x"); len(got) != 0 {
		t.Errorf("这些都不该记注解：%+v", got)
	}
}

// Runner 自己写进日志的错误与提醒各记一条注解（同 actions/runner 的 context.Error / context.Warning）；
// 命令处理出错是两条错误。
func TestAnnotationRunnerNotes(t *testing.T) {
	got := annotationsOf("::set-output::v")
	want := []annotation{
		{Level: "failure", Message: "Unable to process command '::set-output::v' successfully.", Source: "runner"},
		{Level: "failure", Message: "Required field 'name' is missing in ##[set-output] command.", Source: "runner"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("命令处理出错：\n got %+v\nwant %+v", got, want)
	}
	got = annotationsOf("::add-mask::", "::add-matcher::", "::remove-matcher owner=a::b.json")
	want = []annotation{
		{Level: "warning", Message: "Can't add secret mask for empty string in ##[add-mask] command.", Source: "runner"},
		{Level: "warning", Message: "File path must be specified.", Source: "runner"},
		{Level: "warning", Message: "Either specify an owner name or a file path in ##[remove-matcher] command. Both values cannot be set.", Source: "runner"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("只提醒不失败的几种：\n got %+v\nwant %+v", got, want)
	}
}

// 问题匹配器的一次命中是一条注解：行、列只认不带符号的非负整数，code 去掉首尾空白，文件按 fromPath 所在的目录补；
// 没有说明、或者级别不支持的命中不记（那一行照普通输出走）。
func TestAnnotationMatcherHit(t *testing.T) {
	root := t.TempDir()
	run := matcherRun(t, root)
	run.stepNumber = 3
	run.matchers.add(mustMatchers(t, matcherFileJSON(`{"owner":"py","pattern":[{"regexp":"^(.*):(\\d+):(\\d+): (.*)$","file":1,"line":2,"column":3,"code":4,"message":4}],"fromPath":"build/compile.log"}`)))
	rec := sinkRecorder{}
	f := matcherFilter(run, rec)
	f.WriteOutput(streamOut, []byte("app.py:12:7: undefined name\nnotes.md: x:1: bad\n"))
	f.finish()
	want := []annotation{
		{Level: "failure", Message: "undefined name", Path: "build/app.py", StartLine: intPtrOf(12), StartColumn: intPtrOf(7), Code: "undefined name", Step: 3, Source: "matcher"},
	}
	if !reflect.DeepEqual(run.annotations, want) {
		t.Errorf("命中的注解：\n got %+v\nwant %+v", run.annotations, want)
	}
	if rec[streamOut] != "##[error]app.py:12:7: undefined name\nnotes.md: x:1: bad\n" {
		t.Errorf("日志：%q", rec[streamOut])
	}
	// 文件是绝对路径、在工作目录里：写成相对工作目录的路径；在工作目录外面的原样保留
	inside := filepath.ToSlash(filepath.Join(root, "src", "deep", "a.ts"))
	outside := filepath.ToSlash(filepath.Join(filepath.Dir(root), "elsewhere.js"))
	run.matchers.add(mustMatchers(t, matcherFileJSON(`{"owner":"abs","pattern":[{"regexp":"^(.*)$","file":1,"message":1}]}`)))
	rec = sinkRecorder{}
	f = matcherFilter(run, rec)
	f.WriteOutput(streamOut, []byte(inside+"\n"+outside+"\n"))
	f.finish()
	if run.annotations[1].Path != "src/deep/a.ts" || run.annotations[2].Path != outside {
		t.Errorf("文件的写法：%+v", run.annotations[1:])
	}
	for s, want := range map[string]*int{"12": intPtrOf(12), "0": intPtrOf(0), "": nil, "-1": nil, " 1": nil, "1a": nil, "١٢": nil} {
		if got := issueNumber(&s); !reflect.DeepEqual(got, want) {
			t.Errorf("issueNumber(%q) = %v，want %v", s, got, want)
		}
	}
	if got := issueNumber(nil); got != nil {
		t.Errorf("没有取到：%v", got)
	}
}

// 注解里的文件：相对路径原样；工作目录里的绝对路径改成相对路径；`..` 到工作目录外面的原样保留。
func TestAnnotationFileInsideWorkspace(t *testing.T) {
	root := t.TempDir()
	run := matcherRun(t, root)
	f := matcherFilter(run, sinkRecorder{})
	for _, tc := range []struct{ file, want string }{
		{"src/b.js", "src/b.js"},
		{filepath.ToSlash(filepath.Join(root, "src", "b.js")), "src/b.js"},
		{"../c.js", "../c.js"},
		{filepath.ToSlash(filepath.Join(filepath.Dir(root), "other", "d.js")), filepath.ToSlash(filepath.Join(filepath.Dir(root), "other", "d.js"))},
	} {
		f.WriteOutput(streamOut, []byte("::error file="+tc.file+"::x\n"))
	}
	f.finish()
	var got []string
	for _, a := range run.annotations {
		got = append(got, a.Path)
	}
	if want := []string{"src/b.js", "src/b.js", "../c.js", filepath.ToSlash(filepath.Join(filepath.Dir(root), "other", "d.js"))}; !reflect.DeepEqual(got, want) {
		t.Errorf("文件的写法：%v\nwant %v", got, want)
	}
}

// 每个作业最多记 50 条，超出的只计数。
func TestAnnotationPerJobLimit(t *testing.T) {
	run := matcherRun(t, t.TempDir())
	f := matcherFilter(run, sinkRecorder{})
	for i := 0; i < maxAnnotationsPerJob+12; i++ {
		f.WriteOutput(streamOut, []byte("::notice::n\n"))
	}
	f.finish()
	if len(run.annotations) != maxAnnotationsPerJob || run.annotationsDropped != 12 {
		t.Errorf("上限：记下 %d 条、丢弃 %d 条，want %d / 12", len(run.annotations), run.annotationsDropped, maxAnnotationsPerJob)
	}
	// 不起作业时记在处理器自己身上，上限相同
	got := annotationsOf(strings.Repeat("::notice::n\n", maxAnnotationsPerJob+3))
	if len(got) != maxAnnotationsPerJob {
		t.Errorf("处理器自己的上限：%d", len(got))
	}
}

// 结果文件整体超预算：先把注解的文字截短，再从最后一条往前丢，丢的条数记在 annotations_dropped 里；步骤不动。
func TestFitResultAnnotations(t *testing.T) {
	doc := &jobResult{Conclusion: "failure", Outputs: map[string]string{}, Error: strPtr("x")}
	for i := 0; i < maxAnnotationsPerJob; i++ {
		doc.Annotations = append(doc.Annotations, annotation{Level: "warning", Message: strings.Repeat("告", maxIssueMessage), Source: "command"})
	}
	fitResult(doc)
	if compactSize(doc) > actionsResultBudget {
		t.Errorf("过预算：%d 字节", compactSize(doc))
	}
	if n := len(doc.Annotations) + doc.AnnotationsDropped; n != maxAnnotationsPerJob || len(doc.Annotations) == 0 {
		t.Errorf("留下 %d 条、丢弃 %d 条：合计应是 %d", len(doc.Annotations), doc.AnnotationsDropped, maxAnnotationsPerJob)
	}
	for i, a := range doc.Annotations {
		if len([]rune(a.Message)) > maxAnnotationText {
			t.Errorf("第 %d 条的说明没有截短：%d", i, len([]rune(a.Message)))
		}
	}
	// 文字截短就够了的时候一条不丢；步骤不动
	doc = &jobResult{Conclusion: "success", Outputs: map[string]string{"a": "keep"},
		Steps:       []stepResult{{Number: 1, Name: "n", Conclusion: "success"}},
		Annotations: make([]annotation, maxAnnotationsPerJob)}
	for i := range doc.Annotations {
		doc.Annotations[i] = annotation{Level: "notice", Message: strings.Repeat("x", 3000), Source: "command"}
	}
	if compactSize(doc) <= actionsResultBudget {
		t.Fatal("构造的文档应当超预算")
	}
	fitResult(doc)
	if compactSize(doc) > actionsResultBudget {
		t.Errorf("过预算：%d 字节", compactSize(doc))
	}
	if len(doc.Annotations) != maxAnnotationsPerJob || doc.AnnotationsDropped != 0 || len([]rune(doc.Annotations[0].Message)) != maxAnnotationText ||
		len(doc.Steps) != 1 || doc.Outputs["a"] != "keep" {
		t.Errorf("注解只截不丢、步骤与输出不动：%d 条（丢弃 %d）首条 %d 字符 steps=%+v outputs=%v",
			len(doc.Annotations), doc.AnnotationsDropped, len([]rune(doc.Annotations[0].Message)), doc.Steps, doc.Outputs)
	}
}

// 真的跑一步：三种来源的注解都进结果文件，记在出现它的那一步名下；说明里的密钥打码；键名与 GitHub 检查结果里注解的字段一致。
func TestActionsAnnotationsInResult(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	h.secrets = map[string]string{"TOKEN": "hunter2-token"}
	writeTree(t, h, map[string]string{
		"tsc.json": matcherFileJSON(`{"owner":"tsc","pattern":[{"regexp":"^error in (.*)\\((\\d+),(\\d+)\\): (.*)$","file":1,"line":2,"column":3,"message":4}]}`),
	})
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"id": "one", "run": strings.Join([]string{
			"echo '::add-matcher::tsc.json'",
			"echo 'error in src/app.ts(12,5): cannot find name x'",
			`echo "::error file=src/app.js,line=3,col=1,endColumn=2,title=Broken::this is broken"`,
			`echo "::notice title=Hint::take note"`,
			`echo "::warning::the token is ${{ secrets.TOKEN }}"`,
		}, "\n")},
		map[string]any{"name": "second", "run": `echo "##[warning]legacy form"` + "\n" + `echo plain`},
	}, nil))
	doc := actionsDocOf(t, out)
	if out.Conclusion != "success" || doc.Error != nil {
		t.Fatalf("作业没成功：%s %+v", out.Conclusion, doc.Steps)
	}
	want := []annotation{
		{Level: "failure", Message: "cannot find name x", Path: "src/app.ts", StartLine: intPtrOf(12), StartColumn: intPtrOf(5), Step: 1, Source: "matcher"},
		{Level: "failure", Message: "this is broken", Path: "src/app.js", StartLine: intPtrOf(3), StartColumn: intPtrOf(1), EndColumn: intPtrOf(2), Title: "Broken", Step: 1, Source: "command"},
		{Level: "notice", Message: "take note", Title: "Hint", Step: 1, Source: "command"},
		{Level: "warning", Message: "the token is ***", Step: 1, Source: "command"},
		{Level: "warning", Message: "legacy form", Step: 2, Source: "command"},
	}
	if !reflect.DeepEqual(doc.Annotations, want) || doc.AnnotationsDropped != 0 {
		t.Errorf("注解：\n got %+v\nwant %+v（丢弃 %d 条）", doc.Annotations, want, doc.AnnotationsDropped)
	}
	if raw := string(h.file(actionsDefaultPath)); strings.Contains(raw, "hunter2") {
		t.Errorf("结果文件里有密钥的明文")
	} else if !strings.Contains(raw, `"annotation_level": "failure"`) || !strings.Contains(raw, `"start_line": 12`) || !strings.Contains(raw, `"path": "src/app.ts"`) {
		t.Errorf("结果文件里的键名：%s", raw)
	}
}

// 没有注解的作业：结果文件里没有 annotations 这一项（annotations_dropped 也不出现）。
func TestActionsNoAnnotationsKey(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	out := h.mustRun(actionsBashPayload([]any{map[string]any{"run": "echo hello"}}, nil))
	if out.Conclusion != "success" {
		t.Fatalf("作业没成功：%s", out.Conclusion)
	}
	if doc := actionsDocOf(t, out); doc.Annotations != nil || doc.AnnotationsDropped != 0 {
		t.Errorf("不该有注解：%+v", doc.Annotations)
	}
	if raw := string(h.file(actionsDefaultPath)); strings.Contains(raw, "annotation") {
		t.Errorf("结果文件里不该出现 annotations：%s", raw)
	}
}

// 进程以非零的退出码结束的那一步：Runner 自己记一条说明（同 actions/runner 的写法），记在这一步名下；作业级的 error 是
// 「步骤 N（…）以退出码 X 失败」，JobErrorStepExitCode 认得出它。不是进程退出造成的失败（文件命令出错，退出码是 0）没有这一条。
func TestActionsStepNoteForExitCode(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash", "sh"))
	out := h.mustRun(actionsPayload([]any{
		map[string]any{"name": "broken", "run": "exit 3", "shell": "sh"},
	}, nil))
	doc := actionsDocOf(t, out)
	want := []annotation{{Level: "failure", Message: fmt.Sprintf(NoteExitCode, 3), Step: 1, Source: "runner"}}
	if !reflect.DeepEqual(doc.Annotations, want) {
		t.Errorf("注解：\n got %+v\nwant %+v", doc.Annotations, want)
	}
	if doc.Error == nil || *doc.Error != "步骤 1（broken）以退出码 3 失败" {
		t.Fatalf("作业级的 error = %v", doc.Error)
	}
	if code, ok := JobErrorStepExitCode(*doc.Error); !ok || code != 3 {
		t.Errorf("JobErrorStepExitCode(%q) = %d, %v", *doc.Error, code, ok)
	}

	out = h.mustRun(actionsPayload([]any{
		map[string]any{"name": "legacy", "run": "echo '::set-env::x'", "shell": "sh"},
	}, nil))
	doc = actionsDocOf(t, out)
	for _, a := range doc.Annotations {
		if a.Source == "runner" && strings.HasPrefix(a.Message, "Process completed with exit code") {
			t.Errorf("不是进程退出造成的失败，不记「以退出码结束」的说明：%+v", doc.Annotations)
		}
	}
	if doc.Error == nil {
		t.Fatalf("作业应该失败")
	}
	if _, ok := JobErrorStepExitCode(*doc.Error); ok {
		t.Errorf("JobErrorStepExitCode(%q) 不该认成以退出码失败", *doc.Error)
	}
}

func TestJobErrorStepExitCode(t *testing.T) {
	for why, want := range map[string]int{
		"步骤 3（Compile and run）以退出码 2 失败":                    2,
		"步骤 3（以退出码 4 失败）以退出码 2 失败":                          2,
		"步骤 3（）以退出码 -1 失败":                                  -1,
		"步骤 3（" + strings.Repeat("长", 300) + "）以退出码 128 失败": 128,
	} {
		if code, ok := JobErrorStepExitCode(why); !ok || code != want {
			t.Errorf("JobErrorStepExitCode(%q) = %d, %v，want %d", why, code, ok, want)
		}
	}
	for _, why := range []string{
		"", "操作已被取消", "作业超时（上限 10m0s）：步骤 2（x）被终止", "步骤 2（x）超时（上限 1m0s）",
		"步骤 2（x）：run 求值失败", "步骤 2（x）：没有退出码", "步骤 2（x）以退出码 失败", "x 以退出码 2 失败", "步骤 2（x）以退出码 2",
	} {
		if code, ok := JobErrorStepExitCode(why); ok {
			t.Errorf("JobErrorStepExitCode(%q) = %d，不该认成以退出码失败", why, code)
		}
	}
}

// 作业级的 error 是「步骤 N（…）超时（上限 …）」时，取出这一步的展示名与上限的分钟数；展示名里带括号、带同样的字样也对。
func TestJobErrorStepTimeout(t *testing.T) {
	for why, want := range map[string][2]string{
		"步骤 3（Compile and run）超时（上限 5 分钟）": {"Compile and run", "5"},
		"步骤 3（超时（上限 1 分钟））超时（上限 2 秒）":      {"超时（上限 1 分钟）", "0.033333333"},
		"步骤 3（）超时（上限 90 秒）":                {"", "1.5"},
		"步骤 12（x）超时（上限 1 小时）":              {"x", "60"},
		"步骤 2（y）超时（上限 3 秒）":                {"y", "0.05"},
	} {
		name, minutes, ok := JobErrorStepTimeout(why)
		if !ok || name != want[0] || minutes != want[1] {
			t.Errorf("JobErrorStepTimeout(%q) = %q, %q, %v，want %q, %q", why, name, minutes, ok, want[0], want[1])
		}
	}
	for _, why := range []string{
		"", "操作已被取消", "作业超时（上限 10m0s）：步骤 2（x）被终止", "步骤 2（x）以退出码 2 失败", "步骤 2（x）超时",
		"步骤 2（x）超时（上限 五分钟）", "步骤 2（x）超时（上限 5 分钟", "步骤 x（y）超时（上限 5 分钟）", "x 超时（上限 5 分钟）",
	} {
		if _, _, ok := JobErrorStepTimeout(why); ok {
			t.Errorf("JobErrorStepTimeout(%q) 不该认成步骤超时", why)
		}
	}
	for message, want := range map[string]bool{
		"The action 'Compile and run' has timed out after 5 minutes.": true,
		"The action '' has timed out after 0.03 minutes.":             true,
		"The job has exceeded the maximum execution time.":            false,
		"Process completed with exit code 2.":                         false,
		"":                                                            false,
		"The action 'x' has timed out after 5 minutes":                false,
		"Download action repository timed out.":                       false,
	} {
		if got := IsStepTimeoutNote(message); got != want {
			t.Errorf("IsStepTimeoutNote(%q) = %v，want %v", message, got, want)
		}
	}
}
