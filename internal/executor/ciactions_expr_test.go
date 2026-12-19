// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

package executor

// 表达式引擎接进 ci.actions 的用例（PROTOCOL §3.13「表达式」「缺省环境变量」「文件命令」）、
// 步骤的 outcome / conclusion、失败之后的步骤。bash 用例的写法同 ciactions_test.go。

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/version"
)

// exprGitHub 是一份带托管方键的 context.github；github.job 故意写成展示名，用例里验证 Runner 把它换成作业 id。
func exprGitHub() map[string]any {
	return map[string]any{"event_name": "push", "actor": "octocat", "sha": "3a1f", "ref": "refs/heads/main", "ref_name": "main",
		"repository": "o/r", "run_id": "99", "job": "wrong-name"}
}

// runnerOSOf 是这一份构建报给作业的 runner.os：鸿蒙构建（ohos 标记）是 HarmonyOS，其余按运行用例的这台机器定
// （Windows 上借 Git Bash 跑用例时是 Windows）
func runnerOSOf() string {
	if version.HarmonyOSBuild {
		return "HarmonyOS"
	}
	if runtime.GOOS == "windows" {
		return "Windows"
	}
	return "Linux"
}

// stepOut 取第 i 个步骤的 stdout（没有就判失败）
func stepOut(t *testing.T, doc jobResult, i int) string {
	t.Helper()
	s := actionsStepAt(t, doc, i)
	if s.StdoutTail == nil {
		t.Fatalf("步骤 %d 没有 stdout：%+v", i+1, s)
	}
	return *s.StdoutTail
}

func TestActionsExpressionsRender(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	github := exprGitHub()
	github["event"] = map[string]any{"action": "opened", "number": 9}
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"id": "gen", "name": "gen on ${{ matrix.os }}", "run": `printf 'v=v9\n' >> "$GITHUB_OUTPUT"`},
		map[string]any{
			"run": "echo \"a=${{ steps.gen.outputs.v }}/${{ github.job }}/${{ github.actor }}\"\n" +
				"echo \"b=$IDX/${{ strategy['job-index'] }}/${{ needs.build.outputs.ver }}/${{ vars.V }}/${{ inputs.I }}\"\n" +
				"echo \"c=$WHO-$OS-$J\"\n" +
				"echo \"d=$TXT\"",
			"if":  "steps.gen.outcome == 'success' && github.event_name == 'push' && !strategy.fail-fast",
			"env": map[string]any{"IDX": "${{ strategy.job-index }}", "TXT": "${{ toJSON(github.event) }}", "OS": "${{ runner.os }}"},
		},
	}, map[string]any{
		// 作业 env 里看不到 runner（同 GitHub 的上下文可用性表）：runner.os 只在步骤 env 里取
		"env":     map[string]any{"WHO": "${{ github.actor }}", "J": "${{ github.job }}"},
		"outputs": map[string]any{"ver": "${{ steps.gen.outputs.v }}", "combined": "v${{ steps.gen.outputs.v }}-${{ matrix.os }}", "sf": "${{ strategy.fail-fast }}"},
		"matrix":  map[string]any{"os": "linux"}, // matrix 是作业级的键，不在 context 里
		"context": map[string]any{
			"github":   github,
			"strategy": map[string]any{"fail-fast": false, "job-index": 1, "job-total": 3},
			"needs":    map[string]any{"build": map[string]any{"outputs": map[string]any{"ver": "n1"}}},
			"vars":     map[string]any{"V": "v1"},
			"inputs":   map[string]any{"I": "i1"},
		},
	}))
	if out.Conclusion != "success" {
		t.Fatalf("conclusion = %q：%s", out.Conclusion, actionsStr(actionsDocOf(t, out).Error))
	}
	doc := actionsDocOf(t, out)
	// toJSON 是带缩进的多行文本（2 个空格缩进，同 actions/runner 的输出）
	if want := "a=v9/build/octocat\nb=1/1/n1/v1/i1\nc=octocat-" + runnerOSOf() + "-build\nd={\n  \"action\": \"opened\",\n  \"number\": 9\n}\n"; stepOut(t, doc, 1) != want {
		t.Errorf("各上下文的求值：\n got %q\nwant %q", stepOut(t, doc, 1), want)
	}
	if doc.Steps[0].Name != "gen on linux" {
		t.Errorf("name 里的表达式：%q", doc.Steps[0].Name)
	}
	if want := map[string]string{"ver": "v9", "combined": "vv9-linux", "sf": "false"}; !reflect.DeepEqual(doc.Outputs, want) {
		t.Errorf("outputs 在全部步骤之后求：%v，want %v", doc.Outputs, want)
	}
	if h.exists(".ohpcd-ci/event.json") != true {
		t.Error("有 event 就写事件文件")
	}
}

