// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package transcript

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func readRecords(t *testing.T, path string) []map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读记录文件：%v", err)
	}
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("记录不是 JSON（%q）：%v", line, err)
		}
		out = append(out, m)
	}
	return out
}

func events(rs []map[string]any) []string {
	out := make([]string, 0, len(rs))
	for _, r := range rs {
		out = append(out, r["event"].(string))
	}
	return out
}

func fixedClock(start time.Time) func() time.Time {
	n := 0
	return func() time.Time {
		n++
		return start.Add(time.Duration(n) * time.Millisecond)
	}
}

func TestRecorderWritesRecordsInOrder(t *testing.T) {
	dir := t.TempDir()
	rec, err := start(dir, "task-1", Info{Source: SourceControlPlane, TaskType: "ci.actions", Repository: "o/r", Workflow: "ci",
		JobName: "build", RunNumber: 3, Steps: []Step{{Index: 0, Name: "Set up job"}, {Index: 1, Name: "build"}}}, fixedClock(time.Date(2026, 12, 17, 0, 30, 0, 0, time.FixedZone("CST", 8*3600))))
	if err != nil {
		t.Fatalf("开始记录：%v", err)
	}
	rec.StepStarted(0, "Set up job")
	rec.Output(0, StreamStdout, []byte("hello "))
	rec.Output(0, StreamStdout, []byte("harmony!\n"))
	rec.Output(0, StreamStderr, []byte("warning\n"))
	rec.StepFinished(0, "Set up job", "success", 12*time.Millisecond)
	rec.StepStarted(1, "build")
	rec.Output(1, StreamStdout, []byte("done\n"))
	rec.StepFinished(1, "build", "failure", 1500*time.Millisecond)
	rec.Finish("reported", "failure", false, "")
	if err := rec.Close(); err != nil {
		t.Fatalf("写记录：%v", err)
	}
	path := filepath.Join(dir, "task-1.ndjson")
	rs := readRecords(t, path)
	want := []string{EventJobStarted, EventStepStarted, EventOutput, EventOutput, EventStepFinished, EventStepStarted, EventOutput, EventStepFinished, EventJobFinished}
	if got := events(rs); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("记录的先后不对：\n得到 %v\n要 %v", got, want)
	}
	first := rs[0]
	if first["v"] != float64(Version) || first["task_id"] != "task-1" || first["source"] != SourceControlPlane || first["repository"] != "o/r" ||
		first["workflow"] != "ci" || first["job_name"] != "build" || first["run_number"] != float64(3) {
		t.Fatalf("任务信息的记录不对：%v", first)
	}
	if first["t"] != "2026-12-17T00:30:00.001+08:00" {
		t.Fatalf("时间要带本地时区与毫秒，得到 %v", first["t"])
	}
	if steps, _ := first["steps"].([]any); len(steps) != 2 || steps[1].(map[string]any)["name"] != "build" || steps[1].(map[string]any)["index"] != float64(1) {
		t.Fatalf("步骤清单不对：%v", first["steps"])
	}
	if _, has := first["run_id"]; has {
		t.Fatalf("来源没有给出的项不带：run_id")
	}
	// 同一步、同一路的两段合成一条；另一路单独一条
	out := rs[2]
	if out["text"] != "hello harmony!\n" || out["stream"] != StreamStdout || out["step_index"] != float64(0) {
		t.Fatalf("输出记录不对：%v", out)
	}
	if rs[3]["text"] != "warning\n" || rs[3]["stream"] != StreamStderr {
		t.Fatalf("另一路的输出记录不对：%v", rs[3])
	}
	// 记录的时间取这一条里最早一段输出到达的时刻（第二次取时钟），不是写出时的时刻
	if rs[2]["t"] != "2026-12-17T00:30:00.003+08:00" {
		t.Fatalf("输出记录的时间不对：%v", rs[2]["t"])
	}
	end := rs[4]
	if end["step"] != "Set up job" || end["conclusion"] != "success" || end["duration_ms"] != float64(12) {
		t.Fatalf("步骤结束的记录不对：%v", end)
	}
	if last := rs[len(rs)-1]; last["outcome"] != "reported" || last["conclusion"] != "failure" || last["is_infra"] != nil {
		t.Fatalf("结束记录不对：%v", last)
	}
	// 文件的权限只有本用户可读写（Windows 上不检查：那里读出来的是一样的位）
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(path); err != nil || fi.Mode().Perm()&0o077 != 0 {
			t.Fatalf("记录文件的权限过宽：%v %v", fi, err)
		}
	}
}

