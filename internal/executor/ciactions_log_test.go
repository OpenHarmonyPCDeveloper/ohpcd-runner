// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

// 作业日志（PROTOCOL §3.14）的测试：写入器单独测（不起进程，任何平台都跑），再对着真 shell 跑整个执行器——
// 日志的内容与顺序、两个流都进去、虚拟步骤、上限截断、日志文件不在任务目录里、写不成不影响作业。

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"io/fs"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/config"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
)

/* ───────── 读回与核对 ───────── */

const (
	streamOut = isolation.StreamOut
	streamErr = isolation.StreamErr
)

// logRec 是解析出来的一行作业日志。
type logRec struct{ fields map[string]any }

func (r logRec) str(key string) string  { s, _ := r.fields[key].(string); return s }
func (r logRec) num(key string) float64 { n, _ := r.fields[key].(float64); return n }
func (r logRec) has(key string) bool    { _, ok := r.fields[key]; return ok }
func (r logRec) isNull(key string) bool { v, ok := r.fields[key]; return ok && v == nil }

// logFloat 是日志里一个数字字段的值（没有这个键时 ok 为假）。
func logFloat(r logRec, key string) (float64, bool) {
	v, ok := r.fields[key].(float64)
	return v, ok
}

// 每种记录的键：必有的，可有可无的。多一个少一个都算与 PROTOCOL §3.14 不一致。
var logKeys = map[string]struct{ required, optional []string }{
	"header":     {[]string{"v", "kind", "task_id", "job"}, nil},
	"step-start": {[]string{"v", "kind", "step", "phase", "name"}, []string{"shell"}},
	"step-end":   {[]string{"v", "kind", "step", "phase", "outcome", "conclusion", "exit_code"}, []string{"duration_ms"}},
	"out":        {[]string{"v", "kind", "step", "stream", "data"}, []string{"elapsed_ms"}},
	"end":        {[]string{"v", "kind", "truncated"}, nil},
}

func checkLogKeys(t *testing.T, i int, r logRec) {
	t.Helper()
	shape := r.str("kind")
	if shape == "step" {
		shape += "-" + r.str("phase")
	}
	allowed, ok := logKeys[shape]
	if !ok {
		t.Fatalf("第 %d 行的 kind / phase 不认识：%v", i+1, r.fields)
	}
	for _, k := range allowed.required {
		if !r.has(k) {
			t.Errorf("第 %d 行（%s）缺键 %q：%v", i+1, shape, k, r.fields)
		}
	}
	for k := range r.fields {
		known := false
		for _, x := range append(append([]string(nil), allowed.required...), allowed.optional...) {
			known = known || k == x
		}
		if !known {
			t.Errorf("第 %d 行（%s）多出键 %q：%v", i+1, shape, k, r.fields)
		}
	}
	if r.fields["v"] != float64(1) {
		t.Errorf("第 %d 行的 v 应为 1：%v", i+1, r.fields["v"])
	}
}

// readJobLog 把 JobLog 的两段拼起来逐行解析，顺带核对文件本身的形状：以 Head 开头、一行一个 JSON 对象、\n 分隔、
// 没有空行与回车、末尾有换行，每行的键与协议一致。返回解析结果与原始字节。
func readJobLog(t *testing.T, lg *JobLog) (recs []logRec, raw []byte) {
	t.Helper()
	if lg == nil {
		t.Fatal("没有作业日志（Outcome.JobLog 为空）")
	}
	rc, err := lg.Open()
	if err != nil {
		t.Fatalf("打开作业日志：%v", err)
	}
	defer rc.Close()
	raw, err = io.ReadAll(rc)
	if err != nil {
		t.Fatalf("读作业日志：%v", err)
	}
	text := string(raw)
	if len(raw) == 0 || !strings.HasSuffix(text, "\n") {
		t.Fatalf("日志应以换行结尾：%q", text)
	}
	if strings.Contains(text, "\r") {
		t.Fatalf("日志里不该有回车：%q", text)
	}
	if !strings.HasPrefix(text, string(lg.Head)) {
		t.Fatalf("整份日志应以 Head 开头")
	}
	for i, line := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		if line == "" {
			t.Fatalf("第 %d 行是空行", i+1)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("第 %d 行不是 JSON 对象：%q（%v）", i+1, line, err)
		}
		r := logRec{m}
		checkLogKeys(t, i, r)
		recs = append(recs, r)
	}
	return recs, raw
}

// logShape 是一行日志的骨架：header / step<N>:start / step<N>:end / out / end。
func logShape(r logRec) string {
	switch r.str("kind") {
	case "step":
		return "step" + strconv.Itoa(int(r.num("step"))) + ":" + r.str("phase")
	case "out":
		return "out"
	}
	return r.str("kind")
}

// logShapes 是一份日志逐行的骨架（不合并）——写入器直接写出来的记录是确定的，用这个逐条比。
func logShapes(recs []logRec) []string {
	out := make([]string, 0, len(recs))
	for _, r := range recs {
		out = append(out, logShape(r))
	}
	return out
}

// logSkeleton 是一份日志的骨架，连续的 out 并成一条（进程的输出被拆成几条记录取决于管道怎么送，不确定）。
func logSkeleton(recs []logRec) []string {
	out := make([]string, 0, len(recs))
	for _, r := range recs {
		if s := logShape(r); s != "out" || len(out) == 0 || out[len(out)-1] != "out" {
			out = append(out, s)
		}
	}
	return out
}