func TestActionsDefaultEnvVars(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	doc := actionsDocOf(t, h.mustRun(actionsBashPayload([]any{
		map[string]any{"run": "echo \"action=$GITHUB_ACTION ctx=${{ github.action }}\""},
		map[string]any{"run": "echo \"action=$GITHUB_ACTION ctx=${{ github.action }}\""},
		map[string]any{"id": "named", "run": "echo \"action=$GITHUB_ACTION ctx=${{ github.action }}\""},
		map[string]any{"run": "printf '%s|%s|%s|%s|%s|%s|%s|%s|%s|%s\\n' \"$CI\" \"$GITHUB_ACTIONS\" \"$GITHUB_JOB\" \"$GITHUB_EVENT_NAME\" \"$GITHUB_ACTOR\" \"$GITHUB_REF\" " +
			"\"$GITHUB_REPOSITORY\" \"$RUNNER_OS\" \"$RUNNER_ENVIRONMENT\" \"${GITHUB_API_URL:-unset}\"\n" +
			"[ -d \"$GITHUB_WORKSPACE\" ] && echo workspace-dir-ok\n" +
			"touch \"$RUNNER_TEMP/probe\" && echo temp-ok\n" +
			"[ -n \"$RUNNER_NAME\" ] && echo name-ok\n" +
			"echo \"ws=${{ github.workspace == runner.temp }} ref=$GITHUB_REF run_id=$GITHUB_RUN_ID\""},
	}, map[string]any{"context": map[string]any{"github": exprGitHub()}})))
	if doc.Conclusion != "success" {
		t.Fatalf("conclusion = %q：%s / %s", doc.Conclusion, actionsStr(doc.Error), actionsStr(doc.Steps[len(doc.Steps)-1].StderrTail))
	}
	if want := "action=__run ctx=__run\n"; stepOut(t, doc, 0) != want {
		t.Errorf("没写 id 的第一个脚本步骤：%q", stepOut(t, doc, 0))
	}
	if want := "action=__run_2 ctx=__run_2\n"; stepOut(t, doc, 1) != want {
		t.Errorf("没写 id 的第二个脚本步骤：%q", stepOut(t, doc, 1))
	}
	if want := "action=named ctx=named\n"; stepOut(t, doc, 2) != want {
		t.Errorf("写了 id：%q", stepOut(t, doc, 2))
	}
	want := "true|true|build|push|octocat|refs/heads/main|o/r|" + runnerOSOf() + "|self-hosted|unset\n" +
		"workspace-dir-ok\ntemp-ok\nname-ok\nws=false ref=refs/heads/main run_id=99\n"
	if got := stepOut(t, doc, 3); got != want {
		t.Errorf("缺省环境变量：\n got %q\nwant %q", got, want)
	}
	// 上下文里没有的键不设；缺省环境变量不进 env 上下文
	doc = actionsDocOf(t, h.mustRun(actionsBashPayload([]any{
		map[string]any{"run": "echo \"ci=[${{ env.CI }}] actions=[${{ env.GITHUB_ACTIONS }}] job=[${{ env.GITHUB_JOB }}]\""},
	}, map[string]any{"context": map[string]any{"github": exprGitHub()}})))
	if got, want := stepOut(t, doc, 0), "ci=[] actions=[] job=[]\n"; got != want {
		t.Errorf("env 上下文：%q，want %q", got, want)
	}
	doc = actionsDocOf(t, h.mustRun(actionsBashPayload([]any{
		map[string]any{"run": "echo \"api=${GITHUB_API_URL:-unset} event=${GITHUB_EVENT_PATH:-unset} path=${GITHUB_ACTION_PATH:-unset} debug=${RUNNER_DEBUG:-unset} cache=${RUNNER_TOOL_CACHE:-unset}\""},
	}, map[string]any{"context": map[string]any{"github": map[string]any{"job": "x"}}})))
	if got, want := stepOut(t, doc, 0), "api=unset event=unset path=unset debug=unset cache=unset\n"; got != want {
		t.Errorf("没有 event、托管方没给的键：%q，want %q", got, want)
	}
}

func TestActionsFileCommands(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	github := exprGitHub()
	doc := actionsDocOf(t, h.mustRun(actionsBashPayload([]any{
		map[string]any{"id": "one", "name": "one", "env": map[string]any{"TOOLS_A": "${{ github.workspace }}/tools/a"}, "run": `cat >> "$GITHUB_ENV" <<'EOF'
FROM_FILE=hello
MULTI<<DELIM
line1
line2
DELIM
GITHUB_REF=refs/heads/hacked
NODE_OPTIONS=--require=x
RUNNER_OS=Windows
EOF
echo "OUT1=one" >> "$GITHUB_OUTPUT"
printf 'OUT2=a b c\n' >> "$GITHUB_OUTPUT"
mkdir -p tools/a
printf '#!/bin/sh\necho from-a\n' > tools/a/mytool
chmod +x tools/a/mytool
echo "$TOOLS_A" >> "$GITHUB_PATH"
echo "## Summary one" >> "$GITHUB_STEP_SUMMARY"
echo "step1: ${FROM_FILE:-unset}|${MULTI:-unset}|$GITHUB_REF|$RUNNER_OS"
echo "ctx: ${{ env.FROM_FILE }}|${{ env.CI }}|${{ env.TOOLS_A }}"
`},
		map[string]any{"name": "two", "env": map[string]any{"TOOLS_B": "${{ github.workspace }}/tools/b"}, "run": `echo "step2: $FROM_FILE|${MULTI}|$GITHUB_REF|$RUNNER_OS"
echo "ctx: ${{ env.FROM_FILE }}"
echo "outputs: ${{ steps.one.outputs.OUT1 }}/${{ steps.one.outputs.OUT2 }}"
mkdir -p tools/b
printf '#!/bin/sh\necho from-b\n' > tools/b/mytool
chmod +x tools/b/mytool
echo "$TOOLS_B" >> "$GITHUB_PATH"
`},
		map[string]any{"name": "three", "run": `echo "step3: $(mytool)"
echo "one: ${{ steps.one.outcome }}/${{ steps.one.conclusion }}"
`},
	}, map[string]any{"context": map[string]any{"github": github}, "outputs": map[string]any{"a": "${{ steps.one.outputs.OUT1 }}"}})))
	if doc.Conclusion != "success" {
		t.Fatalf("conclusion = %q：%s", doc.Conclusion, actionsStr(doc.Error))
	}
	osName := runnerOSOf()
	// 本步看不到自己写进 GITHUB_ENV 的值；env 上下文里没有缺省环境变量；步骤自己的 env 在本步可见
	if got := stepOut(t, doc, 0); !strings.HasPrefix(got, "step1: unset|unset|refs/heads/main|"+osName+"\nctx: ||") || !strings.HasSuffix(got, "/tools/a\n") {
		t.Errorf("本步看不到自己写进 GITHUB_ENV 的值：%q", got)
	}
	if want := []string{
		"GITHUB_ENV 里的 GITHUB_REF 被忽略：GITHUB_* / RUNNER_* 不能覆盖",
		"GITHUB_ENV 里的 NODE_OPTIONS 被忽略：NODE_OPTIONS 不能经 GITHUB_ENV 设置",
		"GITHUB_ENV 里的 RUNNER_OS 被忽略：GITHUB_* / RUNNER_* 不能覆盖",
	}; !reflect.DeepEqual(doc.Steps[0].Notes, want) {
		t.Errorf("保留的名字被忽略并提醒：%v", doc.Steps[0].Notes)
	}
	if got, want := stepOut(t, doc, 1), "step2: hello|line1\nline2|refs/heads/main|"+osName+"\nctx: hello\noutputs: one/a b c\n"; got != want {
		t.Errorf("GITHUB_ENV 从下一步起生效、GITHUB_OUTPUT 成为 steps.<id>.outputs：\n got %q\nwant %q", got, want)
	}
	if got, want := stepOut(t, doc, 2), "step3: from-b\none: success/success\n"; got != want {
		t.Errorf("GITHUB_PATH 接到 PATH 最前面（后加的更靠前）：\n got %q\nwant %q", got, want)
	}
	if !reflect.DeepEqual(doc.Outputs, map[string]string{"a": "one"}) || doc.Summary == nil || *doc.Summary != "## Summary one\n" {
		t.Errorf("outputs / summary：%v %q", doc.Outputs, actionsStr(doc.Summary))
	}
}

