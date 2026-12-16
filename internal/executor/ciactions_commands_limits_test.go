// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
)

/* ───────── 资源上限 ─────────
 *
 * ::set-output:: 写的输出、::add-mask:: 登记的值都留在 Runner 进程自己的内存里（任务的资源上限管不到它），
 * 所以都有上限。下面按审计复现用例的规模断言修复后的行为。
 */

// errorLineCounter 数日志里的两类错误行（命令处理出错留的那两行），不留内容——超限的命令行很长。
type errorLineCounter struct {
	unable, reason int
}

func (c *errorLineCounter) WriteOutput(stream string, p []byte) {
	switch {
	case bytes.HasPrefix(p, []byte("##[error]Unable to process command")):
		c.unable++
	case bytes.HasPrefix(p, []byte("##[error]::set-output::")):
		c.reason++
	}
}

// lineCounter 数以 prefix 开头的输出段，不留内容。
type lineCounter struct {
	prefix []byte
	n      int
}

func (c *lineCounter) WriteOutput(stream string, p []byte) {
	if bytes.HasPrefix(p, c.prefix) {
		c.n++
	}
}

func outputsBytes(f *commandFilter) (entries, total int) {
	for k, v := range f.outputs {
		entries++
		total += len(k) + len(v)
	}
	return entries, total
}

// ::set-output:: 写的输出合计（名字 + 值）超过上限的那一条不记，按命令处理出错（这一步因此失败）：
// 上限与 GITHUB_OUTPUT 的相同。审计用例的规模是每条 60 KiB、2000 条（修复前全部保留，合计 117 MiB）。
func TestCommandFilterSetOutputByteLimit(t *testing.T) {
	count := &errorLineCounter{}
	f := testFilter(count, nil)
	payload := strings.Repeat("v", 60<<10)
	var chunk bytes.Buffer
	for i := 0; i < 2000; i++ {
		fmt.Fprintf(&chunk, "::set-output name=name%06d::%s\n", i, payload)
	}
	f.WriteOutput(isolation.StreamOut, chunk.Bytes())
	f.finish()
	entries, total := outputsBytes(f)
	if total > actionsFileLimit {
		t.Errorf("保留的输出合计 %d 字节，超过上限 %d", total, actionsFileLimit)
	}
	if entries == 0 || entries == 2000 {
		t.Errorf("只保留超限之前的输出：实际保留 %d 条", entries)
	}
	if want := "::set-output:: 写的输出合计超过 1024 KiB（与 GITHUB_OUTPUT 的上限相同）"; f.problem != want {
		t.Errorf("超限是命令处理错误：%q", f.problem)
	}
	// 超限的每一条都在日志里留两行错误
	if count.unable != 2000-entries || count.reason != 2000-entries {
		t.Errorf("错误行：%d 条命令、%d 条原因，应各为 %d", count.unable, count.reason, 2000-entries)
	}
}

// 条数上限只挡「名字极多、每个都很短」的写法；同名后写的盖先写的，只算一条、字节按盖掉之后的算。
func TestCommandFilterSetOutputCountLimit(t *testing.T) {
	f := testFilter(nil, nil)
	var chunk bytes.Buffer
	for i := 0; i <= maxOutputs; i++ {
		fmt.Fprintf(&chunk, "::set-output name=n%07d::\n", i)
	}
	f.WriteOutput(isolation.StreamOut, chunk.Bytes())
	f.finish()
	if len(f.outputs) != maxOutputs || f.problem != "::set-output:: 写的输出最多 10000 条（自定的上限）" {
		t.Errorf("条数上限：保留 %d 条，问题 %q", len(f.outputs), f.problem)
	}
	// 同名反复写不占条数，合计按最后一次的算
	f = testFilter(nil, nil)
	for i := 0; i < 3; i++ {
		f.WriteOutput(isolation.StreamOut, []byte(fmt.Sprintf("::set-output name=same::%d\n", i)))
	}
	if f.problem != "" || len(f.outputs) != 1 || f.outputs["same"] != "2" || f.outputBytes != len("same")+1 {
		t.Errorf("同名覆盖：%v %d %q", f.outputs, f.outputBytes, f.problem)
	}
	// 大值被小值盖掉之后合计降下来：之后的输出照常放得下
	f = testFilter(nil, nil)
	f.WriteOutput(isolation.StreamOut, []byte("::set-output name=a::"+strings.Repeat("x", actionsFileLimit-10)+"\n"))
	f.WriteOutput(isolation.StreamOut, []byte("::set-output name=a::short\n::set-output name=b::"+strings.Repeat("y", actionsFileLimit-100)+"\n"))
	if f.problem != "" || f.outputs["a"] != "short" || f.outputs["b"] == "" {
		t.Errorf("盖掉之后合计按新的算：%q", f.problem)
	}
}