// logDataOf 把第 step 步、stream 这一路的输出记录解码后拼起来；每条记录解码后不得超过 jobLogChunk。
func logDataOf(t *testing.T, recs []logRec, step int, stream string) string {
	t.Helper()
	var out []byte
	for _, r := range recs {
		if r.str("kind") != "out" || int(r.num("step")) != step || r.str("stream") != stream {
			continue
		}
		data, err := base64.StdEncoding.DecodeString(r.str("data"))
		if err != nil {
			t.Fatalf("第 %d 步的 out 记录解不开：%q", step, r.str("data"))
		}
		if len(data) == 0 || len(data) > jobLogChunk {
			t.Errorf("每条 out 记录解码后应在 1..%d 字节，实际 %d", jobLogChunk, len(data))
		}
		out = append(out, data...)
	}
	return string(out)
}

// logStepRecs 取第 step 步的 start / end 记录。
func logStepRecs(t *testing.T, recs []logRec, step int) (start, end logRec) {
	t.Helper()
	for _, r := range recs {
		if r.str("kind") == "step" && int(r.num("step")) == step {
			if r.str("phase") == "start" {
				start = r
			} else {
				end = r
			}
		}
	}
	if start.fields == nil || end.fields == nil {
		t.Fatalf("日志里第 %d 步缺 start 或 end：%v", step, logSkeleton(recs))
	}
	return start, end
}

func int64PtrOf(n int64) *int64 { return &n }

// assertSameAsResult 核对日志里某一步的 end 记录与结果文件里同一步的值一致（rec 是结果文件里的那一份）。
func assertSameAsResult(t *testing.T, recs []logRec, st stepResult) {
	t.Helper()
	_, end := logStepRecs(t, recs, st.Number)
	if end.str("outcome") != st.Outcome || end.str("conclusion") != st.Conclusion {
		t.Errorf("第 %d 步：日志里的 outcome / conclusion（%s / %s）应与结果文件一致（%s / %s）",
			st.Number, end.str("outcome"), end.str("conclusion"), st.Outcome, st.Conclusion)
	}
	if st.ExitCode == nil {
		if !end.isNull("exit_code") {
			t.Errorf("第 %d 步：没有退出码时 exit_code 应为 null：%v", st.Number, end.fields["exit_code"])
		}
	} else if got, ok := logFloat(end, "exit_code"); !ok || got != float64(*st.ExitCode) {
		t.Errorf("第 %d 步：exit_code 应为 %d：%v", st.Number, *st.ExitCode, end.fields["exit_code"])
	}
	if st.DurationMs == nil {
		if end.has("duration_ms") {
			t.Errorf("第 %d 步：没起进程的步骤不该有 duration_ms：%v", st.Number, end.fields)
		}
	} else if got, ok := logFloat(end, "duration_ms"); !ok || got != float64(*st.DurationMs) {
		t.Errorf("第 %d 步：duration_ms 应为 %d：%v", st.Number, *st.DurationMs, end.fields["duration_ms"])
	}
}

// assertVirtualStep 核对一个虚拟步骤：有 start / end，名字对、不带 shell，outcome / conclusion 都是 want
// （只有它自己出错才是 failure，不取作业结论），exit_code 为 null，带自己那一段的 duration_ms。
func assertVirtualStep(t *testing.T, recs []logRec, step int, name, conclusion string) {
	t.Helper()
	start, end := logStepRecs(t, recs, step)
	if start.str("name") != name || start.has("shell") {
		t.Errorf("第 %d 步的 start 应是 %q、不带 shell：%v", step, name, start.fields)
	}
	if end.str("outcome") != conclusion || end.str("conclusion") != conclusion || !end.isNull("exit_code") {
		t.Errorf("虚拟步骤 %d 的 outcome / conclusion 应为 %q，exit_code 为 null：%v", step, conclusion, end.fields)
	}
	if got, ok := logFloat(end, "duration_ms"); !ok || got < 0 {
		t.Errorf("虚拟步骤 %d 的 end 应带自己那一段的 duration_ms：%v", step, end.fields)
	}
}

// assertLogEnd：首行是唯一的 header，末行是唯一的 end，truncated 如实。
func assertLogEnd(t *testing.T, recs []logRec, truncated bool) {
	t.Helper()
	if len(recs) < 2 {
		t.Fatalf("日志太短：%v", recs)
	}
	for i, r := range recs {
		if (i == 0) != (r.str("kind") == "header") {
			t.Errorf("header 只能是首行这一条，第 %d 行不对：%v", i+1, r.fields)
		}
		if (i == len(recs)-1) != (r.str("kind") == "end") {
			t.Errorf("end 只能是末行这一条，第 %d 行不对：%v", i+1, r.fields)
		}
	}
	if last := recs[len(recs)-1]; last.fields["truncated"] != truncated {
		t.Errorf("末行 truncated 应为 %t：%v", truncated, last.fields)
	}
}