func TestActionsFileCommandErrors(t *testing.T) {
	skipWithoutBash(t)
	cases := []struct{ what, script, want string }{
		{"既没有 = 也不是 名字<<分隔符", `echo "NO_EQUALS_SIGN" >> "$GITHUB_ENV"`, "GITHUB_ENV 第 1 行格式不对（要 名字=值 或 名字<<分隔符）"},
		{"名字为空", `echo "=v" >> "$GITHUB_ENV"`, "GITHUB_ENV 第 1 行格式不对（名字为空）"},
		{"多行值找不到分隔符", `printf 'K<<EOF\nx\n' >> "$GITHUB_ENV"`, "GITHUB_ENV 第 1 行的多行值找不到分隔符 EOF"},
		{"分隔符为空", `printf 'K<<\n' >> "$GITHUB_ENV"`, "GITHUB_ENV 第 1 行格式不对（要 名字<<分隔符）"},
		{"GITHUB_OUTPUT 名字为空", `echo "=v" >> "$GITHUB_OUTPUT"`, "GITHUB_OUTPUT 第 1 行格式不对（名字为空）"},
	}
	for _, c := range cases {
		t.Run(c.what, func(t *testing.T) {
			h := newActionsHarness(t, actionsBasePath(t, "bash"))
			doc := actionsDocOf(t, h.mustRun(actionsBashPayload([]any{
				map[string]any{"id": "bad", "name": "bad", "run": c.script + "\necho ran"},
				map[string]any{"name": "after", "run": "echo never"},
			}, nil)))
			if doc.Conclusion != "failure" || actionsStr(doc.Error) != "步骤 1（bad）："+c.want {
				t.Errorf("文件命令格式错 = 这一步失败：conclusion=%q error=%q", doc.Conclusion, actionsStr(doc.Error))
			}
			s := actionsStepAt(t, doc, 0)
			if s.Outcome != "failure" || s.Conclusion != "failure" || s.Error != c.want {
				t.Errorf("步骤自己的 error 写明原因：%+v", s)
			}
			// 进程本身跑成功了：退出码、起止时间、耗时都有，stdout 也留着
			if s.ExitCode == nil || *s.ExitCode != 0 || s.StartedAt == nil || s.CompletedAt == nil || s.DurationMs == nil || stepOut(t, doc, 0) != "ran\n" {
				t.Errorf("进程是正常结束的：%+v", s)
			}
			if n := actionsStepAt(t, doc, 1); n.Conclusion != "skipped" {
				t.Errorf("后续步骤 skipped：%+v", n)
			}
		})
	}

	// 整份 GITHUB_ENV 不生效（坏行之前的好行也不算）；continue-on-error 管用
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	doc := actionsDocOf(t, h.mustRun(actionsBashPayload([]any{
		map[string]any{"id": "bad", "name": "bad", "run": "echo GOOD=1 >> \"$GITHUB_ENV\"\necho NOPE >> \"$GITHUB_ENV\"", "continue-on-error": true},
		map[string]any{"name": "after", "run": "echo \"good=${GOOD:-unset}\"", "if": "${{ always() }}"},
	}, nil)))
	if doc.Conclusion != "success" || doc.Error != nil {
		t.Errorf("continue-on-error: true → 作业继续并成功：conclusion=%q error=%q", doc.Conclusion, actionsStr(doc.Error))
	}
	if s := actionsStepAt(t, doc, 0); s.Outcome != "failure" || s.Conclusion != "success" || !strings.HasPrefix(s.Error, "GITHUB_ENV 第 2 行格式不对") {
		t.Errorf("outcome 是 failure、conclusion 是 success：%+v", s)
	}
	if got, want := stepOut(t, doc, 1), "good=unset\n"; got != want {
		t.Errorf("整份不生效：%q，want %q", got, want)
	}
}

// 一步把四个文件命令文件删掉了（作业自己的操作）：同 actions/runner，读的时候文件不在就按没有要处理的内容对待——
// 这一步照常成功，只提醒一句；不算基础设施错误（那会被控制面反复重排）。
func TestActionsFileCommandsMissingFilesAreIgnored(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	doc := actionsDocOf(t, h.mustRun(actionsBashPayload([]any{
		map[string]any{"id": "gone", "name": "gone", "run": `rm -f "$GITHUB_ENV" "$GITHUB_OUTPUT" "$GITHUB_PATH" "$GITHUB_STEP_SUMMARY"; echo ran`},
		map[string]any{"name": "after", "run": `echo "outputs=${{ steps.gone.outputs.K }}"`},
	}, nil)))
	if doc.Conclusion != "success" || doc.Error != nil {
		t.Fatalf("文件不在了不算失败：conclusion=%q error=%q", doc.Conclusion, actionsStr(doc.Error))
	}
	s := actionsStepAt(t, doc, 0)
	var want []string
	for _, what := range []string{"GITHUB_ENV", "GITHUB_OUTPUT", "GITHUB_PATH", "GITHUB_STEP_SUMMARY"} {
		want = append(want, what+" 的文件不在了：按没有要处理的内容对待")
	}
	if s.Conclusion != "success" || !reflect.DeepEqual(s.Notes, want) {
		t.Errorf("这一步成功，四份各提醒一句：%+v", s)
	}
	if got := stepOut(t, doc, 1); got != "outputs=\n" {
		t.Errorf("没有被删掉的输出：%q", got)
	}
}

