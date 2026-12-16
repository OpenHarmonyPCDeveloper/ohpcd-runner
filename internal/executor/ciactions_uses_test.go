// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

// ci.actions 的 uses 步骤的测试（PROTOCOL §3.13「uses 步骤」、§3.15 源码包）：内置 actions/checkout、本地复合动作、
// 远端动作（复合 / JS）、各种情形下的失败说明。取源码与下载动作的通道都用假的——不连任何服务，也不需要 git。
// 脚本步骤对着真 bash 跑（PATH 上没有 bash 才跳过），与 ciactions_test.go 的做法一致。

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/miniyaml"
)

const usesTestSHA = "0123456789abcdef0123456789abcdef01234567"

// fakeSource 是假的取源码通道：记下每次要的规格，交回固定的源码包（或一个错误）。
type fakeSource struct {
	data   []byte
	err    error
	spec   SourceSpec
	taskID string
	calls  int
}

func (f *fakeSource) Open(_ context.Context, taskID string, spec SourceSpec) (io.ReadCloser, int64, error) {
	f.calls++
	f.spec, f.taskID = spec, taskID
	if f.err != nil {
		return nil, 0, f.err
	}
	return io.NopCloser(bytes.NewReader(f.data)), int64(len(f.data)), nil
}

// fakeDownload 是假的下载动作通道：记下地址，按地址交回动作包（或一个错误）。
type fakeDownload struct {
	serve func(rawURL string) ([]byte, error)
	urls  []string
}

func (f *fakeDownload) fetch(_ context.Context, rawURL string) (io.ReadCloser, int64, error) {
	f.urls = append(f.urls, rawURL)
	if f.serve == nil {
		return nil, 0, errors.New("没有准备这个地址的动作包")
	}
	data, err := f.serve(rawURL)
	if err != nil {
		return nil, 0, err
	}
	return io.NopCloser(bytes.NewReader(data)), int64(len(data)), nil
}

var availableSource = map[string]any{"available": true, "repository": "acme/app", "ref": "main", "sha": usesTestSHA}

// withSource 给作业配上源码说明（payload.job.source）；src 为 nil = 载荷里没有这个键
func withSource(job map[string]any, src map[string]any) map[string]any {
	if job == nil {
		job = map[string]any{}
	}
	if src != nil {
		job["source"] = src
	}
	return job
}