// 对着真 shell：::set-output:: 写的输出合计超过上限，这一步以 failure 结案（退出码是 0 也一样），说明是超限的那一句。
func TestActionsSetOutputLimitFailsStep(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"name": "too much", "run": strings.Join([]string{
			`v=$(printf '%*s' 60000 '' | tr ' ' v)`,
			`for i in $(seq 1 20); do echo "::set-output name=n$i::$v"; done`,
			`echo done`,
		}, "\n")},
		map[string]any{"name": "after", "run": `echo still ran`},
	}, nil))
	doc := actionsDocOf(t, out)
	st := actionsStepAt(t, doc, 0)
	want := "::set-output:: 写的输出合计超过 1024 KiB（与 GITHUB_OUTPUT 的上限相同）"
	if out.Conclusion != "failure" || st.Outcome != "failure" || st.Conclusion != "failure" || st.Error != want || st.ExitCode == nil || *st.ExitCode != 0 {
		t.Errorf("超限的这一步失败、说明是超限、退出码照记：%s %+v", out.Conclusion, st)
	}
	if next := actionsStepAt(t, doc, 1); next.Conclusion != "skipped" {
		t.Errorf("失败之后没写 if 的步骤记 skipped：%+v", next)
	}
	recs, _ := readJobLog(t, out.JobLog)
	if got := logDataOf(t, recs, 1, streamOut); !strings.HasPrefix(got, "##[error]Unable to process command '::set-output name=n18::") ||
		!strings.Contains(got, "successfully.\n##[error]"+want+"\n") || !strings.HasSuffix(got, "done\n") {
		t.Errorf("第 1 步的日志以超限的两行错误开头、以脚本自己的输出结尾：%d 字节", len(got))
	}
}

// ::add-mask:: 登记的值有条数上限：到了上限的这一条不登记，日志里留一行提醒（这一步不算失败）；之前的值照样挡得住。
func TestCommandFilterAddMaskLimit(t *testing.T) {
	rec := sinkRecorder{}
	var m masker
	f := testFilter(rec, &m)
	var chunk bytes.Buffer
	for i := 0; i < maxMaskValues; i++ {
		fmt.Fprintf(&chunk, "::add-mask::mask-value-%03d\n", i)
	}
	chunk.WriteString("::add-mask::one-too-many\nplain line\n")
	f.WriteOutput(isolation.StreamOut, chunk.Bytes())
	f.finish()
	if len(m.values) != maxMaskValues || m.job != maxMaskValues {
		t.Errorf("登记了 %d 条（作业登记的 %d 条）", len(m.values), m.job)
	}
	want := "::add-mask:: 的值没有登记：" + maskLimitNote() + "。这一条被忽略，之后的输出里它不会被挡住"
	if rec[isolation.StreamOut] != "##[warning]"+want+"\nplain line\n" {
		t.Errorf("日志：%q", rec[isolation.StreamOut])
	}
	if f.problem != "" {
		t.Errorf("到了上限不算命令处理错误：%q", f.problem)
	}
	if got := string(m.mask([]byte("mask-value-000 | one-too-many"))); got != "*** | one-too-many" {
		t.Errorf("之前的值照样挡住，没登记的不挡：%q", got)
	}
}