// 任务目录在任务进行中被移走、或者换成了指向别处的符号链接（作业与 Runner 是同一个系统用户，做得到）：
// Runner 不再经它读写，按作业失败处理（不是基础设施错误）。Windows 上目录正被占着、挪不动，不跑。
func TestActionsTaskDirMovedFailsJob(t *testing.T) {
	skipWithoutBash(t)
	if runtime.GOOS == "windows" {
		t.Skip("Windows 上任务目录挪不动")
	}
	assertMoved := func(t *testing.T, err error) {
		t.Helper()
		f, ok := AsFailure(err)
		if !ok || f.IsInfra || f.Msg != taskDirMovedMsg {
			t.Fatalf("应按作业失败处理并写明原因，实际 %+v（%v）", f, err)
		}
	}

	t.Run("步骤里把任务目录移走", func(t *testing.T) {
		h := newActionsHarness(t, actionsBasePath(t, "bash"))
		moved := h.dir.Host + ".moved"
		t.Cleanup(func() { _ = os.RemoveAll(moved) })
		out, err := h.run(context.Background(), actionsBashPayload([]any{
			map[string]any{"name": "swap", "run": `cd / && mv "$GITHUB_WORKSPACE" "$GITHUB_WORKSPACE.moved"` + "\n" + `echo "K=1" >> "$GITHUB_ENV"`},
			map[string]any{"name": "after", "run": "echo never"},
		}, nil))
		if out != nil {
			t.Errorf("不该有结果文件：%+v", out)
		}
		assertMoved(t, err)
	})

	t.Run("换成符号链接之后不再经它建文件", func(t *testing.T) {
		h := newActionsHarness(t, actionsBasePath(t, "bash"))
		target := t.TempDir()
		if err := os.Rename(h.dir.Host, h.dir.Host+".moved"); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, h.dir.Host); err != nil {
			t.Fatal(err)
		}
		_, err := (&actionsRun{c: &Context{Dir: h.dir}}).prepareFiles("01")
		assertMoved(t, err)
		if ents, _ := os.ReadDir(target); len(ents) != 0 {
			t.Errorf("没有顺着链接往别处写文件：%v", ents)
		}
	})
}

// 任务目录换成符号链接之前，链接目标里已经有同名文件：处理文件命令之前先看任务目录还在不在，
// 不顺着链接去读目标里的文件（那不是作业经 Runner 的文件命令写的）。
func TestActionsFileCommandsNotReadThroughReplacedTaskDir(t *testing.T) {
	skipWithoutBash(t)
	if runtime.GOOS == "windows" {
		t.Skip("Windows 上任务目录挪不动")
	}
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	r := &actionsRun{c: &Context{Dir: h.dir}, fileEnv: map[string]string{}}
	f, err := r.prepareFiles("03")
	if err != nil {
		t.Fatal(err)
	}
	// 把任务目录挪开，在挪开的那份里写上「像是作业写的」文件命令，再让原来的位置成为指向它的符号链接
	moved := h.dir.Host + ".moved"
	t.Cleanup(func() { _ = os.RemoveAll(moved) })
	if err := os.Rename(h.dir.Host, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(moved, filepath.FromSlash(f.envRel)), []byte("K=from-target\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, h.dir.Host); err != nil {
		t.Fatal(err)
	}
	_, _, _, err = r.applyFiles(&actionsStep{}, f)
	if f, ok := AsFailure(err); !ok || f.IsInfra || f.Msg != taskDirMovedMsg {
		t.Fatalf("应按作业失败处理并写明原因，实际 %+v（%v）", f, err)
	}
	if len(r.fileEnv) != 0 {
		t.Errorf("不该采用链接目标里的文件命令：%v", r.fileEnv)
	}
}

// 任务目录还在，只是作业改动了里面的内容（把文件命令的文件换成目录、把放步骤脚本的目录改成只读）：
// 读写出错是作业造成的，按作业失败处理，不记成基础设施错误（那会被控制面反复重排到期限为止）。
// 需要目录的权限位起作用：Windows 上不起作用，root 不受限制，都不跑。
func TestActionsJobBreakingRunnerFilesFailsJob(t *testing.T) {
	skipWithoutBash(t)
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("需要目录的权限位起作用（Windows 上不起作用；root 不受限制）")
	}
	assertJobFault := func(t *testing.T, err error, prefix string) {
		t.Helper()
		f, ok := AsFailure(err)
		if !ok || f.IsInfra || !strings.HasPrefix(f.Msg, prefix) {
			t.Fatalf("作业造成的读写出错应按作业失败处理，说明以 %q 开头；实际 %+v（%v）", prefix, f, err)
		}
	}

	t.Run("文件命令的文件被换成目录", func(t *testing.T) {
		h := newActionsHarness(t, actionsBasePath(t, "bash"))
		_, err := h.run(context.Background(), actionsBashPayload([]any{
			map[string]any{"name": "break", "run": `rm -f "$GITHUB_ENV"; mkdir "$GITHUB_ENV"`},
			map[string]any{"name": "after", "run": "echo never"},
		}, nil))
		assertJobFault(t, err, "GITHUB_ENV 读不出")
	})

	t.Run("放步骤脚本的目录被改成只读", func(t *testing.T) {
		h := newActionsHarness(t, actionsBasePath(t, "bash"))
		t.Cleanup(func() { _ = os.Chmod(filepath.Join(h.dir.Host, filepath.FromSlash(actionsStepsDir)), 0o755) })
		_, err := h.run(context.Background(), actionsBashPayload([]any{
			map[string]any{"name": "lock", "run": `chmod a-w "$(dirname "$RUNNER_TEMP")/steps"`},
			map[string]any{"name": "after", "run": "echo never"},
		}, nil))
		assertJobFault(t, err, "步骤 2（after）的脚本写不出")
	})
}