// writeTree 往任务目录里放文件（跑之前：本地动作、检出目录里原有的东西）
func writeTree(t *testing.T, h *actionsHarness, files map[string]string) {
	t.Helper()
	for _, rel := range sortedKeys(files) {
		p := h.hostPath(rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(files[rel]), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// repoArchive 打一个动作仓库的归档：仓库根的内容外面有一层目录（GitHub 的仓库归档都是这个形状）
func repoArchive(t *testing.T, top string, files map[string]string) []byte {
	t.Helper()
	entries := []tgzEntry{{name: top + "/", typ: tar.TypeDir}}
	for _, rel := range sortedKeys(files) {
		entries = append(entries, tgzEntry{name: top + "/" + rel, body: files[rel]})
	}
	return buildTarGz(t, entries...)
}

func stepError(t *testing.T, doc jobResult, i int) string {
	t.Helper()
	return actionsStepAt(t, doc, i).Error
}

/* ───────── 纯函数 ───────── */

func TestParseUses(t *testing.T) {
	remote := func(raw, owner, repo, sub, ref string) usesRef {
		return usesRef{kind: usesRemote, raw: raw, owner: owner, repo: repo, sub: sub, ref: ref}
	}
	bad := func(raw, problem string) struct {
		raw     string
		want    usesRef
		problem string
	} {
		return struct {
			raw     string
			want    usesRef
			problem string
		}{raw, usesRef{kind: usesInvalid, raw: strings.TrimSpace(raw)}, problem}
	}
	cases := []struct {
		raw     string
		want    usesRef
		problem string
	}{
		{"actions/checkout@v4", usesRef{kind: usesCheckout, raw: "actions/checkout@v4", owner: "actions", repo: "checkout", ref: "v4"}, ""},
		{" ACTIONS/Checkout@main ", usesRef{kind: usesCheckout, raw: "ACTIONS/Checkout@main", owner: "ACTIONS", repo: "Checkout", ref: "main"}, ""},
		{"./.github/actions/hello", usesRef{kind: usesLocal, raw: "./.github/actions/hello", path: ".github/actions/hello"}, ""},
		{"$/tools/setup", usesRef{kind: usesSelf, raw: "$/tools/setup", path: "tools/setup"}, ""},
		{"docker://alpine:3.8", usesRef{kind: usesDocker, raw: "docker://alpine:3.8"}, ""},
		{"acme/act@v1", remote("acme/act@v1", "acme", "act", "", "v1"), ""},
		{"acme/mono/tools/setup@v1.2", remote("acme/mono/tools/setup@v1.2", "acme", "mono", "tools/setup", "v1.2"), ""},
		{"acme/act@release/1.x", remote("acme/act@release/1.x", "acme", "act", "", "release/1.x"), ""},
		{"acme/act@" + usesTestSHA, remote("acme/act@"+usesTestSHA, "acme", "act", "", usesTestSHA), ""},
		{"acme/act@" + strings.ToUpper(usesTestSHA), remote("acme/act@"+strings.ToUpper(usesTestSHA), "acme", "act", "", usesTestSHA), ""},
		bad("", "uses 是空的"),
		{"acme/act@v1\nx", usesRef{kind: usesInvalid}, "uses 里有换行或 NUL"},
		{"acme/act@v1\x00", usesRef{kind: usesInvalid}, "uses 里有换行或 NUL"},
		bad("./", "动作路径"),
		bad("./../secret", "不能用 . 或 .."),
		bad("./a/../b", "不能用 . 或 .."),
		bad(`.\actions\x`, "本地动作要写成 ./<路径>"),
		bad("acme/act", "owner/repo[/路径]@ref"),
		bad("acme/act@", "@ 后面要写版本"),
		bad("acme@v1", "owner/repo[/路径]@ref"),
		bad("acme/act@v1?x=1", "版本里有不能用的字符"),
		bad("acme/act@../x", "版本里有不能用的字符"),
		bad("acme/act@v1/../x", "版本里有不能用的字符"),
		bad("acme/act@v1//x", "版本里有不能用的字符"),
		bad("acme/act/a@b@v1", "路径里只能用字母、数字"),
		bad("/acme/act@v1", "owner/repo[/路径]@ref"),
		bad("acme/act/..@v1", "不能用 . 或 .."),
		bad("acme/..@v1", "owner/repo[/路径]@ref"),
		bad("acme/.@v1", "owner/repo[/路径]@ref"),
		bad("acme/act/./x@v1", "不能用 . 或 .."),
		bad("././x", "不能用 . 或 .."),
	}
	for _, c := range cases {
		got, problem := parseUses(c.raw)
		if got != c.want || !strings.Contains(problem, c.problem) || (problem == "") != (c.problem == "") {
			t.Errorf("parseUses(%q) = %+v, %q；want %+v, %q", c.raw, got, problem, c.want, c.problem)
		}
	}
}

func TestCheckoutProblem(t *testing.T) {
	// 预检（static = true）：带表达式的值这时判不了；运行时按求出来的值判
	cases := []struct {
		what        string
		with        map[string]string
		problem     string
		unsupported bool
	}{
		{"什么都不写", nil, "", false},
		{"空值等于没写", map[string]string{"fetch-depth": " ", "path": ""}, "", false},
		{"fetch-depth 1", map[string]string{"fetch-depth": "1"}, "", false},
		{"fetch-depth 0", map[string]string{"fetch-depth": "0"}, "steps[1].with.fetch-depth（源码是控制面给的快照，没有提交历史：fetch-depth 只接受 1 或不写）", true},
		{"lfs 关着（与默认值一样）", map[string]string{"lfs": "false", "submodules": "FALSE"}, "", false},
		{"lfs 开着", map[string]string{"lfs": "true"}, "steps[1].with.lfs（源码包里没有LFS 对象，这个输入不生效）", true},
		{"取标签", map[string]string{"fetch-tags": "true"}, "steps[1].with.fetch-tags（源码包里没有标签，这个输入不生效）", true},
		{"不保存凭据（与实际一致）", map[string]string{"persist-credentials": "false"}, "", false},
		{"保存凭据", map[string]string{"persist-credentials": "true"}, "steps[1].with.persist-credentials（源码包不带 .git，没有凭据可保存）", true},
		{"过滤器", map[string]string{"filter": "blob:none"}, "steps[1].with.filter（源码是控制面给的完整快照，不能按过滤器取一部分）", true},
		{"稀疏检出", map[string]string{"sparse-checkout": "src"}, "steps[1].with.sparse-checkout（源码是控制面给的完整快照，不做稀疏检出）", true},
		{"令牌", map[string]string{"token": "ghp_x"}, "steps[1].with.token（源码由控制面取，工位不持有访问令牌）", true},
		{"ssh", map[string]string{"ssh-key": "k", "ssh-user": "bob"}, "steps[1].with.ssh-key（源码由控制面取，不走 SSH）", true},
		{"站点", map[string]string{"github-server-url": "https://x"}, "steps[1].with.github-server-url（从哪个站点取源码由控制面决定（payload.job.source））", true},
		{"不认识的键", map[string]string{"nope": "1"}, "steps[1].with.nope：actions/checkout 没有这个输入", false},
		{"表达式：求出来是 0", map[string]string{"fetch-depth": "0"}, "steps[1].with.fetch-depth（源码是控制面给的快照，没有提交历史：fetch-depth 只接受 1 或不写）", true},
		{"表达式：求出来是 1", map[string]string{"fetch-depth": "1"}, "", false},
		{"没有区别的输入原样接受", map[string]string{"show-progress": "false", "ssh-strict": "false", "clean": "false", "ref": "x", "repository": "a/b"}, "", false},
	}
	for _, c := range cases {
		problem, unsupported := checkoutProblem(c.with, "steps[1]", false, "")
		if problem != c.problem || unsupported != c.unsupported {
			t.Errorf("%s：checkoutProblem = %q, %v；want %q, %v", c.what, problem, unsupported, c.problem, c.unsupported)
		}
	}
	// 预检时带表达式的值放行，到运行时再判
	for _, v := range []string{"${{ fromJSON('0') }}", "${{ fromJSON('1') }}", "${{ vars.d }}"} {
		if problem, _ := checkoutProblem(map[string]string{"fetch-depth": v}, "steps[1]", true, ""); problem != "" {
			t.Errorf("预检不该判带表达式的值 %q：%s", v, problem)
		}
	}
	// 预检：不认识的键是写错（invalid），不是「不支持」；字面值的问题在预检里就报
	job := actionsParsed(t, []any{map[string]any{"uses": "actions/checkout@v4", "with": map[string]any{"nope": "1"}}}, nil)
	if p := preflightProblem(job); p != "steps[1].with.nope：actions/checkout 没有这个输入" {
		t.Errorf("不认识的输入应在预检里报 invalid：%s", p)
	}
	job = actionsParsed(t, []any{map[string]any{"uses": "actions/checkout@v4", "with": map[string]any{"fetch-depth": "0"}}}, nil)
	if p := preflightProblem(job); !strings.Contains(p, "unsupported: steps[1].with.fetch-depth（") {
		t.Errorf("fetch-depth 不是 1 应在预检里报 unsupported：%s", p)
	}
	job = actionsParsed(t, []any{map[string]any{"uses": "actions/checkout@v4", "with": map[string]any{"fetch-depth": "${{ fromJSON('0') }}"}}}, nil)
	if p := preflightProblem(job); p != "" {
		t.Errorf("带表达式的输入预检不该拦：%s", p)
	}
	job = actionsParsed(t, []any{map[string]any{"uses": "actions/checkout@v4", "with": map[string]any{"fetch-depth": "${{ fromJSON(' }"}}}, nil)
	if p := preflightProblem(job); !strings.Contains(p, "steps[1].with.fetch-depth") {
		t.Errorf("with 里写错的表达式应在预检里报：%s", p)
	}
	job = actionsParsed(t, []any{map[string]any{"uses": "${{ matrix.action }}"}}, nil)
	if p := preflightProblem(job); p != "" {
		t.Errorf("带表达式的 uses 预检不该拦：%s", p)
	}
	job = actionsParsed(t, []any{map[string]any{"uses": "acme/act"}}, nil)
	if p := preflightProblem(job); !strings.HasPrefix(p, "steps[1].uses：远端动作要写成 owner/repo[/路径]@ref") {
		t.Errorf("写错的 uses 应在预检里报 invalid：%s", p)
	}
	// actions_base_url 的形状在预检里查
	for _, bad := range []string{"http://github.com", "https://user:pw@github.com", "https://github.com?x=1", "https://github.com/#f", "github.com"} {
		job = actionsParsed(t, []any{map[string]any{"run": "true"}}, map[string]any{"actions_base_url": bad})
		if p := preflightProblem(job); !strings.Contains(p, "job.actions_base_url：必须是 https://主机[/前缀] 这样的地址") {
			t.Errorf("actions_base_url=%q 应报 invalid：%s", bad, p)
		}
	}
	if p := preflightProblem(actionsParsed(t, []any{map[string]any{"run": "true"}}, map[string]any{"actions_base_url": "https://ghe.example.com/"})); p != "" {
		t.Errorf("合法的 actions_base_url 不该报：%s", p)
	}
}

func TestActionArchiveURL(t *testing.T) {
	sha := usesTestSHA
	cases := []struct{ base, raw, url string }{
		{"https://github.com", "acme/act@" + sha, "https://codeload.github.com/acme/act/tar.gz/" + sha},
		{"https://GitHub.com/", "acme/act@" + sha, "https://codeload.github.com/acme/act/tar.gz/" + sha},
		{"https://github.com", "acme/mono/tools/setup@v1", "https://codeload.github.com/acme/mono/tar.gz/v1"},
		{"https://github.com", "acme/act@release/1.x", "https://codeload.github.com/acme/act/tar.gz/release/1.x"},
		{"https://ghe.example.com", "acme/act@v1", "https://ghe.example.com/api/v3/repos/acme/act/tarball/v1"},
		{"https://mirror.example.com/github/", "acme/act@v1", "https://mirror.example.com/github/api/v3/repos/acme/act/tarball/v1"},
	}
	for _, c := range cases {
		ref, problem := parseUses(c.raw)
		if problem != "" {
			t.Fatalf("parseUses(%s)：%s", c.raw, problem)
		}
		if got := actionArchiveURL(c.base, ref); got != c.url {
			t.Errorf("actionArchiveURL(%q, %q) = %q，want %q", c.base, c.raw, got, c.url)
		}
	}
	if got := gitRepoURL("https://github.com", usesRef{owner: "acme", repo: "act"}); got != "https://github.com/acme/act.git" {
		t.Errorf("gitRepoURL = %q", got)
	}
}

func TestPickResolvedRef(t *testing.T) {
	a, b, c := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "cccccccccccccccccccccccccccccccccccccccc"
	out := a + "\tHEAD\n" + b + "\trefs/heads/main\n" + c + "\trefs/tags/v1\n" + a + "\trefs/tags/v1^{}\n" + "zz\trefs/heads/other\n"
	if got := pickResolvedRef(out, "main"); got != b {
		t.Errorf("分支：%q", got)
	}
	if got := pickResolvedRef(out, "v1"); got != a { // 附注标签指向的那个提交
		t.Errorf("附注标签：%q", got)
	}
	if got := pickResolvedRef(out, "nope"); got != "" {
		t.Errorf("没有的引用：%q", got)
	}
	if got := pickResolvedRef(c+"\trefs/tags/light\n", "light"); got != c {
		t.Errorf("轻量标签：%q", got)
	}
	if got := pickResolvedRef(strings.ToUpper(a)+"\trefs/heads/main\n", "main"); got != a {
		t.Errorf("提交号归一成小写：%q", got)
	}
}

func TestParseActionManifest(t *testing.T) {
	composite := `
name: Hello
inputs:
  who:
    description: who
    default: world
  n:
    default: 3.10
  none:
    default:
outputs:
  msg:
    description: said
    value: ${{ steps.say.outputs.msg }}
runs:
  using: composite
  env:
    A: b
  steps:
    - run: echo hi
      shell: bash
    - uses: ./other
      with:
        x: '1'
`
	m, problem := parseActionManifest([]byte(composite), "action.yml")
	if problem != "" {
		t.Fatalf("复合动作清单：%s", problem)
	}
	if m.using != "composite" || m.main != "" || m.env["A"] != "b" || len(m.steps) != 2 ||
		m.steps[0].run != "echo hi" || m.steps[0].shell != "bash" || m.steps[1].uses != "./other" || m.steps[1].with["x"] != "1" {
		t.Errorf("复合动作解析不对：%+v %+v", m, m.steps)
	}
	if len(m.inputs) != 3 || m.inputs[0].name != "who" || m.inputs[0].def != "world" || !m.inputs[0].hasDef || m.inputs[1].def != "3.10" || m.inputs[2].hasDef {
		t.Errorf("inputs 解析不对：%+v", m.inputs)
	}
	if len(m.outputs) != 1 || m.outputs[0].name != "msg" || m.outputs[0].value != "${{ steps.say.outputs.msg }}" {
		t.Errorf("outputs 解析不对：%+v", m.outputs)
	}
	if merged, notes := mergeInputs(m, map[string]string{"who": "ci", "extra": "x"}); !reflect.DeepEqual(merged, map[string]string{"who": "ci", "n": "3.10"}) ||
		!reflect.DeepEqual(notes, []string{"Unexpected input(s) 'extra', valid inputs are [who, n, none]"}) {
		t.Errorf("输入合并不对：%v %v", merged, notes)
	}
	if merged, notes := mergeInputs(m, nil); !reflect.DeepEqual(merged, map[string]string{"who": "world", "n": "3.10"}) || notes != nil {
		t.Errorf("没给输入 = 全用默认值：%v %v", merged, notes)
	}
	if m.steps[0].where != "runs.steps[0]" || m.steps[0].number != 0 || m.steps[0].defaultName != "Run echo hi" {
		t.Errorf("子步骤的位置信息不对：%+v", m.steps[0])
	}

	js, problem := parseActionManifest([]byte("runs:\n  using: node20\n  main: dist/index.js\n  pre: setup.js\n"), "action.yaml")
	if problem != "" || js.using != "node20" || js.main != "dist/index.js" || !js.prePost {
		t.Errorf("JS 动作解析不对：%+v %s", js, problem)
	}
	if _, problem := parseActionManifest([]byte("runs:\n  using: NODE\n  main: ./x.js\n"), "a"); problem != "" {
		t.Errorf("using 不分大小写：%s", problem)
	}
	if _, problem := parseActionManifest([]byte("runs:\n  using: docker\n  image: alpine\n"), "a"); problem != "" {
		t.Errorf("Docker 动作的清单本身是合法的（支不支持在运行时才判）：%s", problem)
	}

	cases := []struct {
		what, body, problem string
	}{
		{"不是 YAML", "a: [b", "action.yml 第 1 行："},
		{"顶层不是映射", "- a\n- b\n", "action.yml：内容必须是一个映射"},
		{"没有 runs", "name: x\n", "action.yml：缺少 runs"},
		{"没有 using", "runs:\n  main: x\n", "action.yml：runs.using 没有写"},
		{"不认识的 using", "runs:\n  using: python\n", "'using: python' is not supported, use 'docker', 'node12', 'node16', 'node20' or 'node24' instead."},
		{"JS 动作没有 main", "runs:\n  using: node20\n", "action.yml：JS 动作要写 runs.main（入口脚本）"},
		{"main 越出动作目录", "runs:\n  using: node20\n  main: ../x.js\n", "runs.main 必须是动作目录里的相对路径"},
		{"main 是绝对路径", "runs:\n  using: node20\n  main: /etc/passwd\n", "runs.main 必须是动作目录里的相对路径"},
		{"复合动作没有 steps", "runs:\n  using: composite\n", "复合动作的 runs.steps 必须是非空的数组"},
		{"复合动作写了 main", "runs:\n  using: composite\n  main: x\n  steps:\n    - run: x\n", "复合动作不能写 runs.main"},
		{"子步骤没有 run 也没有 uses", "runs:\n  using: composite\n  steps:\n    - shell: bash\n", "runs.steps[0] 必须有 run 或 uses 之一"},
		{"子步骤有不认识的键", "runs:\n  using: composite\n  steps:\n    - run: x\n      nope: 1\n", `复合动作的 steps 里没有 "nope" 这个键`},
		{"子步骤不是映射", "runs:\n  using: composite\n  steps:\n    - run\n", "runs.steps[0] 必须是映射"},
		{"inputs 不是映射", "inputs:\n  - a\nruns:\n  using: composite\n  steps:\n    - run: x\n", "action.yml：inputs 必须是映射"},
		{"输入名不合法", "inputs:\n  a b:\n    default: x\nruns:\n  using: composite\n  steps:\n    - run: x\n", `输入名 "a b" 不合法`},
		{"outputs 缺 value", "outputs:\n  a:\n    description: x\nruns:\n  using: composite\n  steps:\n    - run: x\n", "outputs.a 要写成 value: …"},
		{"runs.env 的值不是标量", "runs:\n  using: composite\n  env:\n    A:\n      b: 1\n  steps:\n    - run: x\n", "action.yml：runs.env.A 必须是标量"},
	}
	for _, c := range cases {
		if _, problem := parseActionManifest([]byte(c.body), "action.yml"); !strings.Contains(problem, c.problem) {
			t.Errorf("%s：problem = %q，应含 %q", c.what, problem, c.problem)
		}
	}
	empty := &isolation.TaskDir{TaskID: "t-manifest", Host: t.TempDir()}
	defer empty.CloseRoot()
	if _, problem := loadActionManifest(empty, "."); problem != "动作目录里没有 action.yml" {
		t.Errorf("没有清单：%s", problem)
	}
	// 清单太大：不解析
	big := &isolation.TaskDir{TaskID: "t-manifest-big", Host: t.TempDir()}
	defer big.CloseRoot()
	if err := os.WriteFile(filepath.Join(big.Host, "action.yaml"), bytes.Repeat([]byte("#"), miniyaml.MaxBytes+1), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, problem := loadActionManifest(big, "."); !strings.Contains(problem, "超过") {
		t.Errorf("超过上限的清单：%s", problem)
	}
}

// parseStepFields 新增的形状检查与 job.source / actions_base_url 的解析
func TestParseUsesStepShape(t *testing.T) {
	cases := []struct {
		what string
		step map[string]any
		re   string
	}{
		{"run 与 uses 同时写", map[string]any{"run": "x", "uses": "a/b@v1"}, `steps\[0\] 的 run 与 uses 只能写一个`},
		{"脚本步骤写 with", map[string]any{"run": "x", "with": map[string]any{"a": "1"}}, `steps\[0\]\.with：只有 uses 的步骤才能写 with`},
		{"with 不是对象", map[string]any{"uses": "a/b@v1", "with": "x"}, `steps\[0\]\.with 必须是对象`},
		{"with 的值是对象", map[string]any{"uses": "a/b@v1", "with": map[string]any{"a": map[string]any{"b": 1}}}, `steps\[0\]\.with\.a 必须是标量`},
		{"with 的键不合法", map[string]any{"uses": "a/b@v1", "with": map[string]any{"a b": "1"}}, `steps\[0\]\.with\.a b：输入名只能以字母或 _ 开头`},
	}
	for _, c := range cases {
		_, err := parseActionsJob(actionsJSON(t, actionsPayload([]any{c.step}, nil)))
		var f *Failure
		if !errors.As(err, &f) || f.IsInfra || !regexp.MustCompile(c.re).MatchString(err.Error()) {
			t.Errorf("%s：%v", c.what, err)
		}
	}
	job := actionsParsed(t, []any{map[string]any{"uses": "a/b@v1", "with": map[string]any{"n": 3, "b": true, "e": nil}}}, map[string]any{
		"source": map[string]any{"available": true, "repository": "a/b", "ref": "r", "sha": "s"}, "actions_base_url": "https://ghe.example.com"})
	if job.source == nil || !job.source.available || job.source.repository != "a/b" || job.source.ref != "r" || job.source.sha != "s" || job.actionsBaseURL != "https://ghe.example.com" {
		t.Errorf("job.source / actions_base_url 解析不对：%+v %q", job.source, job.actionsBaseURL)
	}
	if !reflect.DeepEqual(job.steps[0].with, map[string]string{"n": "3", "b": "true", "e": ""}) {
		t.Errorf("with 的标量应转字符串：%v", job.steps[0].with)
	}
	for _, v := range []any{"x", map[string]any{"available": "true"}, map[string]any{"available": nil}} {
		if job := actionsParsed(t, []any{map[string]any{"run": "x"}}, map[string]any{"source": v}); job.source != nil && job.source.available {
			t.Errorf("source=%v = 没有提供源码：%+v", v, job.source)
		}
	}
	if job := actionsParsed(t, []any{map[string]any{"run": "x"}}, nil); job.source != nil || job.actionsBaseURL != "" {
		t.Errorf("没写 = 没有源码、缺省站点：%+v %q", job.source, job.actionsBaseURL)
	}
	if job := actionsParsed(t, []any{map[string]any{"run": "x"}}, map[string]any{"source": map[string]any{"available": false}}); job.source == nil || job.source.available {
		t.Errorf("available: false：%+v", job.source)
	}
}

/* ───────── 内置 actions/checkout ───────── */

func TestActionsCheckout(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	src := &fakeSource{data: buildTarGz(t,
		tgzEntry{name: "src/", typ: tar.TypeDir},
		tgzEntry{name: "README.md", body: "hello\n"},
		tgzEntry{name: "src/main.c", body: "int main(void){return 0;}\n"},
		tgzEntry{name: "src/run.sh", body: "#!/bin/sh\n", mode: 0o755})}
	h.source = src
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"uses": "actions/checkout@v4", "id": "checkout"},
		map[string]any{"run": "cat README.md src/main.c > out.txt\n" +
			"printf '%s\\n' \"$GITHUB_WORKSPACE\" \"${{ steps.checkout.outputs.sha }}\" \"${{ steps.checkout.outputs.ref }}\" \"${{ steps.checkout.outputs.commit }}\" >> out.txt\n" +
			"test -f \"${{ github.workspace }}/README.md\" && echo in-workspace >> out.txt"},
	}, withSource(nil, availableSource)))
	if out.Conclusion != "success" {
		t.Fatalf("conclusion = %s：%+v", out.Conclusion, actionsDocOf(t, out))
	}
	doc := actionsDocOf(t, out)
	step := actionsStepAt(t, doc, 0)
	if step.Name != "Run actions/checkout@v4" || step.ID == nil || *step.ID != "checkout" || step.Outcome != "success" || step.Conclusion != "success" ||
		step.Error != "" || step.ExitCode == nil || *step.ExitCode != 0 || step.StartedAt == nil {
		t.Errorf("检出这一步不对：%+v", step)
	}
	// 源码包解到了任务目录本身；执行位保留（Windows 的文件系统不记执行位，不查）
	if runtime.GOOS != "windows" {
		if st, err := os.Stat(filepath.Join(h.dir.Host, "src", "run.sh")); err != nil || st.Mode()&0o111 == 0 {
			t.Errorf("src/run.sh 的执行位没保留：%v", err)
		}
	}
	want := "hello\nint main(void){return 0;}\n" + h.dir.Host + "\n" + usesTestSHA + "\nmain\n" + usesTestSHA + "\nin-workspace\n"
	if got := string(h.file("out.txt")); got != want {
		t.Errorf("检出后的工作目录 / 输出不对：\n got %q\nwant %q", got, want)
	}
	// 取的是本任务的源码：仓库 / ref / 提交号按 job.source 交给控制面
	if src.calls != 1 || src.taskID != actionsTestTaskID ||
		src.spec != (SourceSpec{Repository: "acme/app", Ref: "main", Sha: usesTestSHA}) {
		t.Errorf("取源码的规格不对：%+v %d %s", src.spec, src.calls, src.taskID)
	}
	// 日志同 actions/runner + actions/checkout 的样子
	recs, _ := readJobLog(t, out.JobLog)
	if start, _ := logStepRecs(t, recs, 1); start.str("name") != "Run actions/checkout@v4" || start.str("shell") != "" {
		t.Errorf("日志里这一步的开始记录：%v", start.fields)
	}
	wantLog := "##[group]Run actions/checkout@v4\n##[endgroup]\nSyncing repository: acme/app\n  PATH: ./\n  REF: main\n  REF SHA: " + usesTestSHA +
		"\nChecking out the ref\nWorking directory is now '" + h.dir.Host + "'\n"
	if got := logDataOf(t, recs, 1, streamOut); got != wantLog {
		t.Errorf("检出的日志不对：\n got %q\nwant %q", got, wantLog)
	}
	assertLogEnd(t, recs, false)
}