// assertLogOutsideTaskDir：日志正文在任务目录外的辅助目录里，任务目录里没有它；摘要与字节数对得上。
func assertLogOutsideTaskDir(t *testing.T, lg *JobLog, dir *isolation.TaskDir, raw []byte) {
	t.Helper()
	if want := filepath.Join(dir.AuxDir(), jobLogFile); lg.Path != want {
		t.Errorf("日志应在辅助目录里：%s，want %s", lg.Path, want)
	}
	if st, err := os.Stat(lg.Path); err != nil || st.IsDir() {
		t.Errorf("日志正文文件应存在：%v", err)
	}
	_ = filepath.WalkDir(dir.Host, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.Contains(d.Name(), "job-log") {
			t.Errorf("任务目录里不该有日志文件：%s", p)
		}
		return nil
	})
	size, sum, err := lg.Digest()
	sumWant := sha256.Sum256(raw)
	if err != nil || size != int64(len(raw)) || sum != hex.EncodeToString(sumWant[:]) {
		t.Errorf("Digest 应是整份日志的字节数与 sha256：%d %s %v（want %d %s）", size, sum, err, len(raw), hex.EncodeToString(sumWant[:]))
	}
}

/* ───────── 写入器（不起进程） ───────── */

const logTestTaskID = "11111111-1111-4111-8111-111111111111"

func newTestJobLog(t *testing.T, max int64) *jobLog {
	t.Helper()
	dir := &isolation.TaskDir{TaskID: "1111", Host: filepath.Join(t.TempDir(), "task-1111")}
	lg, err := newJobLog(dir, logTestTaskID, "build (linux)", 2, max, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lg.discard)
	return lg
}

func TestJobLogWriterRecordsAndOrder(t *testing.T) {
	lg := newTestJobLog(t, 0)
	clock := time.Now() // 受控的时钟：elapsed_ms 只跟它走，可以断言确切的值
	lg.now = func() time.Time { return clock }
	lg.setupEnd()
	lg.stepStart(1, `Run echo "a" <b>`, "bash -e {0}")
	// 小块的同一路输出攒成一条；换了流先把攒着的写成记录——一条记录里只有一个流，先后不乱
	clock = clock.Add(1500 * time.Millisecond)
	lg.WriteOutput(streamOut, []byte("a"))
	clock = clock.Add(900 * time.Millisecond)
	lg.WriteOutput(streamOut, []byte("b")) // 与上一段攒成一条：elapsed_ms 取其中最早一段到达的时刻（1500）
	lg.WriteOutput(streamErr, []byte("e1"))
	clock = clock.Add(100 * time.Millisecond)
	lg.WriteOutput(streamErr, []byte("e2"))
	big := make([]byte, 20*1024)
	for i := range big {
		big[i] = byte(i)
	}
	lg.WriteOutput(streamOut, big) // 20 KiB：拆成 8 KiB + 8 KiB + 4 KiB
	clock = clock.Add(250 * time.Millisecond)
	lg.WriteOutput(streamErr, []byte{0xfb, 0xff})
	lg.stepEnd(&stepResult{Number: 1, Outcome: "success", Conclusion: "success", DurationMs: int64PtrOf(1234), ExitCode: intPtrOf(0)})
	lg.completeStart()
	lg.setupFailed() // 这一步的输出都成功，但两个虚拟步骤各自出了错
	lg.completeFailed()
	out, err := lg.finish()
	if err != nil {
		t.Fatal(err)
	}
	recs, raw := readJobLog(t, out)
	// 步骤数是 2：Complete job 的编号是 3
	wantShape := []string{"header", "step0:start", "step0:end", "step1:start", "out", "out", "out", "out", "out", "out", "step1:end", "step3:start", "step3:end", "end"}
	if got := logShapes(recs); !reflect.DeepEqual(got, wantShape) {
		t.Fatalf("记录的顺序不对：\n got %v\nwant %v", got, wantShape)
	}
	// 原始字节：一行一个对象，键的顺序与协议示例一致；引号与尖括号原样（不转义成 \u003c 之类）
	for _, line := range []string{
		`{"v":1,"kind":"header","task_id":"` + logTestTaskID + `","job":"build (linux)"}` + "\n",
		`{"v":1,"kind":"step","step":0,"phase":"start","name":"Set up job"}` + "\n",
		`{"v":1,"kind":"step","step":1,"phase":"start","name":"Run echo \"a\" <b>","shell":"bash -e {0}"}` + "\n",
		`{"v":1,"kind":"out","step":1,"stream":"out","data":"` + base64.StdEncoding.EncodeToString([]byte("ab")) + `","elapsed_ms":1500}` + "\n",
		`{"v":1,"kind":"out","step":1,"stream":"err","data":"` + base64.StdEncoding.EncodeToString([]byte("e1e2")) + `","elapsed_ms":2400}` + "\n",
		`{"v":1,"kind":"out","step":1,"stream":"err","data":"+/8=","elapsed_ms":2750}` + "\n",
		`{"v":1,"kind":"step","step":1,"phase":"end","outcome":"success","conclusion":"success","duration_ms":1234,"exit_code":0}` + "\n",
		`{"v":1,"kind":"step","step":3,"phase":"start","name":"Complete job"}` + "\n",
		`{"v":1,"kind":"end","truncated":false}` + "\n",
	} {
		if !strings.Contains("\n"+string(raw), "\n"+line) {
			t.Errorf("日志里缺这一行（或写法不一样）：%s实际（前 600 字节）：\n%.600s", line, raw)
		}
	}
	// 两路各自的内容与先后：ab → e1e2 → 20 KiB 的三段 → 标准 base64 的 +/（不是 URL 安全的 -_）；
	// 每条的 elapsed_ms 是其中最早一段输出到达时距本步骤开始的毫秒数
	var outs []string
	for _, r := range recs {
		if r.str("kind") != "out" {
			continue
		}
		data, _ := base64.StdEncoding.DecodeString(r.str("data"))
		outs = append(outs, r.str("stream")+":"+strconv.Itoa(len(data))+":"+string(data[:min(len(data), 4)])+":"+
			strconv.FormatFloat(r.num("elapsed_ms"), 'f', -1, 64))
	}
	wantOuts := []string{"out:2:ab:1500", "err:4:e1e2:2400", "out:8192:" + string(big[:4]) + ":2500", "out:8192:" + string(big[8192:8196]) + ":2500",
		"out:4096:" + string(big[16384:16388]) + ":2500", "err:2:\xfb\xff:2750"}
	if !reflect.DeepEqual(outs, wantOuts) {
		t.Errorf("输出记录的流、长度与顺序不对：\n got %q\nwant %q", outs, wantOuts)
	}
	// 虚拟步骤的结论只看它们自己出没出错：标了出错的才是 failure，不跟步骤的 success 走
	assertVirtualStep(t, recs, 0, "Set up job", "failure")
	assertVirtualStep(t, recs, 3, "Complete job", "failure")
	if recs[0].str("task_id") != logTestTaskID || recs[0].str("job") != "build (linux)" {
		t.Errorf("header 不对：%v", recs[0].fields)
	}
	assertLogEnd(t, recs, false)
	// 收尾之后文件已关（Windows 上没关的文件读不了也删不掉）
	if _, err := os.ReadFile(out.Path); err != nil {
		t.Errorf("收尾后日志正文应可读：%v", err)
	}
	lg.discard() // 收过尾再放一次也不出事
}

