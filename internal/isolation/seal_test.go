// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package isolation

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/seal"
)

// 工作目录后端与系统调用过滤的接入：不依赖平台的几条（握手结果的解读、开关关闭、没有接入、声明不装过滤、
// 装过滤的程序起不来）。真正装上过滤、装不上之后重新启动这两条要启动 seal 子命令，在 seal_linux_test.go 里。

// quietCommand 返回一条「立刻正常退出」的命令：测试程序自己，只让它列一下测试名（一个都不运行）。
func quietCommand(t *testing.T) []string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return []string{self, "-test.list=^$"}
}

func runQuiet(t *testing.T, b *WorkspaceBackend, taskID string, spec RunSpec) (*RunResult, *TaskDir) {
	t.Helper()
	dir, err := b.Prepare(taskID)
	if err != nil {
		t.Fatal(err)
	}
	if spec.Command == nil {
		spec.Command = quietCommand(t)
	}
	if spec.Env == nil {
		spec.Env = b.BaseEnv()
	}
	if spec.Timeout == 0 {
		spec.Timeout = 60 * time.Second
	}
	res, err := b.Run(context.Background(), dir, spec)
	if err != nil {
		t.Fatalf("这一步应以正常的结果交回，实际是错误：%v", err)
	}
	return res, dir
}

// 握手结果的解读：「已装好」；「失败」与原因；一个字节都没写到管道就关了；不认识的字节。
func TestWaitSealedOutcomes(t *testing.T) {
	for _, c := range []struct {
		name   string
		write  string // 写进状态管道的内容；写完就关
		wantOK bool
		want   string // reason 里应有的内容
	}{
		{name: "已装好", write: "+", wantOK: true},
		{name: "失败与原因", write: "-内核不支持 seccomp\n", want: "seal 子命令：内核不支持 seccomp"},
		{name: "没有报告就退出", write: "", want: "没有报告握手"},
		{name: "原因太长也不撑爆", write: "-" + strings.Repeat("长", 5000) + "\n", want: "seal 子命令："},
		{name: "不认识的字节", write: "?", want: "seal 子命令："},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			// 在协程里写：管道的缓冲区不大（Windows 上只有 4 KiB），写完了才开始读的话，内容一多就会互相等
			go func() {
				_, _ = w.WriteString(c.write)
				_ = w.Close()
			}()
			reason, ok := waitSealed(r, nil)
			if ok != c.wantOK {
				t.Errorf("ok 应为 %v，实际 %v（%q）", c.wantOK, ok, reason)
			}
			if ok && reason != "" {
				t.Errorf("装上了就不该有原因，实际 %q", reason)
			}
			if !ok && !strings.Contains(reason, c.want) {
				t.Errorf("原因里应有 %q，实际 %q", c.want, reason)
			}
			if len([]rune(reason)) > 320 {
				t.Errorf("原因应当被截短，实际 %d 个字符", len([]rune(reason)))
			}
		})
	}
}

// 没有接入过滤的后端（没有给 seal 程序）：步骤照原方式运行，不算「没带过滤运行」。
func TestWorkspaceWithoutSealProgramIsNotMarked(t *testing.T) {
	b, err := New(t.TempDir(), "", "auto", Workspace)
	if err != nil {
		t.Fatal(err)
	}
	b.SetSeal("", false)
	if b.SealState() != "off" {
		t.Errorf("没有接入时状态应为 off，实际 %q", b.SealState())
	}
	res, _ := runQuiet(t, b, "no-seal-program", RunSpec{})
	if res.Code != 0 || res.Unsealed {
		t.Errorf("应照原方式正常结束且不带提醒，实际 %+v", res)
	}
}

// 开关 OHPCD_RUNNER_NO_SEAL=1：完全不装过滤，每一步都带上「没带过滤运行」与原因。
func TestWorkspaceNoSealSwitchMarksEveryStep(t *testing.T) {
	b, err := New(t.TempDir(), "", "auto", Workspace)
	if err != nil {
		t.Fatal(err)
	}
	b.SetSeal("/never/launched/because/switch/is/off", true)
	if b.SealState() != "disabled" {
		t.Errorf("开关关闭时状态应为 disabled，实际 %q", b.SealState())
	}
	for i, id := range []string{"off-1", "off-2"} {
		res, _ := runQuiet(t, b, id, RunSpec{})
		if res.Code != 0 {
			t.Errorf("第 %d 步应正常结束，实际 %+v", i+1, res)
		}
		if !res.Unsealed || res.UnsealedReason != noSealReason {
			t.Errorf("开关关闭时每一步都应带提醒与原因，实际 Unsealed=%v reason=%q", res.Unsealed, res.UnsealedReason)
		}
	}
}

// 声明了不装过滤的运行（外部执行器的处理程序）：照原方式运行，也不算「没带过滤运行」。
func TestWorkspaceNoSealSpecIsNotMarked(t *testing.T) {
	b, err := New(t.TempDir(), "", "auto", Workspace)
	if err != nil {
		t.Fatal(err)
	}
	b.SetSeal("/never/launched/for/no-seal-spec", false)
	res, _ := runQuiet(t, b, "no-seal-spec", RunSpec{NoSeal: true})
	if res.Code != 0 || res.Unsealed {
		t.Errorf("声明不装过滤的运行应照原方式正常结束且不带提醒，实际 %+v", res)
	}
}

// 装过滤的程序起不来：这一步照原方式重新启动并正常结束，结果里带上原因。
// 在支持过滤的平台上起不来是因为程序不存在；在不支持的平台上根本不去启动它（原因说的是本平台不支持）。
func TestWorkspaceRestartsUnsealedWhenSealProgramMissing(t *testing.T) {
	b, err := New(t.TempDir(), "", "auto", Workspace)
	if err != nil {
		t.Fatal(err)
	}
	b.SetSeal("/nonexistent/ohpcd-runner-for-seal", false)
	want := "本平台不支持"
	if seal.Supported() {
		want = "无法启动 seal 子命令"
	}
	res, _ := runQuiet(t, b, "seal-missing", RunSpec{})
	if res.Code != 0 {
		t.Errorf("照原方式重新启动后这一步应正常结束，实际 %+v", res)
	}
	if !res.Unsealed || !strings.Contains(res.UnsealedReason, want) {
		t.Errorf("应带提醒，原因里应有 %q，实际 Unsealed=%v reason=%q", want, res.Unsealed, res.UnsealedReason)
	}
}

// 自评时看到的过滤状态。
func TestSealState(t *testing.T) {
	b, _ := New(t.TempDir(), "", "auto", Workspace)
	if got := b.SealState(); got != "off" {
		t.Errorf("没有接入：%q", got)
	}
	b.SetSeal("x", true)
	if got := b.SealState(); got != "disabled" {
		t.Errorf("开关关闭：%q", got)
	}
	b.SetSeal("x", false)
	want := "unsupported"
	if seal.Supported() {
		want = "on"
	}
	if got := b.SealState(); got != want {
		t.Errorf("已接入：%q（应 %s）", got, want)
	}
}
