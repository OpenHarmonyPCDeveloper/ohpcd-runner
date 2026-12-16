// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
)

/* ───────── Runner 自己写进步骤日志的提醒（stepnotice.go） ───────── */

// noticeOut 跑完 stepNotices 并把作业日志收尾，返回日志里步骤输出（解码之后）的全文与这个作业的注解。
func noticeOut(t *testing.T, c *Context, st *actionsStep, res *isolation.RunResult) (string, []annotation) {
	t.Helper()
	lg := newTestJobLog(t, 0)
	r := &actionsRun{stepNumber: 1} // 注解记在正在跑的顶层步骤（这里是第 1 步）名下
	lg.setupEnd()
	lg.stepStart(1, "Run step", "sh -e {0}")
	stepNotices(c, r, st, &stepRun{res: res, exitKnown: true}, lg)
	lg.stepEnd(&stepResult{Number: 1, Outcome: "success", Conclusion: "success"})
	lg.completeStart()
	out, err := lg.finish()
	if err != nil {
		t.Fatal(err)
	}
	recs, _ := readJobLog(t, out)
	var text strings.Builder
	for _, rec := range recs {
		if rec.str("kind") != "out" {
			continue
		}
		data, err := base64.StdEncoding.DecodeString(rec.str("data"))
		if err != nil {
			t.Fatalf("解码日志的输出记录：%v", err)
		}
		text.Write(data)
	}
	return text.String(), r.annotations
}

// hasNotice：全文或注解里有没有某条提醒。
func hasNotice(text string, notes []annotation, want string) bool {
	if strings.Contains(text, want) {
		return true
	}
	for _, n := range notes {
		if strings.Contains(n.Message, want) {
			return true
		}
	}
	return false
}

func noticeStep() *actionsStep {
	return &actionsStep{number: 1, name: "build it", defaultName: "Run step"}
}

// TestStepNoticeOnExit126：步骤以 126 结束时，作业日志里有那条提醒，并记一条注解。
func TestStepNoticeOnExit126(t *testing.T) {
	text, notes := noticeOut(t, &Context{}, noticeStep(), &isolation.RunResult{Code: 126})
	if !strings.Contains(text, "##[warning]"+exitDeniedReminder) {
		t.Errorf("以 126 结束的那一步，日志里应有提醒，实际输出：%q", text)
	}
	// 提醒说「可能是」，不认定是哪一种原因
	for _, want := range []string{"可能是", "代码签名", "预先装好的工具", "脚本", "不受影响"} {
		if !strings.Contains(exitDeniedReminder, want) {
			t.Errorf("提醒文案里应有「%s」：%q", want, exitDeniedReminder)
		}
	}
	found := false
	for _, n := range notes {
		if n.Source == "runner" && n.Message == exitDeniedReminder && n.Step == 1 {
			found = true
		}
	}
	if !found {
		t.Errorf("应记一条 Runner 自己的注解（挂在这一步下），实际 %+v", notes)
	}
}

// TestStepNoticeOnlyFor126：其他退出码（成功、普通失败、127、被信号杀死）都不写这条提醒。
func TestStepNoticeOnlyFor126(t *testing.T) {
	for _, res := range []*isolation.RunResult{
		{Code: 0}, {Code: 1}, {Code: 2}, {Code: 125}, {Code: 127}, {Code: 255},
		{Code: -1, Signal: "killed"},
	} {
		text, notes := noticeOut(t, &Context{}, noticeStep(), res)
		if hasNotice(text, notes, exitDeniedReminder) || hasNotice(text, notes, "126") {
			t.Errorf("退出码 %d 不该有 126 的提醒，实际输出 %q，注解 %+v", res.Code, text, notes)
		}
		if len(notes) != 0 {
			t.Errorf("退出码 %d 不该有注解，实际 %+v", res.Code, notes)
		}
	}
}

// TestStepNoticeNoneWhenProcessDidNotFinishItself：被取消、被杀、超时的步骤不写提醒（结果不是程序自己交回来的）。
func TestStepNoticeNoneWhenProcessDidNotFinishItself(t *testing.T) {
	for _, res := range []*isolation.RunResult{
		{Code: 126, Aborted: true},
		{Code: 126, TimedOut: true},
		{Code: -1, Aborted: true},
	} {
		text, notes := noticeOut(t, &Context{}, noticeStep(), res)
		if hasNotice(text, notes, exitDeniedReminder) {
			t.Errorf("中止 / 超时的步骤（%+v）不该有 126 的提醒，实际输出 %q", res, text)
		}
	}
}

// TestStepNoticeSkippedWithoutProcess：没有起进程的步骤（动作自己判定失败）什么都不写。
func TestStepNoticeSkippedWithoutProcess(t *testing.T) {
	lg := newTestJobLog(t, 0)
	r := &actionsRun{}
	stepNotices(&Context{}, r, noticeStep(), &stepRun{res: nil, exitKnown: false, failReason: "x"}, lg)
	if len(r.annotations) != 0 {
		t.Errorf("没有起进程时不应记注解，实际 %+v", r.annotations)
	}
}