// logTestMax 是上限测试用的上限：留给其余记录的 jobLogTailRoom 与末行之外，再给 about 这么多字节写输出与步骤记录。
func logTestMax(about int) int64 {
	return int64(jobLogTailRoom+jobLogEndRoom) + int64(about)
}

// outBytesOf 是日志里 out 记录一共写了多少字节（含换行）。
func outBytesOf(raw []byte) int {
	n := 0
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.Contains(line, `"kind":"out"`) {
			n += len(line) + 1
		}
	}
	return n
}

// assertOutFillsBudget：输出记录把留给它的额度用满了——写了 outBudget 以内，再多装 3 个字节的输出（base64 多 4 个字符）
// 就放不下。before 是输出记录之前已经落定的字节数。
func assertOutFillsBudget(t *testing.T, lg *jobLog, before int64, raw []byte) {
	t.Helper()
	got, budget := outBytesOf(raw), int(lg.outLimitLocked()-before)
	// 最后一条记录如果正好在 8 KiB 的边界上收满，剩下的一点零头装不下任何一个字节，最多空出一条空记录那么长
	// （elapsed_ms 的位数按最长的算）
	empty := outRecordLen(len(lg.prefix), 0, len(`,"elapsed_ms":`)+19)
	if got > budget || got+empty+4 <= budget {
		t.Errorf("输出记录应把额度用满：写了 %d 字节，额度 %d", got, budget)
	}
}

// 上限按整份日志文件的字节数计（PROTOCOL §3.14）。输出记到 outLimitLocked 为止——上限减去留给超限之后其余步骤记录的
// jobLogTailRoom、末行与 Set up job 的 end；之后的输出不再收，截断的日志同样不超过上限。
func TestJobLogWriterLimit(t *testing.T) {
	type write struct {
		stream string
		n      int
	}
	const about = 3000 // 留给输出与步骤记录的额度：比一条记录（8 KiB）小，一条记录装不下就截
	cases := []struct {
		name      string
		writes    []write
		truncated bool
	}{
		{"没到上限", []write{{streamOut, 60}, {streamOut, 30}}, false},
		{"一次写超了：额度用满就截", []write{{streamOut, 20000}}, true},
		{"先到上限再写：之后的一概不收", []write{{streamOut, 20000}, {streamOut, 50}}, true},
		// 一次写入里到了上限：手头攒着的、凑成整条的都先落盘，剩下的额度照样收满再截。
		// 这一条曾经提前判了截断，最后的额度白白丢掉
		{"一次写入中途到了上限：额度收满再截", []write{{streamOut, 100}, {streamOut, 20000}}, true},
		{"两个流交错：一路到了上限，另一路之后的也不再收", []write{{streamOut, 100}, {streamErr, 100}, {streamOut, 20000}, {streamErr, 5}}, true},
	}
	wantShape := []string{"header", "step0:start", "step0:end", "step1:start", "out", "step1:end", "step3:start", "step3:end", "end"}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			max := logTestMax(about)
			lg := newTestJobLog(t, max)
			lg.stepStart(1, "s", "sh")
			before := lg.size
			for _, w := range c.writes {
				lg.WriteOutput(w.stream, bytes.Repeat([]byte(map[string]string{streamOut: "x", streamErr: "e"}[w.stream]), w.n))
			}
			lg.stepEnd(&stepResult{Number: 1, Outcome: "failure", Conclusion: "success"})
			lg.completeStart()
			out, err := lg.finish()
			if err != nil {
				t.Fatal(err)
			}
			recs, raw := readJobLog(t, out)
			assertLogEnd(t, recs, c.truncated)
			// 截断只丢输出：步骤的 start / end、虚拟步骤、末行照写（输出被拆成几条不在这里比）
			if got := logSkeleton(recs); !reflect.DeepEqual(got, wantShape) {
				t.Errorf("超限后其余记录应照写：%v", got)
			}
			// 整份日志（含留在内存里的开头几条）不超过上限
			if int64(len(raw)) > max {
				t.Errorf("整份日志 %d 字节，超过上限 %d", len(raw), max)
			}
			if !c.truncated {
				if got := logDataOf(t, recs, 1, streamOut); got != strings.Repeat("x", 90) {
					t.Errorf("没到上限的输出应原样保留，实际 %q", got)
				}
				return
			}
			assertOutFillsBudget(t, lg, before, raw)
			// 额度真的用上了：文件写到了距上限不到 jobLogTailRoom 的地方
			if int64(len(raw)) < max-int64(jobLogTailRoom) {
				t.Errorf("输出应记到距上限还差 %d 字节为止，整份日志只有 %d 字节（上限 %d）", jobLogTailRoom, len(raw), max)
			}
			if got := logDataOf(t, recs, 1, streamOut); !strings.HasPrefix(got, strings.Repeat("x", 100)) || strings.Trim(got, "x") != "" {
				t.Errorf("留下的应是 stdout 开头的部分，实际 %d 字节", len(got))
			}
			if strings.Contains(c.name, "两个流") {
				if got := logDataOf(t, recs, 1, streamErr); got != strings.Repeat("e", 100) {
					t.Errorf("超限之前到的 stderr 应原样保留，实际 %q", got)
				}
			}
		})
	}
}