// with：repository 只能是本任务的仓库（不分大小写）；ref 覆盖 job.source.ref；日志里列出给的输入
func TestActionsCheckoutWithInputs(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	src := &fakeSource{data: buildTarGz(t, tgzEntry{name: "f.txt", body: "f\n"}, tgzEntry{name: "old/", typ: tar.TypeDir},
		tgzEntry{name: "old/x", body: "x\n"})}
	h.source = src
	writeTree(t, h, map[string]string{"old-before.txt": "x\n"})
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"uses": "actions/checkout@v4", "with": map[string]any{
			"repository": "ACME/APP", "ref": "${{ 'fe' }}ature", "clean": "true", "fetch-depth": "1", "show-progress": "false"}},
	}, withSource(nil, availableSource)))
	step := actionsStepAt(t, actionsDocOf(t, out), 0)
	if out.Conclusion != "success" || step.Conclusion != "success" {
		t.Fatalf("检出失败：%s %+v", out.Conclusion, step)
	}
	if src.spec.Ref != "feature" {
		t.Errorf("with.ref 应覆盖 job.source.ref：%+v", src.spec)
	}
	if !h.exists("f.txt") || h.exists("old-before.txt") {
		t.Error("clean: true：原有的东西清掉，源码包解出来")
	}
	recs, _ := readJobLog(t, out.JobLog)
	wantLog := "##[group]Run actions/checkout@v4\nwith:\n  clean: true\n  fetch-depth: 1\n  ref: feature\n  repository: ACME/APP\n  show-progress: false\n##[endgroup]\n" +
		"Syncing repository: ACME/APP\n  PATH: ./\n  REF: feature\n  REF SHA: " + usesTestSHA + "\nChecking out the ref\nWorking directory is now '" + h.dir.Host + "'\n"
	if got := logDataOf(t, recs, 1, streamOut); got != wantLog {
		t.Errorf("日志不对：\n got %q\nwant %q", got, wantLog)
	}
}