func TestRecorderKeepsRawText(t *testing.T) {
	dir := t.TempDir()
	rec, err := start(dir, "t1", Info{Source: SourceGitHub}, fixedClock(time.Unix(0, 0).UTC()))
	if err != nil {
		t.Fatalf("开始记录：%v", err)
	}
	rec.StepStarted(1, "run")
	rec.Output(1, StreamStdout, []byte("a<b>&\"\x00\nsecond\xff "))
	rec.Finish("reported", "success", false, "")
	if err := rec.Close(); err != nil {
		t.Fatalf("写记录：%v", err)
	}
	rs := readRecords(t, filepath.Join(dir, "t1.ndjson"))
	if len(rs) != 4 {
		t.Fatalf("记录条数不对：%d", len(rs))
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "t1.ndjson"))
	// <、>、& 照原样写；无效的 UTF-8 换成替换字符；NUL 转义
	if !bytes.Contains(raw, []byte(`"text":"a<b>&\"\u0000`)) {
		t.Fatalf("输出的文本要照原样写：%s", raw)
	}
	if rs[2]["text"] != "a<b>&\"\x00\nsecond\ufffd " {
		t.Fatalf("无效的 UTF-8 要换成替换字符：%q", rs[2]["text"])
	}
}

func TestRecorderFlushesWithoutWaitingForTheStep(t *testing.T) {
	dir := t.TempDir()
	rec, err := start(dir, "t1", Info{Source: SourceControlPlane}, time.Now)
	if err != nil {
		t.Fatalf("开始记录：%v", err)
	}
	rec.StepStarted(1, "long running")
	rec.Output(1, StreamStdout, []byte("started\n"))
	// 一步还在跑：这段输出至多 flushDelay 之后就写出来了
	deadline := time.Now().Add(3 * time.Second)
	for {
		b, _ := os.ReadFile(filepath.Join(dir, "t1.ndjson"))
		if bytes.Contains(b, []byte("started")) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("输出没有及时写出：%s", b)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// 结束记录排进去之后，再来的都不收，也不出错
	rec.Finish("reported", "success", false, "")
	rec.Output(1, StreamStdout, []byte("late"))
	rec.StepStarted(2, "late")
	if err := rec.Close(); err != nil {
		t.Fatalf("写记录：%v", err)
	}
	rs := readRecords(t, filepath.Join(dir, "t1.ndjson"))
	if got, want := events(rs), []string{EventJobStarted, EventStepStarted, EventOutput, EventJobFinished}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("结束之后的记录不该写：得到 %v", got)
	}
}

func TestRecorderStopsAtTheOutputLimit(t *testing.T) {
	dir := t.TempDir()
	rec, err := start(dir, "t1", Info{Source: SourceControlPlane}, time.Now)
	if err != nil {
		t.Fatalf("开始记录：%v", err)
	}
	rec.StepStarted(1, "noisy")
	chunk := bytes.Repeat([]byte("x"), chunkBytes)
	for i := 0; i < MaxOutputBytes/chunkBytes+3; i++ {
		rec.Output(1, StreamStdout, chunk)
	}
	// 到了上限：之后的输出不记，步骤事件照记
	rec.StepFinished(1, "noisy", "success", time.Second)
	rec.StepStarted(2, "quiet")
	rec.Output(2, StreamStdout, []byte("not recorded"))
	rec.StepFinished(2, "quiet", "success", time.Second)
	rec.Finish("reported", "success", false, "")
	if err := rec.Close(); err != nil {
		t.Fatalf("写记录：%v", err)
	}
	rs := readRecords(t, filepath.Join(dir, "t1.ndjson"))
	var total int64
	truncatedAt := -1
	for i, r := range rs {
		if r["event"] == EventOutput {
			total += int64(len(r["text"].(string)))
		}
		if r["event"] == EventOutputTruncated && truncatedAt < 0 {
			truncatedAt = i
			if r["limit_bytes"] != float64(MaxOutputBytes) {
				t.Fatalf("上限说明的记录不对：%v", r)
			}
		}
	}
	if total != MaxOutputBytes {
		t.Fatalf("输出的合计应当正好是上限：%d", total)
	}
	if truncatedAt < 0 || rs[truncatedAt+1]["event"] != EventStepFinished || rs[truncatedAt+2]["event"] != EventStepStarted {
		t.Fatalf("到了上限之后步骤事件要照记：%v", events(rs))
	}
	for _, r := range rs[truncatedAt:] {
		if r["event"] == EventOutput {
			t.Fatalf("到了上限之后不该再记输出：%v", events(rs))
		}
	}
}