// 截断之后作业照常进行：后面的步骤仍有 start / end，只是不再记输出。
func TestJobLogWriterLimitKeepsLaterRecords(t *testing.T) {
	max := logTestMax(3000)
	lg := newTestJobLog(t, max)
	lg.stepStart(1, "noisy", "")
	lg.WriteOutput(streamOut, bytes.Repeat([]byte("y"), 20000))
	lg.stepEnd(&stepResult{Number: 1, Outcome: "success", Conclusion: "success"})
	lg.stepStart(2, "quiet", "")
	lg.WriteOutput(streamOut, []byte("after"))
	lg.stepEnd(&stepResult{Number: 2, Outcome: "success", Conclusion: "success"})
	lg.completeStart()
	out, err := lg.finish()
	if err != nil {
		t.Fatal(err)
	}
	recs, raw := readJobLog(t, out)
	assertLogEnd(t, recs, true)
	if int64(len(raw)) > max {
		t.Errorf("整份日志 %d 字节，超过上限 %d", len(raw), max)
	}
	want := []string{"header", "step0:start", "step0:end", "step1:start", "out", "step1:end", "step2:start", "step2:end", "step3:start", "step3:end", "end"}
	if got := logShapes(recs); !reflect.DeepEqual(got, want) {
		t.Errorf("截断后的记录：\n got %v\nwant %v", got, want)
	}
	assertVirtualStep(t, recs, 0, "Set up job", "success")
	assertVirtualStep(t, recs, 3, "Complete job", "success")
}

// 超限之后的步骤记录写的是留给它们的那 8 KiB。之后的步骤太多、连它也放不下时，放不下的步骤整对 start / end 都不写：
// 写下的每一步仍然成对、按序，整份日志始终不超过上限，末行一定有，truncated 如实。
func TestJobLogWriterFileStaysWithinLimit(t *testing.T) {
	const steps = 400 // 一步两条记录三百字节上下：四百步放不进 8 KiB
	max := logTestMax(3000)
	dir := &isolation.TaskDir{TaskID: "1111", Host: filepath.Join(t.TempDir(), "task-1111")}
	lg, err := newJobLog(dir, logTestTaskID, "build (linux)", steps, max, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lg.discard)
	lg.stepStart(1, "noisy", "")
	lg.WriteOutput(streamOut, bytes.Repeat([]byte("x"), 20000))
	lg.stepEnd(&stepResult{Number: 1, Outcome: "success", Conclusion: "success"})
	for i := 2; i <= steps; i++ {
		lg.stepStart(i, "step "+strconv.Itoa(i), "")
		lg.WriteOutput(streamErr, []byte("late")) // 超限之后的输出不收，步骤记录照写
		lg.stepEnd(&stepResult{Number: i, Outcome: "success", Conclusion: "success"})
	}
	lg.completeStart()
	out, err := lg.finish()
	if err != nil {
		t.Fatal(err)
	}
	recs, raw := readJobLog(t, out)
	assertLogEnd(t, recs, true)
	if int64(len(raw)) > max {
		t.Errorf("整份日志 %d 字节，超过上限 %d", len(raw), max)
	}
	if int64(len(raw)) < max-1024 {
		t.Errorf("步骤记录应一直写到快满上限为止，整份日志只有 %d 字节（上限 %d）", len(raw), max)
	}
	// 每一步要么 start / end 都有，要么都没有；写下的步骤是从 1 起连续的一段，后面的放不下了
	started, ended := map[int]bool{}, map[int]bool{}
	for _, r := range recs {
		if r.str("kind") != "step" {
			continue
		}
		if r.str("phase") == "start" {
			started[int(r.num("step"))] = true
		} else {
			ended[int(r.num("step"))] = true
		}
	}
	last := 0
	for k := 1; k <= steps+1; k++ {
		if started[k] != ended[k] {
			t.Errorf("第 %d 步只有 start 或只有 end：start %t / end %t", k, started[k], ended[k])
		}
		if started[k] {
			if k != last+1 {
				t.Errorf("写下的步骤应从 1 起连续，第 %d 步之前有空缺（上一条是第 %d 步）", k, last)
			}
			last = k
		}
	}
	if last < 2 || last >= steps {
		t.Errorf("超限之后应写下前面若干步、放不下后面的：最后写下的是第 %d 步（共 %d 步）", last, steps)
	}
	// 输出只在第 1 步名下
	if got := logSkeleton(recs); got[3] != "step1:start" || got[4] != "out" || got[5] != "step1:end" {
		t.Errorf("输出记录应只跟在第 1 步的 start 之后：%v", got[:6])
	}
	assertVirtualStep(t, recs, 0, "Set up job", "success")
}