// 读写 Runner 自己的文件出错时算谁的：运行环境的错误（空间满、读写失败）是基础设施错误；任务目录还在时作业改动了里面的内容
// （权限不够、符号链接成环、文件成了目录）是作业失败；任务目录被移走时写明原因。
// Windows 上的错误码分不出来，都按基础设施错误。
func TestTaskFileFailureClassification(t *testing.T) {
	td := &isolation.TaskDir{TaskID: "classify", Host: t.TempDir()}
	ioErr := func(code syscall.Errno) error { return &os.PathError{Op: "write", Path: "x", Err: code} }
	for _, code := range []syscall.Errno{syscall.ENOSPC, syscall.EIO} {
		if f, ok := AsFailure(taskFileFailure(td, ioErr(code), "结果文件写不出")); !ok || !f.IsInfra {
			t.Errorf("%v 是运行环境的问题，应为基础设施错误：%+v", code, f)
		}
	}
	for _, code := range []syscall.Errno{syscall.EACCES, syscall.ELOOP, syscall.EISDIR} {
		f, _ := AsFailure(taskFileFailure(td, ioErr(code), "结果文件写不出"))
		if f.IsInfra != (runtime.GOOS == "windows") {
			t.Errorf("%v：IsInfra = %v（Windows 上应为 true，其余为 false）：%+v", code, f.IsInfra, f)
		}
		if runtime.GOOS != "windows" && !strings.HasPrefix(f.Msg, "结果文件写不出（任务目录还在；") {
			t.Errorf("%v：应写明是哪一份文件、原因是什么：%q", code, f.Msg)
		}
	}
	gone := &isolation.TaskDir{TaskID: "gone", Host: filepath.Join(t.TempDir(), "task-gone")}
	if f, _ := AsFailure(taskFileFailure(gone, ioErr(syscall.EACCES), "结果文件写不出")); f.IsInfra || f.Msg != taskDirMovedMsg {
		t.Errorf("任务目录被移走时写明原因：%+v", f)
	}
}

// taskDirMoved：不在了、不是目录、成了符号链接都算被移走；它的状态一时读不到（上一级目录不让看，不是因为它不在了）不算。
func TestTaskDirMovedDetection(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 上目录的权限位不起作用")
	}
	base := t.TempDir()
	host := filepath.Join(base, "task-x")
	if err := os.Mkdir(host, 0o755); err != nil {
		t.Fatal(err)
	}
	td := &isolation.TaskDir{TaskID: "x", Host: host}
	if taskDirMoved(td) {
		t.Error("刚建好的目录不应算被移走")
	}
	if err := os.Remove(host); err != nil {
		t.Fatal(err)
	}
	if !taskDirMoved(td) {
		t.Error("目录不在了应算被移走")
	}
	if err := os.Symlink(filepath.Join(base, "elsewhere"), host); err != nil {
		t.Fatal(err)
	}
	if !taskDirMoved(td) {
		t.Error("换成符号链接应算被移走")
	}
	if err := os.Remove(host); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(host, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if !taskDirMoved(td) {
		t.Error("位置上是一个文件应算被移走")
	}
	if err := os.Remove(host); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(host, 0o755); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() == 0 {
		return // root 不受权限位限制，下面这一条验证不了
	}
	t.Cleanup(func() { _ = os.Chmod(base, 0o755) })
	if err := os.Chmod(base, 0o000); err != nil {
		t.Fatal(err)
	}
	if taskDirMoved(td) {
		t.Error("状态一时读不到、不是因为它不在了，不应算被移走")
	}
}

// 任务目录里 Runner 建的目录被作业改成不让看：之后 Runner 查它下面的路径出错，是作业的错，不记成基础设施错误。
func TestCheckRealDirsUnreadableParentIsJobFault(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("需要目录的权限位起作用（Windows 上不起作用；root 不受限制）")
	}
	dir := &isolation.TaskDir{TaskID: "t-unreadable", Host: t.TempDir()}
	runner := filepath.Join(dir.Host, "runner")
	if err := os.Mkdir(runner, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(runner, 0o755); dir.CloseRoot() })
	f, ok := AsFailure(checkRealDirs(dir, "runner/sub", true))
	if !ok || f.IsInfra || !strings.HasPrefix(f.Msg, "路径查不了：") {
		t.Errorf("作业改了目录的权限之后查不了，应按作业失败处理：%+v", f)
	}
}

func TestActionsAfterFailureStepsEvaluateConditions(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	doc := actionsDocOf(t, h.mustRun(actionsBashPayload([]any{
		map[string]any{"id": "skipme", "name": "skipme", "run": "touch skipme.txt", "if": "false"},
		map[string]any{"id": "boom", "name": "boom", "run": "echo failing; exit 1"},
		map[string]any{"name": "implicit", "run": "touch implicit.txt"},
		map[string]any{"name": "on-failure", "run": "echo \"status=${{ job.status }} boom=${{ steps.boom.outcome }}/${{ steps.boom.conclusion }} skip=${{ steps.skipme.outcome }}\"", "if": "failure()"},
		map[string]any{"name": "always", "run": "echo always", "if": "${{ always() }}"},
		map[string]any{"name": "cancelled", "run": "echo nope", "if": "cancelled()"},
		map[string]any{"name": "success", "run": "echo nope", "if": "success()"},
		map[string]any{"name": "plain-true", "run": "echo nope", "if": "true"},
	}, nil)))
	if doc.Conclusion != "failure" || actionsStr(doc.Error) != "步骤 2（boom）以退出码 1 失败" {
		t.Errorf("结果文件不对：conclusion=%q error=%q", doc.Conclusion, actionsStr(doc.Error))
	}
	var got []string
	for _, s := range doc.Steps {
		got = append(got, fmt.Sprintf("%s/%s/%s", s.Name, s.Outcome, s.Conclusion))
	}
	want := []string{"skipme/skipped/skipped", "boom/failure/failure", "implicit/skipped/skipped", "on-failure/success/success",
		"always/success/success", "cancelled/skipped/skipped", "success/skipped/skipped", "plain-true/skipped/skipped"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("失败之后循环不中断、每步照常求 if：%v\nwant %v", got, want)
	}
	if got, want := stepOut(t, doc, 3), "status=failure boom=failure/failure skip=skipped\n"; got != want {
		t.Errorf("job.status / steps 上下文：%q，want %q", got, want)
	}
	if h.exists("skipme.txt") || h.exists("implicit.txt") {
		t.Error("skipped 的步骤没执行")
	}
	if want := []string{"1:skipped", "2:running", "2:failure", "3:skipped", "4:running", "4:done", "5:running", "5:done", "6:skipped", "7:skipped", "8:skipped"}; !reflect.DeepEqual(actionsStates(h.reports), want) {
		t.Errorf("进度：%v，want %v", actionsStates(h.reports), want)
	}
}