func TestRecorderAppendsOnSecondAttempt(t *testing.T) {
	dir := t.TempDir()
	for i, outcome := range []string{"failed", "reported"} {
		rec, err := start(dir, "t1", Info{Source: SourceControlPlane, RunAttempt: i + 1}, time.Now)
		if err != nil {
			t.Fatalf("开始记录：%v", err)
		}
		rec.StepStarted(1, "build")
		rec.Finish(outcome, "success", false, "")
		if err := rec.Close(); err != nil {
			t.Fatalf("写记录：%v", err)
		}
	}
	rs := readRecords(t, filepath.Join(dir, "t1.ndjson"))
	if got := events(rs); strings.Join(got, ",") != "job_started,step_started,job_finished,job_started,step_started,job_finished" {
		t.Fatalf("同一个任务再次执行时接着写：%v", got)
	}
	if rs[3]["run_attempt"] != float64(2) {
		t.Fatalf("第二次的记录要带第二次的信息：%v", rs[3])
	}
}

func TestStartRefusesWhatItCannotWriteSafely(t *testing.T) {
	if rec, err := Start("", "t1", Info{}); rec != nil || err != nil {
		t.Fatalf("没有记录目录时不写记录：%v %v", rec, err)
	}
	dir := t.TempDir()
	if rec, err := Start(dir, "../escape", Info{}); rec != nil || err == nil {
		t.Fatalf("任务号里有路径分隔符时不能当文件名：%v %v", rec, err)
	}
	link := filepath.Join(dir, "t1.ndjson")
	if err := os.Symlink(filepath.Join(dir, "elsewhere"), link); err != nil {
		t.Skipf("这台机器上建不了符号链接：%v", err)
	}
	if rec, err := Start(dir, "t1", Info{}); rec != nil || err == nil {
		t.Fatalf("记录文件的位置上是一个链接时不去写：%v %v", rec, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "elsewhere")); !os.IsNotExist(err) {
		t.Fatalf("不应当经链接写到别处")
	}
}

func TestNilRecorderAndSink(t *testing.T) {
	var rec *Recorder
	rec.StepStarted(1, "a")
	rec.StepFinished(1, "a", "success", 0)
	rec.Output(1, StreamStdout, []byte("x"))
	rec.Finish("reported", "success", false, "")
	if err := rec.Close(); err != nil {
		t.Fatalf("没有记录时 Close 返回 nil：%v", err)
	}
	var got []StepEvent
	s := NewSink(nil, func(e StepEvent) { got = append(got, e) }, nil)
	s.Output(1, StreamStdout, nil)
	s.StepStarted(1, "build")
	s.StepFinished(1, "build", "failure")
	if len(got) != 2 || got[0].Finished || got[1].Index != 1 || got[1].Conclusion != "failure" || got[1].Duration < 0 {
		t.Fatalf("步骤事件要交给接收方：%+v", got)
	}
}

func TestSinkScrubAndDurations(t *testing.T) {
	dir := t.TempDir()
	rec, err := Start(dir, "t1", Info{Source: SourceControlPlane})
	if err != nil {
		t.Fatalf("开始记录：%v", err)
	}
	n := 0
	scrub := func(s string) string { n++; return strings.ReplaceAll(s, "hidden-value", "***") }
	s := NewSink(rec, nil, scrub)
	base := time.Date(2026, 12, 17, 1, 0, 0, 0, time.UTC)
	clock := 0
	s.(*sink).now = func() time.Time { clock += 10; return base.Add(time.Duration(clock) * time.Millisecond) }
	s.StepStarted(1, "build")
	s.Output(1, StreamStdout, []byte("x=hidden-value\n"))
	s.Output(1, StreamStdout, []byte(""))
	s.StepFinished(1, "build", "success")
	rec.Finish("reported", "success", false, "")
	if err := rec.Close(); err != nil {
		t.Fatalf("写记录：%v", err)
	}
	rs := readRecords(t, filepath.Join(dir, "t1.ndjson"))
	if len(rs) != 5 || rs[2]["text"] != "x=***\n" {
		t.Fatalf("输出要先经脱敏再写：%v", rs)
	}
	if d := rs[3]["duration_ms"]; d == nil || d.(float64) <= 0 {
		t.Fatalf("步骤的用时按开始到结束算：%v", rs[3])
	}
	// 步骤没有开始过就结束：用时记 0，不出错
	s.StepFinished(7, "unknown", "skipped")
}