// 留位置用的几个数要靠得住：stepEndRoom 不小于实际写出的任何一条 end 记录，outRecordLen 与真正写出来的 out 记录等长，
// outDataRoom 给出的字节数恰好装得下、再多 3 个字节就装不下。
func TestJobLogRecordRooms(t *testing.T) {
	took, code := int64(math.MaxInt64), math.MinInt
	for _, outcome := range []string{"success", "failure", "cancelled", "skipped", "timed_out"} {
		for _, conclusion := range []string{"success", "failure", "cancelled", "skipped", "timed_out"} {
			line := mustLine(logStepEnd{V: 1, Kind: jobLogKindStep, Step: 1234, Phase: jobLogPhaseEnd,
				Outcome: outcome, Conclusion: conclusion, DurationMs: &took, ExitCode: &code})
			if len(line) > stepEndRoom(1234) {
				t.Errorf("stepEndRoom(1234) = %d，装不下 %d 字节的 end 记录", stepEndRoom(1234), len(line))
			}
		}
	}
	if line := mustLine(logEnd{V: 1, Kind: jobLogKindEnd, Truncated: true}); len(line) > jobLogEndLineLen {
		t.Errorf("jobLogEndLineLen = %d，装不下 %d 字节的末行", jobLogEndLineLen, len(line))
	}

	lg := newTestJobLog(t, 0)
	clock := time.Now() // 受控的时钟：每条记录的 elapsed_ms 都是 7，结尾字段的长度就是确定的
	lg.now = func() time.Time { return clock }
	lg.stepStart(12, "s", "")
	clock = clock.Add(7 * time.Millisecond)
	prefixLen, tail := len(lg.prefix), len(`,"elapsed_ms":7`)
	sizes := []int{1, 2, 3, 4, 5, 100, 8191, 8192}
	for _, n := range sizes {
		lg.WriteOutput(streamErr, bytes.Repeat([]byte("z"), n))
		lg.flushLocked() // 每次写入各成一条记录，好逐条比长度
	}
	lg.stepEnd(&stepResult{Number: 12, Outcome: "success", Conclusion: "success"})
	lg.completeStart()
	out, err := lg.finish()
	if err != nil {
		t.Fatal(err)
	}
	_, raw := readJobLog(t, out)
	i := 0
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.Contains(line, `"kind":"out"`) {
			continue
		}
		if i >= len(sizes) {
			t.Fatalf("out 记录比预期的 %d 条多", len(sizes))
		}
		if want := outRecordLen(prefixLen, sizes[i], tail); len(line)+1 != want {
			t.Errorf("%d 个字节的输出写成 %d 字节，outRecordLen 算的是 %d", sizes[i], len(line)+1, want)
		}
		i++
	}
	for _, tl := range []int{0, tail} { // 不带 elapsed_ms（0）与带（15）两种长度都要算得准
		for room := 0; room < 60000; room += 7 {
			n := outDataRoom(room, prefixLen, tl)
			if n > 0 && outRecordLen(prefixLen, n, tl) > room {
				t.Errorf("还能写 %d 字节时给了 %d 个字节，写下去要 %d 字节", room, n, outRecordLen(prefixLen, n, tl))
			}
			if outRecordLen(prefixLen, n+3, tl) <= room {
				t.Errorf("还能写 %d 字节时只给了 %d 个字节，再多 3 个也放得下", room, n)
			}
		}
	}
}

// elapsedOf 是第 step 步各条 out 记录的 elapsed_ms（按先后；不带的记作 -1）。
func elapsedOf(recs []logRec, step int) []int64 {
	var out []int64
	for _, r := range recs {
		if r.str("kind") == "out" && int(r.num("step")) == step {
			ms, ok := logFloat(r, "elapsed_ms")
			if !ok {
				out = append(out, -1)
				continue
			}
			out = append(out, int64(ms))
		}
	}
	return out
}

// assertElapsedMs：每条 out 记录都带 elapsed_ms（距本步骤开始的毫秒数：整数、不为负），同一步里按先后单调不减。
// 不比较具体的数值——真实进程的输出什么时候到不由测试决定。
func assertElapsedMs(t *testing.T, recs []logRec) {
	t.Helper()
	last, seen := map[int]float64{}, 0
	for _, r := range recs {
		if r.str("kind") != "out" {
			continue
		}
		seen++
		got, ok := logFloat(r, "elapsed_ms")
		if !ok || got < 0 || got != math.Trunc(got) {
			t.Errorf("out 记录应带不为负的整数 elapsed_ms：%v", r.fields)
			continue
		}
		step := int(r.num("step"))
		if prev, has := last[step]; has && got < prev {
			t.Errorf("第 %d 步的 elapsed_ms 应单调不减：%d 之后出现了 %d", step, int64(prev), int64(got))
		}
		last[step] = got
	}
	if seen == 0 {
		t.Error("日志里没有 out 记录，无从核对 elapsed_ms")
	}
}