func TestActionsCheckoutPathAndClean(t *testing.T) {
	skipWithoutBash(t)
	tool := "name: Tool\noutputs:\n  r:\n    description: result\n    value: ${{ steps.s.outputs.r }}\nruns:\n  using: composite\n  steps:\n    - run: printf 'r=tool-ok\\n' >> \"$GITHUB_OUTPUT\"\n      id: s\n      shell: bash\n"
	archive := buildTarGz(t, tgzEntry{name: "new.txt", body: "new\n"}, tgzEntry{name: ".github/actions/tool/action.yml", body: tool})
	cases := []struct {
		what       string
		with       map[string]any
		self       bool     // 用 $/ 引用本地动作：所在仓库的根
		kept, gone []string // 检出后还在 / 没了的文件
		workspace  string   // 工作目录（任务进程眼里的路径）
	}{
		{"默认 clean：检出目录（任务目录）里原有的东西清掉", nil, false, nil, []string{"stale.txt", "keep.txt", "old/nested.txt"}, ""},
		{"clean: false：原有的东西留着", map[string]any{"clean": "false"}, false, []string{"stale.txt", "keep.txt"}, nil, ""},
		{"path：检出到子目录，任务目录里别的文件不动", map[string]any{"path": "sub"}, false, []string{"stale.txt"}, []string{"sub/old.txt"}, "sub"},
		{"path + clean: false：子目录里原有的东西留着", map[string]any{"path": "sub", "clean": "false"}, false, []string{"stale.txt", "sub/old.txt"}, nil, "sub"},
		{"path + $/：工作流里的 $/ 是检出的那个仓库的根", map[string]any{"path": "sub"}, true, []string{"stale.txt"}, []string{"sub/old.txt"}, "sub"},
		{"$/：检出目录就是任务目录时与 ./ 一样", nil, true, nil, []string{"stale.txt", "keep.txt", "old/nested.txt"}, ""},
	}
	for _, c := range cases {
		t.Run(c.what, func(t *testing.T) {
			h := newActionsHarness(t, actionsBasePath(t, "bash"))
			writeTree(t, h, map[string]string{"stale.txt": "s\n", "keep.txt": "k\n", "old/nested.txt": "n\n", "sub/old.txt": "o\n"})
			h.source = &fakeSource{data: archive}
			step := map[string]any{"uses": "actions/checkout@v4"}
			if c.with != nil {
				step["with"] = c.with
			}
			uses := "./.github/actions/tool"
			if c.self {
				uses = "$/.github/actions/tool"
			}
			out := h.mustRun(actionsBashPayload([]any{
				step,
				map[string]any{"uses": uses, "id": "tool"},
				map[string]any{"run": "printf 'ws=%s\\n' \"${{ steps.tool.outputs.r }}\" > ws.txt\n" +
					"printf '%s\\n' \"$GITHUB_WORKSPACE\" >> ws.txt\n" +
					"test -f \"$GITHUB_WORKSPACE/new.txt\" && echo in-ws >> ws.txt"},
			}, withSource(nil, availableSource)))
			if out.Conclusion != "success" {
				t.Fatalf("conclusion = %s：%+v", out.Conclusion, actionsDocOf(t, out))
			}
			for _, rel := range c.kept {
				if !h.exists(rel) {
					t.Errorf("%s 应该还在", rel)
				}
			}
			for _, rel := range c.gone {
				if h.exists(rel) {
					t.Errorf("%s 应该被清掉", rel)
				}
			}
			if !h.exists(pathJoin(c.workspace, "new.txt")) {
				t.Error("源码没有解到检出目录里")
			}
			if !h.exists(actionsRunnerDir) {
				t.Error("Runner 自己的目录不该被清掉")
			}
			// 检出到了子目录：GITHUB_WORKSPACE 指向它，之后的本地动作从这里找
			want := "ws=tool-ok\n" + h.hostPath(c.workspace) + "\nin-ws\n"
			if got := string(h.file("ws.txt")); got != want {
				t.Errorf("工作目录 / 本地动作不对：\n got %q\nwant %q", got, want)
			}
		})
	}
}

func pathJoin(a, b string) string {
	if a == "" {
		return b
	}
	return a + "/" + b
}

// 清空任务目录（actions/checkout 默认 clean）不能删掉作业进程的主目录与临时目录：作业的 HOME 与 TMPDIR 指向
// 任务目录里的 .home 与 tmp，删掉之后要用临时文件的程序（编译器等）在检出之后就建不出临时文件。
func TestActionsCheckoutKeepsHomeAndTmp(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	writeTree(t, h, map[string]string{"stale.txt": "s\n", ".home/.marker": "h\n", "tmp/kept.tmp": "t\n"})
	h.source = &fakeSource{data: buildTarGz(t, tgzEntry{name: "README.md", body: "hello\n"})}
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"uses": "actions/checkout@v4"},
		// 作业进程眼里的 HOME 与 TMPDIR 还是那两个目录：清空之前放进去的文件读得到
		map[string]any{"run": "test -d \"$HOME\" && test -d \"$TMPDIR\" && test -f \"$HOME/.marker\" && test -f \"$TMPDIR/kept.tmp\" && echo home-and-tmp-exist > out.txt"},
	}, withSource(nil, availableSource)))
	if out.Conclusion != "success" {
		t.Fatalf("conclusion = %s：%+v", out.Conclusion, actionsDocOf(t, out))
	}
	for _, rel := range []string{".home/.marker", "tmp/kept.tmp", "README.md"} {
		if !h.exists(rel) {
			t.Errorf("%s 应该还在", rel)
		}
	}
	if h.exists("stale.txt") {
		t.Error("stale.txt 在检出目录里，应该被清掉")
	}
	if got := string(h.file("out.txt")); got != "home-and-tmp-exist\n" {
		t.Errorf("检出之后作业进程读不到自己的主目录与临时目录：%q", got)
	}
}

// nestedSource 是说明了「给出的压缩包外面带一层包装目录」的取源码通道（实现 SourceArchiveNested）。
type nestedSource struct{ SourceFetcher }

func (*nestedSource) NestedArchive() bool { return true }

// GitHub 给的源码压缩包外面带一层包装目录（<owner>-<repo>-<版本>/）。取源码的通道说明了这一点时，内置 checkout
// 解包后把这一层去掉，仓库的根目录落在工作目录里；通道没有说明时原样解（控制面的源码包顶层就是仓库根目录）。
func TestActionsCheckoutStripsNestedArchive(t *testing.T) {
	skipWithoutBash(t)
	nested := buildTarGz(t, tgzEntry{name: "acme-app-abc123/README.md", body: "hello\n"})
	cases := []struct {
		what    string
		source  SourceFetcher
		present []string
		absent  []string
	}{
		{"通道说明了压缩包带包装目录", &nestedSource{&fakeSource{data: nested}},
			[]string{"README.md"}, []string{"acme-app-abc123"}},
		{"通道没有说明", &fakeSource{data: nested},
			[]string{"acme-app-abc123/README.md"}, []string{"README.md"}},
	}
	for _, c := range cases {
		t.Run(c.what, func(t *testing.T) {
			h := newActionsHarness(t, actionsBasePath(t, "bash"))
			h.source = c.source
			out := h.mustRun(actionsBashPayload([]any{map[string]any{"uses": "actions/checkout@v4"}}, withSource(nil, availableSource)))
			if out.Conclusion != "success" {
				t.Fatalf("conclusion = %s：%+v", out.Conclusion, actionsDocOf(t, out))
			}
			for _, rel := range c.present {
				if !h.exists(rel) {
					t.Errorf("检出之后工作目录里应该有 %s", rel)
				}
			}
			for _, rel := range c.absent {
				if h.exists(rel) {
					t.Errorf("检出之后工作目录里不该有 %s", rel)
				}
			}
		})
	}
}

func TestActionsCheckoutWithoutSource(t *testing.T) {
	skipWithoutBash(t)
	noSource := "控制面没有提供源码（payload.job.source 没有给出 available: true）：内置 actions/checkout 取不到仓库"
	cases := []struct {
		what      string
		source    map[string]any
		err       error
		noChannel bool
		fetched   int
		want      string
	}{
		{"没写 job.source", nil, nil, false, 0, noSource},
		{"available: false", map[string]any{"available": false}, nil, false, 0, noSource},
		{"available 不是布尔真", map[string]any{"available": "true"}, nil, false, 0, noSource},
		{"没有接通取源码的通道", availableSource, nil, true, 0,
			"这台工位没有接通取源码的通道：内置 actions/checkout 取不到仓库（Runner 没有注入 Source）"},
		{"控制面拒绝", availableSource, Fail("控制面没有给出源码包（HTTP 404 not_found）：no such ref"), false, 1,
			"控制面没有给出源码包（HTTP 404 not_found）：no such ref"},
	}
	for _, c := range cases {
		t.Run(c.what, func(t *testing.T) {
			h := newActionsHarness(t, actionsBasePath(t, "bash"))
			fetcher := &fakeSource{err: c.err}
			h.source = fetcher
			if c.noChannel {
				h.source = nil
			}
			out := h.mustRun(actionsBashPayload([]any{
				map[string]any{"uses": "actions/checkout@v4", "id": "co"},
				map[string]any{"run": "touch ran.txt", "if": "${{ steps.co.outputs.sha != '' }}"},
			}, withSource(nil, c.source)))
			doc := actionsDocOf(t, out)
			if out.Conclusion != "failure" || doc.Conclusion != "failure" || len(doc.Steps) != 2 {
				t.Fatalf("应当是作业失败（不是任务失败）：%s %+v %v", out.Conclusion, doc, out)
			}
			if got := stepError(t, doc, 0); got != c.want {
				t.Errorf("失败说明：\n got %q\nwant %q", got, c.want)
			}
			if fetcher.calls != c.fetched {
				t.Errorf("取源码的次数：%d，want %d", fetcher.calls, c.fetched)
			}
			if s := actionsStepAt(t, doc, 0); s.Outcome != "failure" || s.ExitCode != nil || s.StartedAt == nil || s.CompletedAt == nil {
				t.Errorf("没起进程的失败步骤：%+v", s)
			}
			if s := actionsStepAt(t, doc, 1); s.Conclusion != "skipped" || h.exists("ran.txt") {
				t.Errorf("检出失败后后面的步骤不跑：%+v", s)
			}
		})
	}
	// 控制面出错 / 不可达：基础设施问题，任务走 /fail
	for _, err := range []error{Infra("控制面取源码出错（HTTP 503 storage_error）"), Infra("控制面不可达，取不到源码：connection refused")} {
		h := newActionsHarness(t, actionsBasePath(t, "bash"))
		h.source = &fakeSource{err: err}
		_, runErr := h.run(context.Background(), actionsBashPayload([]any{map[string]any{"uses": "actions/checkout@v4"}}, withSource(nil, availableSource)))
		var f *Failure
		if !errors.As(runErr, &f) || !f.IsInfra {
			t.Errorf("控制面出错应是基础设施失败：%v", runErr)
		}
	}
}