// 审计用例的规模：1000 条 ::add-mask::、每条 60 KiB（修复前 1000 个值全部留在 Runner 里，合计 59 MiB）。
// 现在登记的值合计不超过 maxMaskBytes，其余每一条留一行提醒。
func TestCommandFilterAddMaskRetainedIsBounded(t *testing.T) {
	warnings := &lineCounter{prefix: []byte("##[warning]")}
	var m masker
	f := &commandFilter{mask: &m, next: warnings, partial: map[string][]byte{}, overlong: map[string]bool{}, outputs: map[string]string{}}
	payload := strings.Repeat("m", 60<<10)
	var chunk bytes.Buffer
	for i := 0; i < 1000; i++ {
		fmt.Fprintf(&chunk, "::add-mask::%08d%s\n", i, payload)
		if chunk.Len() >= 4<<20 {
			f.WriteOutput(isolation.StreamOut, chunk.Bytes())
			chunk.Reset()
		}
	}
	f.WriteOutput(isolation.StreamOut, chunk.Bytes())
	f.finish()
	total := 0
	for _, v := range m.values {
		total += len(v)
	}
	if len(m.values) != 1 || total > maxMaskBytes || m.jobBytes > maxMaskBytes {
		t.Errorf("登记了 %d 个值、合计 %d 字节（上限 %d 条、%d 字节）", len(m.values), total, maxMaskValues, maxMaskBytes)
	}
	if warnings.n != 999 || f.problem != "" {
		t.Errorf("没登记的每一条留一行提醒：%d 行，问题 %q", warnings.n, f.problem)
	}
	if len(m.values) != 1 {
		t.Fatal("第一个值应该登记得上")
	}
	if got := string(m.mask([]byte("x " + m.values[0] + " y"))); got != "x *** y" {
		t.Errorf("登记上的那一个值照样挡住：%q", got)
	}
}

// maskingSink 接在命令处理器后面，输出先打码再收起来（作业日志就是这样接的：ciactions_log.go）；finish 把压着的尾巴放出。
type maskingSink struct {
	mask *masker
	held map[string][]byte
	all  strings.Builder
}

func (s *maskingSink) WriteOutput(stream string, p []byte) {
	if s.held == nil {
		s.held = map[string][]byte{}
	}
	var out []byte
	out, s.held[stream] = s.mask.filter(s.held[stream], p)
	s.all.Write(out)
}

func (s *maskingSink) finish() {
	for stream, held := range s.held {
		s.all.Write(s.mask.release(held))
		s.held[stream] = nil
	}
}

// 作业经输出登记的值到了上限之后：仓库密钥照样登记（它不占上限）；stop-commands 的记号不占这项上限的名额，
// 照样登记——登记满之后记号照样不进日志（两行命令里与普通文本里都是 ***），命令照常生效，也不留提醒。
func TestCommandFilterStopTokenWhenMasksFull(t *testing.T) {
	var m masker
	m.Add("repository-secret")
	rec := &maskingSink{mask: &m}
	f := testFilter(rec, &m)
	var chunk strings.Builder
	for i := 0; i < maxMaskValues; i++ {
		fmt.Fprintf(&chunk, "::add-mask::mask-value-%03d\n", i)
	}
	// 恢复用的那一行写成与登记时一样的记号（恢复命令不分大小写，打码按字节匹配：写法不同的记号挡不住，同 actions/runner）
	chunk.WriteString("::stop-commands::my-stop-token-9\n::warning::paused\n::my-stop-token-9::\nplain my-stop-token-9\n")
	f.WriteOutput(isolation.StreamOut, []byte(chunk.String()))
	f.finish()
	rec.finish()
	// stop-commands 生效期间那一行命令照普通输出走（原样进日志）
	if want := "::stop-commands::***\n::warning::paused\n::***::\nplain ***\n"; rec.all.String() != want {
		t.Errorf("记号不进日志、没有提醒：%q", rec.all.String())
	}
	if f.stopToken != "" || f.problem != "" {
		t.Errorf("stop-commands 照常生效、恢复之后照常处理命令：%q %q", f.stopToken, f.problem)
	}
	if m.job != maxMaskValues {
		t.Errorf("记号不占作业经输出登记的名额：作业登记了 %d 条（应该是 %d 条）", m.job, maxMaskValues)
	}
	if got := string(m.mask([]byte("my-stop-token-9 / repository-secret / mask-value-000"))); got != "*** / *** / ***" {
		t.Errorf("记号、仓库密钥、之前登记的值都挡住：%q", got)
	}
}