// out 记录带 elapsed_ms（PROTOCOL §3.14）：这段输出到达时距本步骤开始的毫秒数。每一步从自己的 start 从头算；
// 攒成一条的记录取其中最早一段到达的时刻；拿不到起点（步骤还没开始，不应该出现）时不带这个字段。
func TestJobLogWriterElapsedMs(t *testing.T) {
	lg := newTestJobLog(t, 0)
	clock := time.Now()
	lg.now = func() time.Time { return clock }
	lg.stepStart(1, "first", "")
	lg.WriteOutput(streamOut, []byte("a"))
	clock = clock.Add(300 * time.Millisecond)
	lg.WriteOutput(streamOut, []byte("b")) // 与上一段攒成一条：0，不是 300
	clock = clock.Add(700 * time.Millisecond)
	lg.WriteOutput(streamErr, []byte("e")) // 换了流：先把 out 那条写下（0），这条从现在起算
	lg.stepEnd(&stepResult{Number: 1, Outcome: "success", Conclusion: "success"})
	clock = clock.Add(5 * time.Second)
	lg.stepStart(2, "second", "")
	lg.WriteOutput(streamOut, []byte("p")) // 下一步从头算：0
	clock = clock.Add(42 * time.Millisecond)
	lg.WriteOutput(streamErr, []byte("q"))
	lg.stepEnd(&stepResult{Number: 2, Outcome: "success", Conclusion: "success"})
	lg.completeStart()
	out, err := lg.finish()
	if err != nil {
		t.Fatal(err)
	}
	recs, _ := readJobLog(t, out)
	if got := logDataOf(t, recs, 1, streamOut); got != "ab" {
		t.Fatalf("同一路的小块输出应攒成一条，实际 %q", got)
	}
	for _, c := range []struct {
		step int
		want []int64
	}{{1, []int64{0, 1000}}, {2, []int64{0, 42}}} {
		if got := elapsedOf(recs, c.step); !reflect.DeepEqual(got, c.want) {
			t.Errorf("第 %d 步各条 out 记录的 elapsed_ms：%v，want %v", c.step, got, c.want)
		}
	}
	assertElapsedMs(t, recs)

	// 拿不到起点：不带这个字段。起点在「将来」（时钟往回走了）也不会是负数，记作 0
	lg = newTestJobLog(t, 0)
	lg.stepStart(1, "s", "")
	lg.stepAt = time.Time{}
	lg.WriteOutput(streamOut, []byte("orphan"))
	lg.stepAt = clock.Add(time.Hour)
	lg.WriteOutput(streamErr, []byte("backwards"))
	lg.stepEnd(&stepResult{Number: 1, Outcome: "success", Conclusion: "success"})
	lg.completeStart()
	out, err = lg.finish()
	if err != nil {
		t.Fatal(err)
	}
	recs, _ = readJobLog(t, out)
	if got := elapsedOf(recs, 1); !reflect.DeepEqual(got, []int64{-1, 0}) {
		t.Errorf("没有起点时不应带 elapsed_ms，时钟往回走时应为 0：%v", got)
	}
}

// 输出怎么切块到达不由 Runner 决定（管道不是按 8 KiB 的整倍数给的，Windows 与 Linux 上就不一样）：不管怎么切、
// 两个流怎么交错，日志文件都不超过上限，留下的输出是开头的那一段（先后与内容不变），并且把留给输出的额度用满。
func TestJobLogWriterLimitUnderRandomChunking(t *testing.T) {
	root := t.TempDir() // 一个种子一份日志、各用各的辅助目录：不为每个种子建一次临时目录
	limits := []int64{65536, 65535, 65537, 100000}
	buf := make([]byte, 32768)
	for seed := 0; seed < 300; seed++ {
		rnd := rand.New(rand.NewSource(int64(seed)))
		max := limits[seed%len(limits)]
		dir := &isolation.TaskDir{TaskID: "1111", Host: filepath.Join(root, "task-"+strconv.Itoa(seed))}
		lg, err := newJobLog(dir, logTestTaskID, "build (linux)", 1, max, nil)
		if err != nil {
			t.Fatal(err)
		}
		lg.stepStart(1, "noisy", "bash")
		before := lg.size
		// 写够上限的 3 倍：每个字节是递增的计数，读回来就能看出先后的内容有没有乱
		seq, written := 0, int64(0)
		var pattern []int
		for written < 3*max {
			n := 1 + rnd.Intn(len(buf))
			for i := 0; i < n; i++ {
				buf[i], seq = byte(seq), seq+1
			}
			stream := streamOut
			if rnd.Intn(3) == 0 {
				stream = streamErr
			}
			lg.WriteOutput(stream, buf[:n])
			written += int64(n)
			pattern = append(pattern, n)
		}
		lg.stepEnd(&stepResult{Number: 1, Outcome: "success", Conclusion: "success"})
		lg.completeStart()
		out, err := lg.finish()
		if err != nil {
			t.Fatal(err)
		}
		recs, raw := readJobLog(t, out)
		assertLogEnd(t, recs, true)
		if int64(len(raw)) > max {
			t.Fatalf("seed %d（上限 %d）：整份日志 %d 字节，超过上限；切块：%v", seed, max, len(raw), pattern)
		}
		assertOutFillsBudget(t, lg, before, raw)
		if got := logSkeleton(recs); !reflect.DeepEqual(got, []string{"header", "step0:start", "step0:end", "step1:start", "out", "step1:end", "step2:start", "step2:end", "end"}) {
			t.Fatalf("seed %d：记录的顺序不对：%v", seed, got)
		}
		var got []byte
		for _, r := range recs {
			if r.str("kind") != "out" {
				continue
			}
			data, err := base64.StdEncoding.DecodeString(r.str("data"))
			if err != nil || len(data) == 0 || len(data) > jobLogChunk {
				t.Fatalf("seed %d：out 记录解码后应在 1..%d 字节：%q（%v）", seed, jobLogChunk, r.str("data"), err)
			}
			got = append(got, data...)
		}
		// 留下的是开头的一段：第 i 个字节应是 byte(i)
		for i, b := range got {
			if b != byte(i) {
				t.Fatalf("seed %d：第 %d 个字节是 %#x（应 %#x）：先后的内容乱了", seed, i, b, byte(i))
			}
		}
	}
}