// with 的问题在用到它的那一步如实报告（预检只拦得住字面值）
func TestActionsCheckoutInputProblems(t *testing.T) {
	skipWithoutBash(t)
	cases := []struct {
		what string
		with map[string]any
		want string
	}{
		{"别的仓库", map[string]any{"repository": "other/repo"},
			"unsupported: steps[1].with.repository（只能检出触发本任务的仓库 acme/app；别的仓库工位访问不到）"},
		{"path 越界", map[string]any{"path": "../x"}, "steps[1].with.path：必须是任务目录内的相对路径（不越界、不用反斜杠）：../x"},
		{"path 是绝对路径", map[string]any{"path": "/etc"}, "steps[1].with.path：必须是任务目录内的相对路径（不越界、不用反斜杠）：/etc"},
		{"path 是 Runner 的目录", map[string]any{"path": ".ohpcd-ci/steps"}, "steps[1].with.path：不能检出到 Runner 的目录里：.ohpcd-ci/steps"},
		{"path 是 Runner 目录的大小写变体", map[string]any{"path": ".OHPCD-CI"}, "steps[1].with.path：不能检出到 Runner 的目录里：.OHPCD-CI"},
		{"fetch-depth 是表达式", map[string]any{"fetch-depth": "${{ fromJSON('0') }}"},
			"unsupported: steps[1].with.fetch-depth（源码是控制面给的快照，没有提交历史：fetch-depth 只接受 1 或不写）"},
		{"sparse-checkout 是表达式", map[string]any{"sparse-checkout": "${{ 'src' }}"},
			"unsupported: steps[1].with.sparse-checkout（源码是控制面给的完整快照，不做稀疏检出）"},
		{"path 里的表达式求出来越界", map[string]any{"path": "${{ '../' }}x"}, "steps[1].with.path：必须是任务目录内的相对路径（不越界、不用反斜杠）：../x"},
		{"with 求值失败", map[string]any{"ref": "${{ fromJSON('x') }}"}, "steps[1].with.ref 求值失败："},
	}
	for _, c := range cases {
		t.Run(c.what, func(t *testing.T) {
			h := newActionsHarness(t, actionsBasePath(t, "bash"))
			src := &fakeSource{data: buildTarGz(t, tgzEntry{name: "f", body: "f\n"})}
			h.source = src
			out := h.mustRun(actionsBashPayload([]any{map[string]any{"uses": "actions/checkout@v4", "with": c.with}}, withSource(nil, availableSource)))
			if out.Conclusion != "failure" || src.calls != 0 {
				t.Errorf("不该去取源码：conclusion=%s 取了 %d 次", out.Conclusion, src.calls)
			}
			if got := stepError(t, actionsDocOf(t, out), 0); !strings.HasPrefix(got, c.want) {
				t.Errorf("失败说明：\n got %q\nwant %q", got, c.want)
			}
		})
	}
	if runtime.GOOS == "windows" {
		return // Windows 上建符号链接要特权：这一条只在类 Unix 上验
	}
	h := newActionsHarness(t, "")
	if err := os.Symlink(t.TempDir(), h.hostPath("link")); err != nil {
		t.Skip(err)
	}
	h.source = &fakeSource{data: buildTarGz(t, tgzEntry{name: "f", body: "f\n"})}
	out := h.mustRun(actionsBashPayload([]any{map[string]any{"uses": "actions/checkout@v4", "with": map[string]any{"path": "link/x"}}}, withSource(nil, availableSource)))
	if got := stepError(t, actionsDocOf(t, out), 0); !strings.Contains(got, "steps[1].with.path：路径里有符号链接") {
		t.Errorf("不借作业建的链接去任务目录之外：%s", got)
	}
}

// 源码包是不可信的：越界 / 链接 / 特殊文件 / 盖 Runner 的目录 / 不是压缩包 —— 这一步失败，任务目录外什么也不写
func TestActionsCheckoutRejectsBadArchive(t *testing.T) {
	skipWithoutBash(t)
	cases := []struct {
		what string
		data []byte
		want string
	}{
		{"越界的路径", buildTarGz(t, tgzEntry{name: "ok.txt", body: "ok\n"}, tgzEntry{name: "../escape.txt", body: "x\n"}), "控制面给的源码包有问题：压缩包里有不合法的路径"},
		{"绝对路径", buildTarGz(t, tgzEntry{name: "/etc/ohpcd-escape", body: "x\n"}), "控制面给的源码包有问题：压缩包里有不合法的路径"},
		{"指向外面的符号链接", buildTarGz(t, tgzEntry{name: "link", typ: tar.TypeSymlink, link: "../../elsewhere"}), "控制面给的源码包有问题："},
		{"套一层的符号链接", buildTarGz(t, tgzEntry{name: "a", typ: tar.TypeSymlink, link: ".."}, tgzEntry{name: "a/escape", body: "x\n"}), "控制面给的源码包有问题："},
		{"硬链接", buildTarGz(t, tgzEntry{name: "hl", typ: tar.TypeLink, link: "../../etc/passwd"}), "控制面给的源码包有问题："},
		{"设备文件", buildTarGz(t, tgzEntry{name: "dev/zero", typ: tar.TypeChar}), "控制面给的源码包有问题："},
		{"盖 Runner 的目录", buildTarGz(t, tgzEntry{name: ".ohpcd-ci/steps/01.sh", body: "pwn\n"}), "控制面给的源码包有问题："},
		{"Runner 目录的大小写变体", buildTarGz(t, tgzEntry{name: ".Ohpcd-Ci/x", body: "pwn\n"}), "控制面给的源码包有问题："},
		{"setuid 位", buildTarGz(t, tgzEntry{name: "suid", body: "x\n", mode: 0o4755}), ""},
		{"不是 gzip", []byte("<html>not an archive</html>"), "控制面给的源码包有问题：不是合法的 gzip 压缩包"},
		{"空包", buildTarGz(t), "控制面给的源码包有问题：压缩包是空的"},
		{"截断的包", buildTarGz(t, tgzEntry{name: "a", body: strings.Repeat("x", 100000)})[:200], "控制面给的源码包有问题："},
	}
	for _, c := range cases {
		t.Run(c.what, func(t *testing.T) {
			h := newActionsHarness(t, actionsBasePath(t, "bash"))
			h.source = &fakeSource{data: c.data}
			out := h.mustRun(actionsBashPayload([]any{
				map[string]any{"uses": "actions/checkout@v4"},
				map[string]any{"run": "touch ran.txt"},
			}, withSource(nil, availableSource)))
			doc := actionsDocOf(t, out)
			got := stepError(t, doc, 0)
			if c.want == "" {
				// 权限位整理：setuid 去掉，执行位保留（Windows 上没有执行位）
				st, err := os.Stat(h.hostPath("suid"))
				if out.Conclusion != "success" || err != nil || st.Mode().Perm()&0o4000 != 0 || runtime.GOOS != "windows" && st.Mode().Perm()&0o100 == 0 {
					t.Errorf("权限位应整理成 0755：%s %v %v", out.Conclusion, err, st)
				}
				return
			}
			if out.Conclusion != "failure" || !strings.HasPrefix(got, c.want) {
				t.Errorf("应当带着原因失败：conclusion=%s error=%q（应以前缀 %q 开头）", out.Conclusion, got, c.want)
			}
			if h.exists("ok.txt") || h.exists("ran.txt") {
				t.Error("解了一半的东西应撤掉，后面的步骤不跑")
			}
			entries, err := os.ReadDir(filepath.Dir(h.dir.Host))
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				if e.Name() == "escape.txt" || e.Name() == "ohpcd-escape" || e.Name() == "etc" {
					t.Errorf("任务目录之外被写入了：%s", e.Name())
				}
			}
			if runtime.GOOS != "windows" {
				if st, err := os.Lstat(h.hostPath("link")); err == nil && st.Mode()&os.ModeSymlink != 0 {
					t.Error("指向外面的符号链接不该被建出来")
				}
			}
		})
	}
}

/* ───────── 本地复合动作 ───────── */

const helloManifest = `name: Hello
description: greets someone
inputs:
  who:
    description: who to greet
    default: world
  greeting:
    description: the greeting
    default: Hello
outputs:
  message:
    description: what was said
    value: ${{ steps.say.outputs.message }}
  seen:
    description: what the steps saw
    value: ${{ steps.ctx.outputs.seen }}
  expr:
    description: what the expression context saw
    value: ${{ steps.ctx.outputs.expr }}
  pathok:
    description: GITHUB_ACTION_PATH equals github.action_path
    value: ${{ steps.ctx.outputs.pathok }}
  action:
    description: GITHUB_ACTION of the inner step
    value: ${{ steps.ctx.outputs.action }}
  arepo:
    description: github.action_repository of a local action is null
    value: ${{ steps.ctx.outputs.arepo }}
  outersteps:
    description: the outer steps context is not visible inside
    value: ${{ steps.ctx.outputs.outersteps }}
  status:
    description: action_status seen by the last step
    value: ${{ steps.last.outputs.status }}
runs:
  using: composite
  env:
    FROM_RUNS: runs
  steps:
    - run: printf 'message=hi %s %s\n' "${{ inputs.greeting }}" "${{ inputs.who }}" >> "$GITHUB_OUTPUT"
      id: say
      shell: bash
    - run: |
        printf 'seen=%s\n' "$FROM_RUNS|$FROM_STEP|$FROM_INNER|$JOB" >> "$GITHUB_OUTPUT"
        printf 'expr=%s\n' "${{ env.FROM_RUNS }}|${{ env.FROM_STEP }}|${{ env.FROM_INNER }}|${{ env.JOB }}" >> "$GITHUB_OUTPUT"
        test -f "$GITHUB_ACTION_PATH/action.yml" && test "$GITHUB_ACTION_PATH" = "${{ github.action_path }}" && echo 'pathok=ok' >> "$GITHUB_OUTPUT"
        printf 'action=%s\n' "$GITHUB_ACTION" >> "$GITHUB_OUTPUT"
        printf 'arepo=%s\n' "${{ github.action_repository }}" >> "$GITHUB_OUTPUT"
        printf 'outersteps=%s\n' "${{ steps.checkout.outputs.sha }}" >> "$GITHUB_OUTPUT"
      id: ctx
      shell: bash
      env:
        FROM_INNER: inner
    - run: printf 'status=%s\n' "${{ github.action_status }}" >> "$GITHUB_OUTPUT"
      id: last
      shell: bash
`