func TestActionsEvaluationFailureFailsStep(t *testing.T) {
	skipWithoutBash(t)
	cases := []struct {
		what string
		step map[string]any
		want string
	}{
		{"if 求不出来", map[string]any{"name": "bad", "run": "touch ran.txt", "if": "${{ fromJSON('nope') }}", "continue-on-error": true},
			"steps[1].if 求值失败：fromJSON() 的参数不是合法 JSON"},
		{"步骤 env 求不出来", map[string]any{"name": "bad", "run": "touch ran.txt", "env": map[string]any{"X": "${{ fromJSON('{') }}"}},
			"steps[1].env.X 求值失败：fromJSON() 的参数不是合法 JSON"},
		{"run 求不出来", map[string]any{"name": "bad", "run": "echo ${{ fromJSON('nope') }}"},
			"run 求值失败：fromJSON() 的参数不是合法 JSON"},
	}
	for _, c := range cases {
		t.Run(c.what, func(t *testing.T) {
			h := newActionsHarness(t, actionsBasePath(t, "bash"))
			doc := actionsDocOf(t, h.mustRun(actionsBashPayload([]any{c.step, map[string]any{"name": "after", "run": "echo never"}}, nil)))
			s := actionsStepAt(t, doc, 0)
			if doc.Conclusion != "failure" || !strings.HasSuffix(actionsStr(doc.Error), c.want) || !strings.HasPrefix(actionsStr(doc.Error), "步骤 1（bad）：") {
				t.Errorf("求值失败是这一步的失败：%q", actionsStr(doc.Error))
			}
			if s.Outcome != "failure" || s.Conclusion != "failure" || !strings.HasSuffix(s.Error, c.want) || s.ExitCode != nil {
				t.Errorf("步骤结果：%+v", s)
			}
			if n := actionsStepAt(t, doc, 1); n.Conclusion != "skipped" || h.exists("ran.txt") {
				t.Errorf("没起进程、后续 skipped：%+v", n)
			}
		})
	}
}

func TestActionsTimeoutMinutesExpression(t *testing.T) {
	skipWithoutBash(t)
	newJob := func(minutes any) map[string]any {
		return map[string]any{"context": map[string]any{"inputs": map[string]any{"t": minutes}}}
	}
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	doc := actionsDocOf(t, h.mustRun(actionsBashPayload([]any{
		map[string]any{"name": "hang", "run": "echo started; sleep 3; echo finished", "timeout-minutes": "${{ inputs.t }}"},
		map[string]any{"run": "echo never"},
	}, newJob(0.03))))
	if doc.Conclusion != "failure" || actionsStr(doc.Error) != "步骤 1（hang）超时（上限 2 秒）" || len(doc.Steps) != 2 || doc.Steps[1].Conclusion != "skipped" {
		t.Errorf("timeout-minutes 写成表达式：conclusion=%q error=%q steps=%+v", doc.Conclusion, actionsStr(doc.Error), doc.Steps)
	}
	if s := doc.Steps[0]; s.Outcome != "failure" || s.Error != "timed_out" {
		t.Errorf("该步 timed_out：%+v", s)
	}
	// 求出来不是数字：不设上限，提醒一句
	h = newActionsHarness(t, actionsBasePath(t, "bash"))
	doc = actionsDocOf(t, h.mustRun(actionsBashPayload([]any{
		map[string]any{"name": "quick", "run": "echo ok", "timeout-minutes": "${{ inputs.t }}"},
	}, newJob("later"))))
	if doc.Conclusion != "success" || doc.Steps[0].Conclusion != "success" || len(doc.Steps[0].Notes) != 1 ||
		doc.Steps[0].Notes[0] != "timeout-minutes 没生效（求值结果不是数字）" {
		t.Errorf("求值结果不是数字：conclusion=%q step=%+v", doc.Conclusion, doc.Steps[0])
	}
}

func TestActionsContinueOnErrorExpression(t *testing.T) {
	skipWithoutBash(t)
	for _, c := range []struct {
		cond     string
		conclude string
		outcome  string
	}{
		{"${{ github.event_name == 'push' }}", "success", "success"},
		{"${{ github.event_name == 'pull_request' }}", "failure", "failure"},
	} {
		h := newActionsHarness(t, actionsBasePath(t, "bash"))
		doc := actionsDocOf(t, h.mustRun(actionsBashPayload([]any{
			map[string]any{"name": "flaky", "run": "exit 7", "continue-on-error": c.cond},
			map[string]any{"name": "after", "run": "echo still-here"},
		}, map[string]any{"context": map[string]any{"github": exprGitHub()}})))
		if doc.Conclusion != c.conclude || doc.Steps[0].Outcome != "failure" || doc.Steps[0].Conclusion != c.outcome {
			t.Errorf("continue-on-error: %s → conclusion=%q steps=%+v", c.cond, doc.Conclusion, doc.Steps)
		}
		if want := []string{"1:running", "1:done", "2:running", "2:done"}; c.conclude == "success" && !reflect.DeepEqual(actionsStates(h.reports), want) {
			t.Errorf("生效时后续照跑：%v", actionsStates(h.reports))
		}
	}
}

func TestActionsJobInitFailure(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	out, err := h.run(context.Background(), actionsBashPayload([]any{map[string]any{"run": "touch ran.txt"}},
		map[string]any{"env": map[string]any{"X": "${{ fromJSON('nope') }}", "OK": "${{ github.sha }}"}}))
	if err != nil {
		t.Fatalf("作业初始化求值失败不是任务失败：%v", err)
	}
	doc := actionsDocOf(t, out)
	if out.Conclusion != "failure" || doc.Conclusion != "failure" || len(doc.Steps) != 0 || len(doc.Outputs) != 0 ||
		actionsStr(doc.Error) != "env.X 求值失败：fromJSON() 的参数不是合法 JSON" || h.exists("ran.txt") {
		t.Errorf("结果文件不对：conclusion=%q error=%q steps=%+v", doc.Conclusion, actionsStr(doc.Error), doc.Steps)
	}
	var reported []string
	for _, r := range h.reports {
		if r["state"] == "preflight_failed" {
			reported = append(reported, fmt.Sprint(r["error"]))
		}
	}
	if want := []string{"env.X 求值失败：fromJSON() 的参数不是合法 JSON"}; !reflect.DeepEqual(reported, want) {
		t.Errorf("上报 preflight_failed 并带原因：%v", reported)
	}
	// 作业败在 Set up job 上：日志里它才是 failure，Complete job 是 success
	recs, _ := readJobLog(t, out.JobLog)
	assertVirtualStep(t, recs, 0, "Set up job", "failure")
	assertVirtualStep(t, recs, 2, "Complete job", "success")
	// 结果文件照常产出（验收断言能看到结论）
	if len(h.file(actionsDefaultPath)) == 0 {
		t.Error("结果文件应照常写出")
	}
}