func TestJobLogWriterMarkerTextInOutput(t *testing.T) {
	// 输出里出现与记录一模一样的文字不影响解析：它只在 data 里
	lg := newTestJobLog(t, 0)
	lg.stepStart(1, "s", "")
	fake := "{\"v\":1,\"kind\":\"end\",\"truncated\":true}\n{\"v\":1,\"kind\":\"header\",\"task_id\":\"fake\",\"job\":\"fake\"}\n"
	lg.WriteOutput(streamOut, []byte(fake))
	lg.stepEnd(&stepResult{Number: 1, Outcome: "success", Conclusion: "success"})
	lg.completeStart()
	out, err := lg.finish()
	if err != nil {
		t.Fatal(err)
	}
	recs, _ := readJobLog(t, out)
	assertLogEnd(t, recs, false)
	for _, r := range recs {
		if r.str("job") == "fake" {
			t.Errorf("输出里的假 header 不该被当成记录：%v", r.fields)
		}
	}
	if got := logDataOf(t, recs, 1, streamOut); got != fake {
		t.Errorf("输出应原样保留：%q", got)
	}
}

func TestJobLogWriterWriteFailure(t *testing.T) {
	lg := newTestJobLog(t, 0)
	lg.stepStart(1, "s", "")
	_ = lg.f.Close() // 盘满之类的写失败：之后一律写不进去
	lg.WriteOutput(streamOut, []byte("late"))
	lg.stepEnd(&stepResult{Number: 1, Outcome: "success", Conclusion: "success"})
	lg.stepStart(2, "s2", "")
	lg.WriteOutput(streamErr, []byte("nope"))
	lg.completeStart()
	if out, err := lg.finish(); err == nil || out != nil {
		t.Errorf("写不进去的日志不该交出去：%v %v", out, err)
	}
	lg.discard() // 再放一次也不出事
}

func TestJobLogWriterNilIsSafe(t *testing.T) {
	var lg *jobLog
	lg.setupEnd()
	lg.stepStart(1, "s", "sh")
	lg.stepEnd(&stepResult{Number: 1})
	lg.completeStart()
	lg.WriteOutput(streamOut, []byte("x"))
	lg.discard()
	if lg.sink() != nil {
		t.Error("没有日志就不该给隔离后端接合并输出入口")
	}
	if out, err := lg.finish(); out != nil || err != nil {
		t.Errorf("没有日志就没有东西可交：%v %v", out, err)
	}
}

func TestJobLogWriterDefaultLimitAndExistingFile(t *testing.T) {
	lg := newTestJobLog(t, 0)
	if lg.max != config.DefaultJobLogMaxBytes {
		t.Errorf("上限缺省应是 %d，实际 %d", config.DefaultJobLogMaxBytes, lg.max)
	}
	// 目录里已经有一个同名文件：不去覆盖，当作建不出来
	dir := &isolation.TaskDir{TaskID: "2222", Host: filepath.Join(t.TempDir(), "task-2222")}
	if err := os.MkdirAll(dir.AuxDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	existing := filepath.Join(dir.AuxDir(), jobLogFile)
	if err := os.WriteFile(existing, []byte("someone else's"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := newJobLog(dir, "2222", "j", 1, 0, nil); err == nil {
		t.Error("已有同名文件时应建不出来")
	}
	if data, _ := os.ReadFile(existing); string(data) != "someone else's" {
		t.Errorf("不该覆盖已有的文件：%q", data)
	}
}

func TestLogShell(t *testing.T) {
	for _, c := range []struct {
		shell   string
		windows bool
		want    string
	}{
		{"bash -e {0}", false, "bash -e {0}"},
		{"pwsh", true, "pwsh"},
		{"", false, "bash"},
		{"", true, "pwsh"},
	} {
		if got := logShell(c.shell, c.windows); got != c.want {
			t.Errorf("logShell(%q, windows=%t) = %q，want %q", c.shell, c.windows, got, c.want)
		}
	}
}