func TestLocalCompositeAction(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	writeTree(t, h, map[string]string{".github/actions/hello/action.yml": helloManifest})
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"run": "printf 'sha=outer\\n' >> \"$GITHUB_OUTPUT\"", "id": "checkout"}, // 外层 steps 里有它；复合动作里的 steps 是另一个作用域
		map[string]any{"uses": "${{ './.github/actions/hello' }}", "id": "act",
			"with": map[string]any{"who": "${{ inputs.name || 'ci' }}"},
			"env":  map[string]any{"FROM_STEP": "step"}},
		map[string]any{"run": "printf 'message=[%s]\nseen=[%s]\nexpr=[%s]\npathok=[%s]\naction=[%s]\narepo=[%s]\noutersteps=[%s]\nstatus=[%s]\n' \"${{ steps.act.outputs.message }}\" \"${{ steps.act.outputs.seen }}\" \"${{ steps.act.outputs.expr }}\" \"${{ steps.act.outputs.pathok }}\" \"${{ steps.act.outputs.action }}\" \"${{ steps.act.outputs.arepo }}\" \"${{ steps.act.outputs.outersteps }}\" \"${{ steps.act.outputs.status }}\" > out.txt\n" +
			"printf 'env-after=%s\n' \"${{ env.FROM_RUNS }}${{ env.FROM_STEP }}\" >> out.txt"},
	}, map[string]any{"env": map[string]any{"JOB": "j"}}))
	doc := actionsDocOf(t, out)
	if out.Conclusion != "success" || stepError(t, doc, 1) != "" {
		t.Fatalf("复合动作没跑成：%s %+v", out.Conclusion, doc.Steps)
	}
	step := actionsStepAt(t, doc, 1)
	if step.Name != "Run ./.github/actions/hello" || step.ID == nil || *step.ID != "act" || step.ExitCode == nil || *step.ExitCode != 0 || step.StartedAt == nil {
		t.Errorf("这一步的记录不对：%+v", step)
	}
	want := "message=[hi Hello ci]\nseen=[runs|step|inner|j]\nexpr=[runs|step|inner|j]\npathok=[ok]\naction=[ctx]\narepo=[]\noutersteps=[]\nstatus=[success]\nenv-after=\n"
	if got := string(h.file("out.txt")); got != want {
		t.Errorf("输入 / 输出 / env / action_path / steps 作用域不对：\n got %q\nwant %q", got, want)
	}
	// 日志：动作头（with 只列给的输入、env 的值遮掉；两段都顶格，同 actions/runner 的 Handler.cs）在前，
	// 子步骤各自有自己的脚本头（shell 一行写名字加参数写法，同 ScriptHandler.cs）
	recs, _ := readJobLog(t, out.JobLog)
	log := logDataOf(t, recs, 2, streamOut)
	for _, want := range []string{
		"##[group]Run ./.github/actions/hello\nwith:\n  who: ci\nenv:\n  FROM_STEP: ***\n##[endgroup]\n",
		"shell: bash --noprofile --norc -e -o pipefail {0}\n",
		"env:\n  FROM_INNER: ***\n##[endgroup]\n",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("日志里缺 %q：\n%s", want, log)
		}
	}
	if strings.Contains(log, "runs\n") || strings.Contains(log, "FROM_RUNS: runs") {
		t.Errorf("env 的值不该写进日志：\n%s", log)
	}

	// 没给 with：全用默认值；给了没声明的输入：提醒一句，不影响运行
	h = newActionsHarness(t, actionsBasePath(t, "bash"))
	writeTree(t, h, map[string]string{".github/actions/hello/action.yml": helloManifest})
	out = h.mustRun(actionsBashPayload([]any{
		map[string]any{"uses": "./.github/actions/hello", "id": "act", "with": map[string]any{"nope": "1"}},
		map[string]any{"run": "printf 'message=%s\n' \"${{ steps.act.outputs.message }}\" > out.txt"},
	}, nil))
	step = actionsStepAt(t, actionsDocOf(t, out), 0)
	if out.Conclusion != "success" || string(h.file("out.txt")) != "message=hi Hello world\n" {
		t.Errorf("默认值没生效：%s %q %+v", out.Conclusion, h.file("out.txt"), step)
	}
	if !reflect.DeepEqual(step.Notes, []string{"Unexpected input(s) 'nope', valid inputs are [who, greeting]"}) {
		t.Errorf("没声明的输入应提醒：%v", step.Notes)
	}
}

// 嵌套：本地复合动作里再 uses 本地的（./ 与 $/ 都相对工作目录）；失败后的 action_status、outputs、continue-on-error
func TestCompositeActionNestingAndFailure(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	writeTree(t, h, map[string]string{
		".github/actions/outer/action.yml": `name: Outer
outputs:
  inner:
    description: from the inner action
    value: ${{ steps.inner.outputs.r }}
  done:
    description: did the last step run
    value: ${{ steps.last.outputs.done }}
runs:
  using: composite
  steps:
    - uses: $/.github/actions/inner
      id: inner
    - uses: ./.github/actions/fail
      id: boom
      continue-on-error: true
    - run: exit 7
      shell: bash
    - run: printf 'done=%s\n' "${{ github.action_status }}" >> "$GITHUB_OUTPUT"
      id: last
      if: always()
      shell: bash
    - run: echo never >> "$GITHUB_OUTPUT"
      shell: bash
`,
		".github/actions/inner/action.yml": `name: Inner
outputs:
  r:
    description: result
    value: ${{ steps.say.outputs.r }}
runs:
  using: composite
  steps:
    - run: printf 'r=inner-ok\n' >> "$GITHUB_OUTPUT"
      id: say
      shell: bash
`,
		".github/actions/fail/action.yml": `name: Fail
runs:
  using: composite
  steps:
    - run: exit 1
      shell: bash
`,
	})
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"uses": "./.github/actions/outer", "id": "act"},
		map[string]any{"run": "echo after >> out.txt"},
		map[string]any{"run": "printf 'inner=%s done=%s\n' \"${{ steps.act.outputs.inner }}\" \"${{ steps.act.outputs.done }}\" >> out.txt", "if": "always()"},
	}, nil))
	doc := actionsDocOf(t, out)
	step := actionsStepAt(t, doc, 0)
	// 子步骤 exit 7 失败：后面的子步骤照常求 if（action_status 是 failure）；outputs 在全部子步骤之后求，失败也求
	if out.Conclusion != "failure" || step.Outcome != "failure" || step.Conclusion != "failure" || step.ExitCode == nil || *step.ExitCode != 7 {
		t.Fatalf("应当是这一步失败、作业失败：%s %+v", out.Conclusion, step)
	}
	// 失败说明指的是真正失败的那个子步骤，不是被 continue-on-error 接住的那个
	want := "动作 ./.github/actions/outer 的子步骤 3（Run exit 7）：以退出码 7 失败"
	if step.Error != want {
		t.Errorf("失败说明：\n got %q\nwant %q", step.Error, want)
	}
	if got := string(h.file("out.txt")); got != "inner=inner-ok done=failure\n" {
		t.Errorf("嵌套动作的输出 / 失败后的 action_status 不对：%q", got)
	}
	if s := actionsStepAt(t, doc, 1); s.Conclusion != "skipped" {
		t.Errorf("复合动作失败后，后面的步骤不跑：%+v", s)
	}

	// 复合动作里的子步骤带 continue-on-error：不算失败
	h = newActionsHarness(t, actionsBasePath(t, "bash"))
	writeTree(t, h, map[string]string{
		"act/action.yml": `name: Keep going
outputs:
  r:
    description: result
    value: ${{ steps.say.outputs.r }}
runs:
  using: composite
  steps:
    - run: exit 1
      shell: bash
      continue-on-error: true
    - run: printf 'r=%s\n' "${{ github.action_status }}" >> "$GITHUB_OUTPUT"
      id: say
      shell: bash
`,
	})
	out = h.mustRun(actionsBashPayload([]any{
		map[string]any{"uses": "./act", "id": "act"},
		map[string]any{"run": "printf 'r=%s\n' \"${{ steps.act.outputs.r }}\" > out.txt"},
	}, nil))
	if out.Conclusion != "success" || string(h.file("out.txt")) != "r=success\n" {
		t.Errorf("continue-on-error 的子步骤不算失败：%s %q %+v", out.Conclusion, h.file("out.txt"), actionsDocOf(t, out).Steps)
	}
}

// 子步骤的 if 求值出错：这个子步骤记为失败，后面的子步骤不再执行；outputs 仍然求
func TestCompositeActionConditionError(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	writeTree(t, h, map[string]string{"act/action.yml": `name: Bad condition
outputs:
  r:
    description: result
    value: computed-anyway
runs:
  using: composite
  steps:
    - run: echo first >> out.txt
      shell: bash
    - run: echo second >> out.txt
      if: ${{ fromJSON('x') }}
      shell: bash
    - run: echo third >> out.txt
      if: always()
      shell: bash
`})
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"uses": "./act", "id": "act"},
		map[string]any{"run": "printf 'r=%s\n' \"${{ steps.act.outputs.r }}\" > after.txt", "if": "always()"},
	}, nil))
	step := actionsStepAt(t, actionsDocOf(t, out), 0)
	if out.Conclusion != "failure" || !strings.HasPrefix(step.Error, "动作 ./act 的子步骤 2（Run echo second >> out.txt）：steps[1]（./act 的 steps[1]）.if 求值失败") {
		t.Errorf("应当说明是哪个子步骤、为什么：%s %q", out.Conclusion, step.Error)
	}
	if string(h.file("out.txt")) != "first\n" {
		t.Errorf("出错之后的子步骤不该执行：%q", h.file("out.txt"))
	}
	if string(h.file("after.txt")) != "r=computed-anyway\n" {
		t.Errorf("outputs 在子步骤出错后也要求出来：%q", h.file("after.txt"))
	}
}

// outputs 求值失败：这一步失败，说明里带上之前哪一步失败了
func TestCompositeActionOutputsFailure(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	writeTree(t, h, map[string]string{"act/action.yml": `name: Bad output
outputs:
  r:
    description: result
    value: ${{ steps.nope.outputs.
runs:
  using: composite
  steps:
    - run: exit 1
      shell: bash
`})
	out := h.mustRun(actionsBashPayload([]any{map[string]any{"uses": "./act"}}, nil))
	step := actionsStepAt(t, actionsDocOf(t, out), 0)
	if out.Conclusion != "failure" || !strings.Contains(step.Error, "以退出码 1 失败；动作 ./act：outputs.r 求值失败") {
		t.Errorf("两个问题都该说明：%s %q", out.Conclusion, step.Error)
	}
}