func TestActionsOutputsEvaluationFailure(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	doc := actionsDocOf(t, h.mustRun(actionsBashPayload([]any{map[string]any{"run": "true"}}, map[string]any{
		"outputs": map[string]any{"ok": "${{ github.sha }}", "bad": "${{ fromJSON('x') }}"},
		"context": map[string]any{"github": exprGitHub()},
	})))
	if doc.Conclusion != "failure" || actionsStr(doc.Error) != "outputs.bad 求值失败：fromJSON() 的参数不是合法 JSON" ||
		!reflect.DeepEqual(doc.Outputs, map[string]string{"ok": "3a1f"}) {
		t.Errorf("outputs 求不出来 → 作业失败：conclusion=%q error=%q outputs=%v", doc.Conclusion, actionsStr(doc.Error), doc.Outputs)
	}
	// 步骤已经失败了：两条原因都留着
	doc = actionsDocOf(t, h.mustRun(actionsBashPayload([]any{map[string]any{"name": "boom", "run": "exit 3"}}, map[string]any{
		"outputs": map[string]any{"bad": "${{ fromJSON('x') }}"},
	})))
	if doc.Conclusion != "failure" || actionsStr(doc.Error) != "步骤 1（boom）以退出码 3 失败；outputs.bad 求值失败：fromJSON() 的参数不是合法 JSON" {
		t.Errorf("两条原因：%q", actionsStr(doc.Error))
	}
}

func TestActionsEventPath(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	github := exprGitHub()
	github["event"] = map[string]any{"action": "opened", "number": 9}
	doc := actionsDocOf(t, h.mustRun(actionsBashPayload([]any{
		map[string]any{"run": "cat \"$GITHUB_EVENT_PATH\"\necho\necho \"n=${{ github.event.number }} action=${{ github.event.action }}\""},
	}, map[string]any{"context": map[string]any{"github": github}})))
	onDisk := strings.TrimSpace(string(h.file(".ohpcd-ci/event.json")))
	if got := stepOut(t, doc, 0); got != onDisk+"\n\nn=9 action=opened\n" || onDisk != `{"action":"opened","number":9}` {
		t.Errorf("事件文件：\n got %q\nfile %q", got, onDisk)
	}
}

func TestActionsStepNames(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	doc := actionsDocOf(t, h.mustRun(actionsBashPayload([]any{
		map[string]any{"name": " deploy ${{ matrix.os }} ", "run": "true"},
		map[string]any{"name": "bad ${{ fromJSON('x') }}", "run": "true"},
		map[string]any{"run": "echo hi"},
	}, map[string]any{"matrix": map[string]any{"os": "linux"}})))
	var got []string
	for _, s := range doc.Steps {
		got = append(got, s.Name)
	}
	if want := []string{"deploy linux", "bad ${{ fromJSON('x') }}", "Run echo hi"}; !reflect.DeepEqual(got, want) {
		t.Errorf("name：%v，want %v", got, want)
	}
	// 跳过的步骤不求 name，用原文；进度里的 step_name 同
	doc = actionsDocOf(t, h.mustRun(actionsBashPayload([]any{
		map[string]any{"name": "skipped ${{ fromJSON('x') }}", "run": "true", "if": "false"},
	}, nil)))
	if doc.Steps[0].Name != "skipped ${{ fromJSON('x') }}" || doc.Steps[0].Conclusion != "skipped" {
		t.Errorf("跳过的步骤：%+v", doc.Steps[0])
	}
}

func TestActionsShellAndWorkingDirectoryExpressions(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	job := map[string]any{
		"matrix":   map[string]any{"shell": "bash -e {0}", "dir": "sub"},
		"defaults": map[string]any{"run": map[string]any{"working-directory": "${{ matrix.dir }}"}},
	}
	doc := actionsDocOf(t, h.mustRun(actionsBashPayload([]any{
		map[string]any{"name": "cwd", "run": "pwd", "shell": "${{ matrix.shell }}"},
		map[string]any{"name": "cwd2", "run": "pwd", "working-directory": "${{ matrix.dir }}/deeper"},
	}, job)))
	if doc.Conclusion != "success" {
		t.Fatalf("conclusion = %q：%s", doc.Conclusion, actionsStr(doc.Error))
	}
	if got := stepOut(t, doc, 0); !strings.HasSuffix(strings.TrimSpace(got), "/sub") {
		t.Errorf("defaults.run.working-directory 的表达式：%q", got)
	}
	if got := stepOut(t, doc, 1); !strings.HasSuffix(strings.TrimSpace(got), "/sub/deeper") {
		t.Errorf("working-directory 的表达式：%q", got)
	}
	// 求出来越界 / 求不出来：这一步失败
	for name, step := range map[string]map[string]any{
		"escape": {"name": "x", "run": "pwd", "working-directory": "${{ matrix.dir }}/../../../"},
		"broken": {"name": "x", "run": "pwd", "working-directory": "pre-${{ fromJSON('x') }}"},
	} {
		h := newActionsHarness(t, actionsBasePath(t, "bash"))
		doc := actionsDocOf(t, h.mustRun(actionsBashPayload([]any{step}, job)))
		if doc.Conclusion != "failure" || doc.Steps[0].ExitCode != nil {
			t.Errorf("%s：conclusion=%q step=%+v", name, doc.Conclusion, doc.Steps[0])
		}
		if name == "escape" && !strings.HasPrefix(doc.Steps[0].Error, "working-directory 必须是工作目录内的相对路径") {
			t.Errorf("越界的说明：%q", doc.Steps[0].Error)
		}
		if name == "broken" && !strings.HasPrefix(doc.Steps[0].Error, "working-directory 求值失败：") {
			t.Errorf("求值失败的说明：%q", doc.Steps[0].Error)
		}
	}
}