// 记号比作业经输出登记的值剩余的额度还长（一条 ::add-mask:: 已经用掉了大部分字节），照样登记：它不占那两个上限的名额。
func TestCommandFilterStopTokenNotBoundedByJobMasks(t *testing.T) {
	var m masker
	rec := &maskingSink{mask: &m}
	f := testFilter(rec, &m)
	used := strings.Repeat("m", maxMaskBytes-2048)
	token := strings.Repeat("t", 8<<10) // 比剩余的 2 KiB 额度长
	f.WriteOutput(isolation.StreamOut, []byte("::add-mask::"+used+"\n::stop-commands::"+token+"\n::"+token+"::\n"))
	f.WriteOutput(isolation.StreamOut, []byte(token+"\n"))
	f.finish()
	rec.finish()
	want := "::stop-commands::" + maskText + "\n::" + maskText + "::\n" + maskText + "\n"
	if rec.all.String() != want {
		t.Errorf("很长的记号照样登记、不进日志：%d 字节（期望 %d 字节）", rec.all.Len(), len(want))
	}
	if m.job != 1 || m.jobBytes > maxMaskBytes || len(m.values) != 2 || f.problem != "" {
		t.Errorf("作业登记了 %d 条、%d 字节；一共登记了 %d 个值；问题 %q", m.job, m.jobBytes, len(m.values), f.problem)
	}
}

// 对着真 shell：::add-mask:: 到了上限，这一步不失败，日志里有一行提醒与一条 Runner 记的注解；仓库密钥照旧打码。
func TestActionsAddMaskLimitIsANote(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	h.secrets = map[string]string{"TOKEN": "hunter2-token"}
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"name": "many masks", "run": strings.Join([]string{
			`for i in $(seq -w 1 100); do echo "::add-mask::mask-value-$i"; done`,
			`echo "::add-mask::one-too-many"`,
			`echo "seen: one-too-many mask-value-001 ${{ secrets.TOKEN }}"`,
		}, "\n")},
	}, nil))
	doc := actionsDocOf(t, out)
	if out.Conclusion != "success" || doc.Error != nil || len(doc.Steps) != 1 || doc.Steps[0].Conclusion != "success" {
		t.Fatalf("到了上限不算失败：%s %+v %+v", out.Conclusion, doc.Error, doc.Steps)
	}
	recs, _ := readJobLog(t, out.JobLog)
	want := "::add-mask:: 的值没有登记：" + maskLimitNote() + "。这一条被忽略，之后的输出里它不会被挡住"
	if got := logDataOf(t, recs, 1, streamOut); got != "##[warning]"+want+"\nseen: one-too-many *** ***\n" {
		t.Errorf("第 1 步的日志：%q", got)
	}
	if len(doc.Annotations) != 1 || doc.Annotations[0].Source != "runner" || doc.Annotations[0].Level != "warning" || doc.Annotations[0].Message != want {
		t.Errorf("提醒同时记一条 Runner 的注解：%+v", doc.Annotations)
	}
}

// 记号自己有条数上限：登记满之后再来一条，这条命令不生效（没有登记的记号挡不住，不能让它生效），
// 日志里留一行提醒，这一步不算失败；前 maxStopTokens 条照常生效、照常不进日志；仓库密钥与作业经输出登记的名额不受影响。
func TestCommandFilterStopTokenCountLimit(t *testing.T) {
	var m masker
	m.Add("repository-secret")
	rec := &maskingSink{mask: &m}
	f := testFilter(rec, &m)
	var chunk strings.Builder
	for i := 0; i < maxStopTokens; i++ {
		// 恢复用的那一行写成与登记时一样的记号（恢复命令不分大小写，打码按字节匹配：写法不同的记号挡不住，同 actions/runner）
		fmt.Fprintf(&chunk, "::stop-commands::token-%06d\n::token-%06d::\n", i, i)
	}
	f.WriteOutput(isolation.StreamOut, []byte(chunk.String()))
	if f.stopToken != "" || f.problem != "" || m.job != 0 || len(m.values) != maxStopTokens+1 {
		t.Fatalf("前 %d 条照常生效：登记了 %d 个值，作业登记 %d 条，问题 %q", maxStopTokens, len(m.values), m.job, f.problem)
	}
	if strings.Contains(rec.all.String(), "##[warning]") || strings.Contains(rec.all.String(), "token-") {
		t.Errorf("前 %d 条不留提醒、记号不进日志", maxStopTokens)
	}
	// 换一个只收这一段的：打码的接收方手里还压着上一段结尾的尾巴（最长的记号少一个字节）
	rec = &maskingSink{mask: &m}
	f.next = rec
	// stop-commands 没有生效：后面的 ::warning:: 照常当命令处理
	f.WriteOutput(isolation.StreamOut, []byte("::stop-commands::one-too-many\n::warning::still processing commands\none-too-many\n"))
	f.finish()
	rec.finish()
	want := "##[warning]::stop-commands:: 的记号没有登记：" + stopTokenLimitNote() + "。这条命令不生效\n" +
		"##[warning]still processing commands\none-too-many\n"
	if f.stopToken != "" || rec.all.String() != want {
		t.Errorf("第 %d 条不生效、留一行提醒：stopToken %q，日志 %q（期望 %q）", maxStopTokens+1, f.stopToken, rec.all.String(), want)
	}
	if f.problem != "" || m.job != 0 || len(m.values) != maxStopTokens+1 {
		t.Errorf("不算命令处理错误、不多登记：%q %d %d", f.problem, m.job, len(m.values))
	}
	if got := string(m.mask([]byte("token-000000 / repository-secret"))); got != "*** / ***" {
		t.Errorf("之前登记的记号与仓库密钥照样挡住：%q", got)
	}
}