// TestStepNoticeUnsealed：没装上系统调用过滤时，日志里一条警告、一条注解，并告知 Runner（步骤名与原因）。
func TestStepNoticeUnsealed(t *testing.T) {
	var got []string
	c := &Context{Unsealed: func(step, reason string) { got = append(got, step, reason) }}
	res := &isolation.RunResult{Code: 0, Unsealed: true, UnsealedReason: "模拟：装不上"}
	text, notes := noticeOut(t, c, noticeStep(), res)
	if !strings.Contains(text, "##[warning]"+unsealedText("模拟：装不上")) {
		t.Errorf("没装上过滤的那一步，日志里应有提醒，实际输出：%q", text)
	}
	if len(notes) != 1 || notes[0].Level != "warning" || notes[0].Source != "runner" || notes[0].Step != 1 {
		t.Errorf("应记一条警告级别的注解，实际 %+v", notes)
	}
	if strings.Join(got, "|") != "build it|模拟：装不上" {
		t.Errorf("应把步骤名与原因告知 Runner，实际 %q", got)
	}
	if res.Unsealed {
		t.Error("提醒过之后应把标记清掉，外层不再重复")
	}
}

// TestStepNoticeUnsealedThenDenied：同一步既没装上过滤、又以 126 结束：两条提醒都在，Runner 被告知一次。
func TestStepNoticeUnsealedThenDenied(t *testing.T) {
	calls := 0
	c := &Context{Unsealed: func(step, reason string) { calls++ }}
	text, notes := noticeOut(t, c, noticeStep(), &isolation.RunResult{Code: 126, Unsealed: true, UnsealedReason: "r"})
	if !strings.Contains(text, unsealedText("r")) || !strings.Contains(text, exitDeniedReminder) {
		t.Errorf("两条提醒都应在日志里，实际输出：%q", text)
	}
	if len(notes) != 2 || calls != 1 {
		t.Errorf("应有两条注解、告知 Runner 一次，实际注解 %+v，告知 %d 次", notes, calls)
	}
}

// TestCIJobNotice：ci.job 的 shell 步骤没有作业日志，提醒接在失败详情的输出尾部后面。
func TestCIJobNotice(t *testing.T) {
	var got []string
	c := &Context{Unsealed: func(step, reason string) { got = append(got, step, reason) }}
	// 126：提醒接在输出尾部
	if tail := ciJobNotice(c, &isolation.RunResult{Code: 126}, "2/3 build", "sh: line 1: prog: Permission denied\n"); !strings.Contains(tail, "Permission denied") || !strings.Contains(tail, "##[warning]"+exitDeniedReminder) {
		t.Errorf("输出尾部应原有内容加提醒，实际 %q", tail)
	}
	// 其他退出码：原样
	for _, code := range []int{0, 1, 127} {
		if tail := ciJobNotice(c, &isolation.RunResult{Code: code}, "s", "out\n"); tail != "out\n" {
			t.Errorf("退出码 %d 时输出尾部应原样返回，实际 %q", code, tail)
		}
	}
	// 没装上过滤且失败：提醒接在尾部（末尾没有换行时先补一个），并告知 Runner
	tail := ciJobNotice(c, &isolation.RunResult{Code: 1, Unsealed: true, UnsealedReason: "why"}, "1/2 a", "boom")
	if tail != "boom\n##[warning]"+unsealedText("why")+"\n" {
		t.Errorf("没装上过滤且失败时应有提醒，实际 %q", tail)
	}
	if strings.Join(got, "|") != "1/2 a|why" {
		t.Errorf("应把步骤名与原因告知 Runner，实际 %q", got)
	}
	// 没装上过滤但成功：没有失败详情可放，只告知 Runner
	got = nil
	if tail := ciJobNotice(c, &isolation.RunResult{Code: 0, Unsealed: true}, "1/2 a", "fine\n"); tail != "fine\n" || len(got) != 2 {
		t.Errorf("成功时输出应原样返回并告知 Runner，实际 %q，%q", tail, got)
	}
	// 超时、中止：原样，不告知
	got = nil
	for _, r := range []*isolation.RunResult{{Code: 126, TimedOut: true}, {Code: 126, Aborted: true, Unsealed: true}} {
		if tail := ciJobNotice(c, r, "s", "t\n"); tail != "t\n" || got != nil {
			t.Errorf("%+v 应原样返回、不告知，实际 %q，%q", r, tail, got)
		}
	}
	if tail := ciJobNotice(c, nil, "s", "t\n"); tail != "t\n" {
		t.Errorf("没有结果时应原样返回，实际 %q", tail)
	}
}