/* ───────── 文件命令与环境变量的纯函数 ───────── */

func TestEnvFilePairs(t *testing.T) {
	got, problem := envFilePairs([]byte("A=1\n\nB=two words\nC={\"k\": \"v\"}\nD<<EOF\nl1\n\nl3\nEOF\nA=2"), false)
	want := map[string]string{"A": "2", "B": "two words", "C": `{"k": "v"}`, "D": "l1\n\nl3"}
	if problem != "" || !reflect.DeepEqual(got, want) {
		t.Errorf("解析：%v %q，want %v", got, problem, want)
	}
	// 名字与值都不裁空白；值里的 = 是值的一部分
	if got, problem = envFilePairs([]byte(" K = a=b \n"), false); problem != "" || !reflect.DeepEqual(got, map[string]string{" K ": " a=b "}) {
		t.Errorf("空白原样：%v %q", got, problem)
	}
	// Windows 上 \r\n 是一个换行；别的平台上 \r 属于行内容
	if got, _ = envFilePairs([]byte("A=1\r\nK<<EOF\r\nx\r\nEOF\r\n"), true); !reflect.DeepEqual(got, map[string]string{"A": "1", "K": "x"}) {
		t.Errorf("Windows：%v", got)
	}
	if got, _ = envFilePairs([]byte("A=1\r\nB=2\r\n"), false); !reflect.DeepEqual(got, map[string]string{"A": "1\r", "B": "2\r"}) {
		t.Errorf("类 Unix：%v", got)
	}
	bad := []struct{ data, want string }{
		{"NOEQ\n", "第 1 行格式不对（要 名字=值 或 名字<<分隔符）"},
		{"=v\n", "第 1 行格式不对（名字为空）"},
		{"a=b\nX<<\n", "第 2 行格式不对（要 名字<<分隔符）"},
		{"a=b\n<<EOF\n", "第 2 行格式不对（要 名字<<分隔符）"},
		{"a=b\nK<<EOF\nx\n", "第 2 行的多行值找不到分隔符 EOF"},
		{"a=b\nX\x00\n", "第 2 行含 NUL 字符"},
		{"K<<EOF\nx\ny\x00\nEOF\n", "第 3 行含 NUL 字符"},
	}
	for _, c := range bad {
		if got, problem := envFilePairs([]byte(c.data), false); got != nil || problem != c.want {
			t.Errorf("%q：%v %q，want %q", c.data, got, problem, c.want)
		}
	}
}

func TestFileLines(t *testing.T) {
	for _, c := range []struct {
		text    string
		windows bool
		want    []string
	}{
		{"", false, []string{}},
		{"a\nb\n", false, []string{"a", "b"}},
		{"a\nb", false, []string{"a", "b"}},
		{"a\n\nb\n\n", false, []string{"a", "", "b", ""}},
		{"a\r\nb\r\n", true, []string{"a", "b"}},
		{"a\r\nb\r\n", false, []string{"a\r", "b\r"}},
	} {
		if got := fileLines(c.text, c.windows); !reflect.DeepEqual(got, c.want) {
			t.Errorf("fileLines(%q, %v) = %q，want %q", c.text, c.windows, got, c.want)
		}
	}
}

func TestPrependPathAndReservedEnv(t *testing.T) {
	sep := string(os.PathListSeparator)
	if got := prependPath([]string{"PATH=/usr/bin", "X=1"}, nil); !reflect.DeepEqual(got, []string{"PATH=/usr/bin", "X=1"}) {
		t.Errorf("没有要加的：%q", got)
	}
	// adds 就是拼进 PATH 的顺序：最后收下的排在最前，后面才是原来的 PATH
	want := []string{"PATH=" + "/a" + sep + "/b" + sep + "/usr/bin", "X=1"}
	if got := prependPath([]string{"PATH=/usr/bin", "X=1"}, []string{"/a", "/b"}); !reflect.DeepEqual(got, want) {
		t.Errorf("GITHUB_PATH 的顺序：%q，want %q", got, want)
	}
	if got := prependPath([]string{"X=1"}, []string{"/a"}); !reflect.DeepEqual(got, []string{"X=1", "PATH=/a" + sep}) {
		t.Errorf("基础环境里没有 PATH：%q", got)
	}
	for _, c := range []struct {
		key  string
		node bool
		want string
	}{
		{"GITHUB_REF", false, "GITHUB_REF 被忽略：GITHUB_* / RUNNER_* 不能覆盖"},
		{"github_ref", false, "github_ref 被忽略：GITHUB_* / RUNNER_* 不能覆盖"},
		{"RUNNER_DEBUG", false, "RUNNER_DEBUG 被忽略：GITHUB_* / RUNNER_* 不能覆盖"},
		{"NODE_OPTIONS", true, "NODE_OPTIONS 被忽略：NODE_OPTIONS 不能经 GITHUB_ENV 设置"},
		{"node_options", true, "node_options 被忽略：NODE_OPTIONS 不能经 GITHUB_ENV 设置"},
		{"NODE_OPTIONS", false, ""},
		{"CI", true, ""},
		{"MY_GITHUB_X", true, ""},
	} {
		if got := reservedEnv(c.key, c.node); got != c.want {
			t.Errorf("reservedEnv(%q, %v) = %q，want %q", c.key, c.node, got, c.want)
		}
	}
	if got := clipNotes([]string{"a", "b", "c", "d", "e"}); !reflect.DeepEqual(got, []string{"a", "b", "c", "d"}) {
		t.Errorf("notes 至多 %d 条：%v", actionsMaxNotes, got)
	}
	if got := clipNotes(nil); got != nil {
		t.Errorf("没有 notes 就是 nil：%v", got)
	}
	if got := clipNotes([]string{strings.Repeat("长", 300)}); len([]rune(got[0])) != actionsNoteWidth {
		t.Errorf("每条 note 截到 %d 字符：%d", actionsNoteWidth, len([]rune(got[0])))
	}
}