// 本地动作的各种问题：目录不在、清单不合规、本地 JS 动作、uses / with 求值出来不对、互相引用成环
func TestLocalActionProblems(t *testing.T) {
	skipWithoutBash(t)
	cases := []struct {
		what string
		tree map[string]string
		step map[string]any
		want string
	}{
		{"目录不存在", map[string]string{".github/keep": ""}, map[string]any{"uses": "./.github/actions/nope"},
			"动作 ./.github/actions/nope：动作目录 .github/actions/nope 不存在：本地动作要在仓库里带上 action.yml"},
		{"是个文件", map[string]string{"act": "x"}, map[string]any{"uses": "./act"},
			"动作 ./act：动作目录 act 不是目录：本地动作要放在一个目录里"},
		{"目录里没有 action.yml", map[string]string{"act/README.md": "x"}, map[string]any{"uses": "./act"},
			"动作 ./act：动作目录里没有 action.yml"},
		{"清单不是 YAML", map[string]string{"act/action.yml": "runs: [\n"}, map[string]any{"uses": "./act"},
			"动作 ./act：action.yml 第 1 行："},
		{"清单太大", map[string]string{"act/action.yml": strings.Repeat("# x\n", 300000)}, map[string]any{"uses": "./act"},
			"动作 ./act：action.yml 超过"},
		{"不认识的 using", map[string]string{"act/action.yml": "runs:\n  using: python\n  main: x.py\n"}, map[string]any{"uses": "./act"},
			"动作 ./act：action.yml：'using: python' is not supported, use 'docker', 'node12', 'node16', 'node20' or 'node24' instead."},
		{"本地的 JS 动作", map[string]string{"act/action.yml": "runs:\n  using: node20\n  main: index.js\n"}, map[string]any{"uses": "./act"},
			"unsupported: steps[1].uses（本地的 JS 动作 ./act 不支持：本地动作只支持 runs.using: composite）"},
		{"$ 路径不存在", map[string]string{"act/action.yml": "runs:\n  using: composite\n  steps:\n    - run: exit 0\n      shell: bash\n"}, map[string]any{"uses": "$/nope"},
			"动作 $/nope：动作目录 nope 不存在"},
		{"uses 求值出来写错", map[string]string{"act/keep": ""}, map[string]any{"uses": "${{ 'owner/repo' }}"},
			"steps[1].uses：远端动作要写成 owner/repo[/路径]@ref（@ 后面是版本）：owner/repo"},
		{"uses 求值失败", map[string]string{"act/keep": ""}, map[string]any{"uses": "${{ fromJSON('x') }}"},
			"steps[1].uses 求值失败："},
		{"with 求值失败", map[string]string{"act/action.yml": "runs:\n  using: composite\n  steps:\n    - run: exit 0\n      shell: bash\n"},
			map[string]any{"uses": "./act", "with": map[string]any{"a": "${{ fromJSON('x') }}"}}, "steps[1].with.a 求值失败："},
		{"互相引用成环", map[string]string{"act/action.yml": "runs:\n  using: composite\n  steps:\n    - uses: ./act\n"}, map[string]any{"uses": "./act"},
			"（动作的嵌套超过 10 层：./act）"},
	}
	for _, c := range cases {
		t.Run(c.what, func(t *testing.T) {
			h := newActionsHarness(t, actionsBasePath(t, "bash"))
			writeTree(t, h, c.tree)
			out := h.mustRun(actionsBashPayload([]any{c.step, map[string]any{"run": "touch ran.txt"}}, nil))
			doc := actionsDocOf(t, out)
			got := stepError(t, doc, 0)
			if out.Conclusion != "failure" || !strings.Contains(got, c.want) {
				t.Errorf("应当带着原因失败：%s %q（应含 %q）", out.Conclusion, got, c.want)
			}
			if s := actionsStepAt(t, doc, 0); s.Outcome != "failure" || s.ExitCode != nil || s.StartedAt == nil {
				t.Errorf("没起进程的失败步骤：%+v", s)
			}
			if h.exists("ran.txt") {
				t.Error("这一步失败后后面的步骤不跑")
			}
		})
	}
	if runtime.GOOS == "windows" {
		return // Windows 上建符号链接要特权：这一条只在类 Unix 上验
	}
	h := newActionsHarness(t, "")
	writeTree(t, h, map[string]string{"act/keep": ""})
	if err := os.Remove(h.hostPath("act/keep")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(t.TempDir(), "elsewhere.yml"), h.hostPath("act/action.yml")); err != nil {
		t.Skip(err)
	}
	out := h.mustRun(actionsBashPayload([]any{map[string]any{"uses": "./act"}}, nil))
	if got := stepError(t, actionsDocOf(t, out), 0); !strings.Contains(got, "动作 ./act：act/action.yml 指向了任务目录之外") {
		t.Errorf("清单是符号链接时不读：%s", got)
	}
}

/* ───────── 远端动作 ───────── */

func TestRemoteActions(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	actSHA, otherSHA := usesTestSHA, "abcdefabcdefabcdefabcdefabcdefabcdefabcd"
	remoteComposite := `name: Remote
inputs:
  who:
    default: world
  api-token:
    description: looks like a secret
outputs:
  msg:
    description: result
    value: ${{ steps.say.outputs.msg }}
  repo:
    description: github.action_repository / action_ref seen by a remote composite
    value: ${{ steps.say.outputs.repo }}
runs:
  using: composite
  steps:
    - uses: $/inner
      id: inner
    - run: |
        printf 'msg=%s/%s/%s\n' "${{ inputs.who }}" "${{ steps.inner.outputs.r }}" "$(test -f "$GITHUB_ACTION_PATH/action.yml" && echo yes || echo no)" >> "$GITHUB_OUTPUT"
        printf 'repo=%s@%s\n' "${{ github.action_repository }}" "${{ github.action_ref }}" >> "$GITHUB_OUTPUT"
      id: say
      shell: bash
`
	innerComposite := `name: Inner
outputs:
  r:
    description: result
    value: ${{ steps.say.outputs.r }}
runs:
  using: composite
  steps:
    - run: printf 'r=%s\n' "${{ runner.os }}" >> "$GITHUB_OUTPUT"
      id: say
      shell: bash
`
	setupComposite := `name: Setup
outputs:
  r:
    description: result
    value: ${{ steps.s.outputs.r }}
runs:
  using: composite
  steps:
    - run: printf 'r=setup\n' >> "$GITHUB_OUTPUT"
      id: s
      shell: bash
`
	archives := map[string][]byte{
		"acme/act@" + actSHA: repoArchive(t, "act-"+actSHA, map[string]string{
			"action.yml": remoteComposite, "inner/action.yml": innerComposite, "tools/setup/action.yml": setupComposite}),
		"acme/docker-act@" + otherSHA: repoArchive(t, "docker-act", map[string]string{
			"action.yml": "runs:\n  using: docker\n  image: alpine:3.8\n"}),
	}
	dl := &fakeDownload{serve: func(rawURL string) ([]byte, error) {
		for key, data := range archives {
			if strings.HasSuffix(rawURL, strings.Replace(key, "@", "/tar.gz/", 1)) {
				return data, nil
			}
		}
		return nil, Fail("找不到这个动作（HTTP 404）：" + rawURL)
	}}
	h.download = dl.fetch
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"uses": "acme/act@" + actSHA, "id": "a", "with": map[string]any{"who": "ci", "api-token": "s3cr3t"}},
		map[string]any{"uses": "acme/act@" + strings.ToUpper(actSHA), "id": "b"},
		map[string]any{"uses": "acme/act/tools/setup@" + actSHA, "id": "c"},
		map[string]any{"uses": "acme/act/nope@" + actSHA, "id": "d"},
		map[string]any{"uses": "acme/docker-act@" + otherSHA, "if": "always()"}, // 上一步失败后，写了 always() 的才会跑
		map[string]any{"uses": "acme/gone@" + actSHA, "if": "always()"},
		map[string]any{"run": "printf 'a=[%s] b=[%s] c=[%s] d=[%s] repo=[%s]\n' \"${{ steps.a.outputs.msg }}\" \"${{ steps.b.outputs.msg }}\" \"${{ steps.c.outputs.r }}\" \"${{ steps.d.outputs.x }}\" \"${{ steps.a.outputs.repo }}\" > out.txt", "if": "always()"},
	}, nil))
	doc := actionsDocOf(t, out)
	if out.Conclusion != "failure" {
		t.Fatalf("后面的几个远端动作应当失败：%s", out.Conclusion)
	}
	osName := runnerOSOf()
	want := "a=[ci/" + osName + "/yes] b=[world/" + osName + "/yes] c=[setup] d=[] repo=[acme/act@" + actSHA + "]\n"
	if got := string(h.file("out.txt")); got != want {
		t.Errorf("输出不对：\n got %q\nwant %q", got, want)
	}
	if s := actionsStepAt(t, doc, 0); s.Name != "Run acme/act@"+actSHA || s.Error != "" || s.ExitCode == nil || *s.ExitCode != 0 {
		t.Errorf("远端复合动作这一步不对：%+v", s)
	}
	if s := actionsStepAt(t, doc, 3); s.Error != "动作 acme/act/nope@"+actSHA+"：动作仓库里没有目录 nope" {
		t.Errorf("子目录不存在：%+v", s)
	}
	if s := actionsStepAt(t, doc, 4); s.Error != "unsupported: steps[5].uses（动作 acme/docker-act@"+otherSHA+" 是 Docker 动作，需要 Docker，这台工位不支持）" {
		t.Errorf("Docker 动作：%+v", s)
	}
	if s := actionsStepAt(t, doc, 5); s.Error != "动作 acme/gone@"+actSHA+"：找不到这个动作（HTTP 404）：https://codeload.github.com/acme/gone/tar.gz/"+actSHA {
		t.Errorf("404：%+v", s)
	}
	// 每个仓库每个版本只下载一次：地址按 PROTOCOL §3.13 的规则拼，提交号写成小写
	wantURLs := []string{
		"https://codeload.github.com/acme/act/tar.gz/" + actSHA,
		"https://codeload.github.com/acme/docker-act/tar.gz/" + otherSHA,
		"https://codeload.github.com/acme/gone/tar.gz/" + actSHA,
	}
	if !reflect.DeepEqual(dl.urls, wantURLs) {
		t.Errorf("下载地址：%v", dl.urls)
	}
	// 解到了 .ohpcd-ci/_actions/<owner>/<repo>/<ref>（同 actions/runner 的布局）
	for _, rel := range []string{".ohpcd-ci/_actions/acme/act/" + actSHA + "/action.yml", ".ohpcd-ci/_actions/acme/act/" + actSHA + "/tools/setup/action.yml"} {
		if !h.exists(rel) {
			t.Errorf("动作应解到 %s", rel)
		}
	}
	// 日志：下载说明 + 动作头（输入里名字像密钥的值遮掉）
	recs, _ := readJobLog(t, out.JobLog)
	if log := logDataOf(t, recs, 1, streamOut); !strings.HasPrefix(log, "Download action repository 'acme/act@"+actSHA+"' (SHA:"+actSHA+")\n") ||
		!strings.Contains(log, "##[group]Run acme/act@"+actSHA+"\nwith:\n  api-token: ***\n  who: ci\n") || strings.Contains(log, "s3cr3t") {
		t.Errorf("日志里应有下载说明与动作头，且不漏密钥样的输入：\n%s", log)
	}
	if log := logDataOf(t, recs, 2, streamOut); strings.Contains(log, "Download action repository") || !strings.Contains(log, "##[group]Run acme/act@"+strings.ToUpper(actSHA)+"\n##[endgroup]\n") {
		t.Errorf("同一个动作第二次用不该再下载；折叠组用 uses 的原样写法：\n%s", log)
	}
}