// 输出在多字节字符的中间被切开时，没到齐的那一截留到下一段到了再放：记录里的文字是完整的。
func TestSinkKeepsWholeCharacters(t *testing.T) {
	for _, c := range []struct{ in, head, tail string }{
		{"中", "中", ""}, {"a中", "a中", ""}, {"\xe4", "", "\xe4"}, {"ab\xe4\xb8", "ab", "\xe4\xb8"},
		{"\xe4\xb8\xad!", "\xe4\xb8\xad!", ""}, {"\xf0\x9f\x98", "", "\xf0\x9f\x98"}, {"\xf0\x9f\x98\x80", "\xf0\x9f\x98\x80", ""},
		{"ab", "ab", ""}, {"\x80\x80\x80\x80", "\x80\x80\x80\x80", ""}, {"\xf8\x80", "\xf8\x80", ""},
	} {
		head, tail := splitTail([]byte(c.in))
		if string(head) != c.head || string(tail) != c.tail {
			t.Errorf("splitTail(%q) = %q, %q；要 %q, %q", c.in, head, tail, c.head, c.tail)
		}
	}
	dir := t.TempDir()
	rec, err := Start(dir, "t1", Info{Source: SourceControlPlane})
	if err != nil {
		t.Fatalf("开始记录：%v", err)
	}
	s := NewSink(rec, nil, nil)
	s.StepStarted(1, "build")
	s.Output(1, StreamStdout, []byte("你好"))
	s.Output(1, StreamStdout, []byte("\xe4\xb8")) // 「中」的前两个字节
	s.Output(1, StreamStderr, []byte("警"))
	s.Output(1, StreamStdout, []byte("\xad!\n")) // 「中」的最后一个字节接下去
	s.StepFinished(1, "build", "success")
	// 进程在一个字符的中间结束：剩下的一截在步骤结束时照原样放出
	s.StepStarted(2, "cut")
	s.Output(2, StreamStdout, []byte("\xe4\xb8"))
	s.StepFinished(2, "cut", "success")
	rec.Finish("reported", "success", false, "")
	if err := rec.Close(); err != nil {
		t.Fatalf("写记录：%v", err)
	}
	got := map[string]string{}
	for _, r := range readRecords(t, filepath.Join(dir, "t1.ndjson")) {
		if r["event"] == EventOutput {
			got[fmt.Sprint(r["step_index"])+"/"+r["stream"].(string)] += r["text"].(string)
		}
	}
	if len(got) != 3 || got["1/stdout"] != "你好中!\n" || got["1/stderr"] != "警" || got["2/stdout"] != "\uFFFD\uFFFD" {
		t.Fatalf("记录里的文字不对：%q", got)
	}
}

func TestSweepKeepsTheNewestTasks(t *testing.T) {
	dir := t.TempDir()
	touch := func(name string, age time.Duration) {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, time.Now(), time.Now().Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < KeepTasks+3; i++ {
		touch(strings.Repeat("a", i+1)+FileExt, time.Duration(i)*time.Hour)
	}
	touch("old.ndjson", 30*24*time.Hour)
	touch("keep-me.txt", 300*24*time.Hour)
	if got := Sweep(dir, 0, 0); got != 4 {
		t.Fatalf("应当删掉 3 个超出个数的与 1 个过期的，得到 %d", got)
	}
	left, _ := os.ReadDir(dir)
	var names []string
	for _, e := range left {
		names = append(names, e.Name())
	}
	if len(names) != KeepTasks+1 || !strings.Contains(strings.Join(names, " "), "keep-me.txt") {
		t.Fatalf("留下最近 20 个记录与别的文件：%v", names)
	}
	// 只留 2 个、只看 3 小时之内
	if got := Sweep(dir, 2, 3*time.Hour); got != 18 {
		t.Fatalf("应当删掉 18 个，得到 %d", got)
	}
	if got := Sweep(filepath.Join(dir, "missing"), 0, 0); got != 0 {
		t.Fatalf("目录不存在时什么都不做")
	}
	if got := Sweep("", 0, 0); got != 0 {
		t.Fatalf("没有目录时什么都不做")
	}
}