// 记号有合计字节数的上限：一条记号比剩下的额度长，不登记，这条命令不生效；它同时是一个仓库密钥时不用再登记，照常生效。
func TestCommandFilterStopTokenByteLimit(t *testing.T) {
	var m masker
	rec := &maskingSink{mask: &m}
	f := testFilter(rec, &m)
	first := strings.Repeat("t", 40<<10)
	second := strings.Repeat("u", 40<<10)
	f.WriteOutput(isolation.StreamOut, []byte("::stop-commands::"+first+"\n::"+first+"::\n"))
	f.WriteOutput(isolation.StreamOut, []byte("::stop-commands::"+second+"\n"))
	f.finish()
	rec.finish() // 很长的记号登记之后，结尾有一截要等收尾才放出来
	if f.stopToken != "" || m.stopTokens != 1 || m.stopBytes != len(first) || f.problem != "" {
		t.Errorf("第二条（合计超过 %d KiB）不生效：登记 %d 条、%d 字节，问题 %q", maxMaskBytes/1024, m.stopTokens, m.stopBytes, f.problem)
	}
	if strings.Count(rec.all.String(), "##[warning]::stop-commands:: 的记号没有登记：") != 1 {
		t.Errorf("没登记的那一条留一行提醒：%d 行", strings.Count(rec.all.String(), "##[warning]::stop-commands:: 的记号没有登记："))
	}
	// 已经登记过的值（仓库密钥）直接算成功：不用再占名额
	f = testFilter(nil, &m)
	m.Add(second)
	f.WriteOutput(isolation.StreamOut, []byte("::stop-commands::"+second+"\n"))
	if f.stopToken != second || m.stopTokens != 1 {
		t.Errorf("同时是仓库密钥的记号照常生效：%q %d", f.stopToken, m.stopTokens)
	}
}

// 对着真 shell：作业把 GITHUB_ENV 写得比上限还大——写它的这一步失败，说明是文件太大；后面的步骤不跑。
func TestActionsFileCommandTooBigFailsStep(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"name": "env too big", "run": strings.Join([]string{
			`printf 'A=' > "$GITHUB_ENV"`,
			`head -c 1048576 /dev/zero | tr '\0' x >> "$GITHUB_ENV"`,
		}, "\n")},
		map[string]any{"name": "after", "run": `echo still ran`},
	}, nil))
	doc := actionsDocOf(t, out)
	st := actionsStepAt(t, doc, 0)
	want := fmt.Sprintf("GITHUB_ENV 超过 %d KiB（文件命令的上限）：这一份不生效", actionsFileLimit/1024)
	if out.Conclusion != "failure" || st.Outcome != "failure" || st.Error != want {
		t.Errorf("文件太大的这一步失败、说明是文件太大：%s %+v", out.Conclusion, st)
	}
	if next := actionsStepAt(t, doc, 1); next.Outcome != "skipped" {
		t.Errorf("后面的步骤不跑：%+v", next)
	}
}