func TestRemoteActionChannels(t *testing.T) {
	skipWithoutBash(t)
	// 没有下载通道：这一步失败并说明
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	out := h.mustRun(actionsBashPayload([]any{map[string]any{"uses": "acme/act@" + usesTestSHA}}, nil))
	if out.Conclusion != "failure" || stepError(t, actionsDocOf(t, out), 0) !=
		"动作 acme/act@"+usesTestSHA+"：这台工位没有接通下载动作的通道（Runner 没有注入 DownloadArchive），用不了远端动作" {
		t.Errorf("没有下载通道：%s %+v", out.Conclusion, actionsDocOf(t, out).Steps)
	}
	ok := repoArchive(t, "act", map[string]string{"action.yml": "runs:\n  using: composite\n  steps:\n    - run: exit 0\n      shell: bash\n"})
	// 下载包有问题：这一步失败；工位自己的问题：基础设施失败
	cases := []struct {
		what string
		dl   *fakeDownload
		want string
	}{
		{"不是压缩包", &fakeDownload{serve: func(string) ([]byte, error) { return []byte("<html>"), nil }}, "不是合法的 gzip 压缩包"},
		{"包里越界", &fakeDownload{serve: func(string) ([]byte, error) { return buildTarGz(t, tgzEntry{name: "../x", body: "x"}), nil }}, "压缩包里有不合法的路径"},
		{"包里没有动作", &fakeDownload{serve: func(string) ([]byte, error) { return repoArchive(t, "act", map[string]string{"README.md": "x"}), nil }}, "动作目录里没有 action.yml"},
		{"工位出错", &fakeDownload{serve: func(string) ([]byte, error) { return nil, Infra("下载动作返回 HTTP 500") }}, ""},
		{"调用方取消", &fakeDownload{serve: func(string) ([]byte, error) { return nil, context.Canceled }}, ""},
	}
	for _, c := range cases {
		h := newActionsHarness(t, actionsBasePath(t, "bash"))
		h.download = c.dl.fetch
		out, runErr := h.run(context.Background(), actionsBashPayload([]any{map[string]any{"uses": "acme/act@" + usesTestSHA}}, nil))
		if c.want == "" {
			if runErr == nil {
				t.Errorf("%s：应当中止任务：%+v", c.what, out)
			}
			continue
		}
		if runErr != nil || out.Conclusion != "failure" || !strings.Contains(stepError(t, actionsDocOf(t, out), 0), "动作 acme/act@"+usesTestSHA+"：") ||
			!strings.Contains(stepError(t, actionsDocOf(t, out), 0), c.want) {
			t.Errorf("%s：%v %+v", c.what, runErr, out)
		}
	}
	// 自定义站点：地址按 <站点>/api/v3/repos/<o>/<r>/tarball/<ref>
	h = newActionsHarness(t, actionsBasePath(t, "bash"))
	dl := &fakeDownload{serve: func(string) ([]byte, error) { return ok, nil }}
	h.download = dl.fetch
	out = h.mustRun(actionsBashPayload([]any{map[string]any{"uses": "acme/act@" + usesTestSHA}}, map[string]any{"actions_base_url": "https://ghe.example.com/sub/"}))
	if out.Conclusion != "success" || !reflect.DeepEqual(dl.urls, []string{"https://ghe.example.com/sub/api/v3/repos/acme/act/tarball/" + usesTestSHA}) {
		t.Errorf("自定义站点：%s %v %+v", out.Conclusion, dl.urls, actionsDocOf(t, out).Steps)
	}
}

// 分支 / 标签：宿主上没有 git 就按原样下载，日志里说明没有钉到提交号（PATH 上找不到 git = 没有 git）
func TestRemoteActionBranchRef(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	t.Setenv("PATH", t.TempDir())
	dl := &fakeDownload{serve: func(string) ([]byte, error) {
		return repoArchive(t, "act-v1", map[string]string{"action.yml": "runs:\n  using: python\n"}), nil
	}}
	h.download = dl.fetch
	out := h.mustRun(actionsBashPayload([]any{map[string]any{"uses": "acme/act@v1"}}, nil))
	// 下载、解包都做了；清单不合规是之后的事
	if out.Conclusion != "failure" || !reflect.DeepEqual(dl.urls, []string{"https://codeload.github.com/acme/act/tar.gz/v1"}) ||
		!h.exists(".ohpcd-ci/_actions/acme/act/v1/action.yml") || !strings.Contains(stepError(t, actionsDocOf(t, out), 0), "'using: python' is not supported") {
		t.Fatalf("分支引用：%s %v %+v", out.Conclusion, dl.urls, actionsDocOf(t, out).Steps)
	}
	recs, _ := readJobLog(t, out.JobLog)
	// 只有一行下载说明（没解析成提交号的那一行），不会再多打一行 SHA:
	if log := logDataOf(t, recs, 1, streamOut); !strings.HasPrefix(log, "Download action repository 'acme/act@v1' (Commit:unknown; 宿主上没有 git, downloading the ref as written)\n") ||
		strings.Contains(log, "(SHA:") || strings.Count(log, "Download action repository") != 1 {
		t.Errorf("日志应说明没解析成提交号：\n%s", log)
	}
	if _, why := resolveActionRef(&Context{Dir: h.dir, Ctx: context.Background()}, usesRef{owner: "acme", repo: "act", ref: "v1"}, "https://github.com"); why != "宿主上没有 git" {
		t.Errorf("没有 git：%q", why)
	}
}

/* ───────── JS 动作 ───────── */

const jsManifest = "inputs:\n  who:\n    description: who to greet\nruns:\n  using: node20\n  main: index.js\n"

var jsIndex = "const fs = require('fs');\n" +
	"console.log('hello ' + process.env.INPUT_WHO + ' path=' + (process.env.GITHUB_ACTION_PATH ? 'set' : 'unset') + ' action=' + process.env.GITHUB_ACTION);\n" +
	"fs.appendFileSync(process.env.GITHUB_OUTPUT, 'n=42\\n');\n"

func TestJSAction(t *testing.T) {
	skipWithoutBash(t)
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("PATH 上没有 node")
	}
	h := newActionsHarness(t, actionsBasePath(t, "bash", "node"))
	dl := &fakeDownload{serve: func(string) ([]byte, error) {
		return repoArchive(t, "act", map[string]string{"action.yml": jsManifest, "index.js": jsIndex}), nil
	}}
	h.download = dl.fetch
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"uses": "acme/js-act@" + usesTestSHA, "id": "a", "with": map[string]any{"who": "ci"}, "env": map[string]any{"X": "y"}},
		map[string]any{"run": "printf 'n=%s\n' \"${{ steps.a.outputs.n }}\" > out.txt"},
	}, nil))
	step := actionsStepAt(t, actionsDocOf(t, out), 0)
	if out.Conclusion != "success" || step.Conclusion != "success" || step.Error != "" {
		t.Fatalf("JS 动作没跑成：%s %+v", out.Conclusion, step)
	}
	if !strings.Contains(actionsStr(step.StdoutTail), "hello ci path=set action=a") || string(h.file("out.txt")) != "n=42\n" {
		t.Errorf("输入 / GITHUB_ACTION_PATH / 输出不对：%q %q", actionsStr(step.StdoutTail), h.file("out.txt"))
	}
	recs, _ := readJobLog(t, out.JobLog)
	if log := logDataOf(t, recs, 1, streamOut); !strings.HasPrefix(log, "Download action repository 'acme/js-act@"+usesTestSHA+"' (SHA:"+usesTestSHA+")\n"+
		"Extracted the archive without its top-level directory act/\n"+
		"##[group]Run acme/js-act@"+usesTestSHA+"\nwith:\n  who: ci\nenv:\n  X: ***\n##[endgroup]\nhello ci path=set action=a\n") {
		t.Errorf("日志不对：\n%s", log)
	}
}

// 工位上没有 node：这一步失败并说明原因（不绕过沙箱去别处找 node）
func TestJSActionWithoutNode(t *testing.T) {
	skipWithoutBash(t)
	base := t.TempDir()
	if runtime.GOOS != "windows" {
		// 类 Unix 上 JS 动作经 sh 去起 node：PATH 上只留 sh，没有 node
		sh, err := exec.LookPath("sh")
		if err != nil {
			t.Skip("找不到 sh")
		}
		if err := os.Symlink(sh, filepath.Join(base, "sh")); err != nil {
			t.Skip(err)
		}
	}
	backend, err := isolation.New(filepath.Join(t.TempDir(), "work"), base, "auto", isolation.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	h := useActionsHarness(t, backend)
	h.windows = runtime.GOOS == "windows"
	dl := &fakeDownload{serve: func(string) ([]byte, error) {
		return repoArchive(t, "act", map[string]string{"action.yml": jsManifest, "index.js": jsIndex}), nil
	}}
	h.download = dl.fetch
	out := h.mustRun(actionsBashPayload([]any{map[string]any{"uses": "acme/js-act@" + usesTestSHA, "with": map[string]any{"who": "ci"}}}, nil))
	if out.Conclusion != "failure" ||
		!strings.Contains(stepError(t, actionsDocOf(t, out), 0), "找不到 node：JS 动作（using: node20）要用 node 运行，这台工位的 PATH 上没有") {
		t.Errorf("没有 node：%s %+v", out.Conclusion, actionsDocOf(t, out).Steps)
	}
}
