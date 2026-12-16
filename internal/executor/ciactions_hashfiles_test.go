// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

// hashFiles 的宿主实现（ciactions_hashfiles.go）与它在 ci.actions 里的接线（PROTOCOL §3.13「hashFiles」）的用例：
// 模式匹配、排序、.git 与符号链接、摘要算法（期望值是按算法另外算出来钉住的）、各位置能不能用、展示名打码、
// 步骤 if 的上下文不含 secrets、env 的第一层键区分大小写。

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

// hashFixture 是一组已知的文件（相对搜索根目录的路径 → 内容）。
var hashFixture = map[string]string{
	"a.txt":   "alpha\n",
	"b/b.txt": "bravo\n",
	"b/c.bin": "\x00\x01\x02\xff",
	"c.txt":   "",
}

// 期望的摘要：按算法（文件按相对路径的字节顺序排，每个文件内容的 SHA-256 依次喂给外层的 SHA-256）用另一段程序算出来。
const (
	hashAll       = "0e0743cd62b08b259ed22f43f686e18c523f140390a2465946d843d605ed5d2e" // a.txt b/b.txt b/c.bin c.txt
	hashTexts     = "9c17cab88922a56f61a96609aa001842cb27f049983b654054b14ca0c93c80c3" // *.txt
	hashBText     = "adbc8da05eca8b8911da155cf47d14baa02e9c906a2bba78d96a464edc727aaf" // b/b.txt
	hashBBin      = "11681e5e3cf543dff043e7563e8422c217213dfc15667140eac515c837f2faf7" // b/**
	hashDeepTexts = "ed5e408eb7085bb5e9b4b2925f4d773fc432ba0a9d53ef51868b60938a674bd9" // **/*.txt
	hashA         = "4bb706b95c7ea23f44bc5d035ad8841af479871295d2ae0c685d07174705c880" // a.txt
	hashC         = "5df6e0e2761359d30a8275058e299fcc0381534545f55cf43e41983f5d4c9456" // c.txt（空文件）
)

func writeHashFixture(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, body := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestHashFilesDirPatterns(t *testing.T) {
	root := t.TempDir()
	writeHashFixture(t, root, hashFixture)
	for _, c := range []struct {
		patterns []string
		want     string
		what     string
	}{
		{[]string{"**/*"}, hashAll, "** 匹配任意多层"},
		{[]string{"*.txt"}, hashTexts, "* 不跨目录"},
		{[]string{"b/*.txt"}, hashBText, "子目录里的文件"},
		{[]string{"b/**"}, hashBBin, "结尾的 ** 是零到多层"},
		{[]string{"**/*.txt"}, hashDeepTexts, "开头是 **"},
		{[]string{"**/b.txt"}, hashBText, "** 匹配零层"},
		{[]string{"{a,b}.txt"}, hashA, "{a,b}"},
		{[]string{"?.txt"}, hashTexts, "? 是一个字符"},
		{[]string{"a.t?t"}, hashA, ""},
		{[]string{"[ab].txt"}, hashA, "[abc]"},
		{[]string{"[!a].txt"}, hashC, "[!abc]"},
		{[]string{"[^a].txt"}, hashC, "[^abc] 与 [!abc] 相同"},
		{[]string{"./a.txt"}, hashA, "开头的 ./ 可以省略"},
		{[]string{"./*.txt"}, hashTexts, ""},
		{[]string{"./b/b.txt"}, hashBText, ""},
		{[]string{"a.txt", "b/*", "c.txt"}, hashAll, "多个模式取并集，再按路径排序"},
		{[]string{"a**.txt"}, hashA, "与别的字符同段的 ** 是普通的 *"},
		{[]string{"A.txt"}, "", "区分大小写"},
		{[]string{"nope/**"}, "", "没有匹配的文件"},
		{[]string{"/a.txt"}, "", "绝对路径不在根目录里"},
		{[]string{"../a.txt"}, "", "越出根目录的写法"},
		{[]string{""}, "", "空模式"},
	} {
		got, err := hashFilesDir(context.Background(), root, root, c.patterns, false)
		if err != nil || got != c.want {
			t.Errorf("%v（%s）= %q, %v；want %q", c.patterns, c.what, got, err, c.want)
		}
	}
	if got, err := hashFilesDir(context.Background(), root, root, nil, false); got != "" || err != nil {
		t.Errorf("没有模式：%q, %v", got, err)
	}
}

// 目录不算；不进入 .git（嵌套的也不进）和任务目录下 Runner 自己的 .ohpcd-ci；别的以点开头的目录、源码里嵌着的 .ohpcd-ci
// 与普通文件一样算。
func TestHashFilesDirSkipsGitDir(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{}
	for k, v := range hashFixture {
		files[k] = v
	}
	for _, extra := range []string{".git/HEAD", ".git/objects/ab", "d/.git/config", ".ohpcd-ci/steps/01.sh", ".ohpcd-ci/event.json",
		".github/workflows/ci.yml", "src/.ohpcd-ci/keep.txt"} {
		files[extra] = "x"
	}
	files[".github/workflows/ci.yml"] = "name: ci\n"
	files["src/.ohpcd-ci/keep.txt"] = "keep\n"
	writeHashFixture(t, root, files)
	// 在内的：已知文件 + .github/workflows/ci.yml + src/.ohpcd-ci/keep.txt；.git 与根下的 .ohpcd-ci 里的都不在
	const want = "c575406b191cf999c5c9a469e5573bc34c7807203e8cc67d756d9860778007bb"
	for _, follow := range []bool{false, true} {
		if got, err := hashFilesDir(context.Background(), root, root, []string{"**/*"}, follow); err != nil || got != want {
			t.Errorf("follow=%v：%q, %v；want %q", follow, got, err, want)
		}
	}
	// 搜索根目录不是任务目录时（检出到了子目录），Runner 的目录不在搜索范围里，这个判断不起作用
	sub := filepath.Join(root, "b")
	if got, err := hashFilesDir(context.Background(), sub, root, []string{"*"}, false); err != nil || got != hashBBin {
		t.Errorf("子目录作搜索根：%q, %v；want %q", got, err, hashBBin)
	}
}

// symlinkOrSkip 建一个符号链接；这台机器上建不了（Windows 上没有开发者模式）就跳过这个用例。
func symlinkOrSkip(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("这台机器上建不了符号链接：%v", err)
	}
}

// 缺省不跟随符号链接（文件与目录都跳过）；--follow-symbolic-links 时跟随，但目标要在任务目录之内；
// 指到任务目录外面的链接、断掉的链接都不算；链接成环也走得完，而且不挡住别的路径。
func TestHashFilesDirSymlinks(t *testing.T) {
	task := t.TempDir()
	root := filepath.Join(task, "ws")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	writeHashFixture(t, root, hashFixture)
	// 任务目录里、搜索根目录之外的真实文件：只有跟随符号链接、且目标算在任务目录之内时才可能被算到
	writeHashFixture(t, task, map[string]string{"other/o.txt": "other\n"})
	outside := t.TempDir()
	writeHashFixture(t, outside, map[string]string{"x.txt": "outside\n"})
	symlinkOrSkip(t, filepath.Join(root, "b"), filepath.Join(root, "alias"))        // 指向根目录之内的目录
	symlinkOrSkip(t, filepath.Join(root, "a.txt"), filepath.Join(root, "link.txt")) // 指向根目录之内的文件
	symlinkOrSkip(t, filepath.Join(task, "other"), filepath.Join(root, "up"))       // 指向任务目录之内、搜索根目录之外的目录
	symlinkOrSkip(t, outside, filepath.Join(root, "escape"))                        // 指向任务目录之外的目录
	symlinkOrSkip(t, filepath.Join(outside, "x.txt"), filepath.Join(root, "escape.txt"))
	symlinkOrSkip(t, filepath.Join(root, "missing.txt"), filepath.Join(root, "broken")) // 断掉的链接
	symlinkOrSkip(t, root, filepath.Join(root, "loop"))                                 // 指回根目录：成环

	// 缺省：链接一律不算，与没有链接时一样
	if got, err := hashFilesDir(context.Background(), root, task, []string{"**/*"}, false); err != nil || got != hashAll {
		t.Errorf("缺省不跟随符号链接：%q, %v；want %q", got, err, hashAll)
	}
	// 跟随：链接路径上的文件都算（escape / escape.txt 指到任务目录外面、broken 断了，不算；loop 成环，不进去）。
	// 期望值取「把链接换成真实文件」的那个目录算出来的摘要
	plain := t.TempDir()
	equivalent := map[string]string{}
	for k, v := range hashFixture {
		equivalent[k] = v
	}
	equivalent["alias/b.txt"], equivalent["alias/c.bin"] = hashFixture["b/b.txt"], hashFixture["b/c.bin"]
	equivalent["link.txt"], equivalent["up/o.txt"] = hashFixture["a.txt"], "other\n"
	writeHashFixture(t, plain, equivalent)
	want, err := hashFilesDir(context.Background(), plain, plain, []string{"**/*"}, false)
	if err != nil {
		t.Fatalf("算期望值：%v", err)
	}
	if got, err := hashFilesDir(context.Background(), root, task, []string{"**/*"}, true); err != nil || got != want {
		t.Errorf("跟随符号链接：%q, %v；want %q", got, err, want)
	}
	if got, err := hashFilesDir(context.Background(), root, task, []string{"escape*", "alias/*"}, true); err != nil || got != hashBBin {
		t.Errorf("任务目录之外的目标不算：%q, %v；want %q", got, err, hashBBin)
	}
	// 任务目录就是搜索根目录时，根目录之外的目标（up）不算
	if got, err := hashFilesDir(context.Background(), root, root, []string{"up/*", "alias/*"}, true); err != nil || got != hashBBin {
		t.Errorf("任务目录之外的目标不算：%q, %v；want %q", got, err, hashBBin)
	}
	// 文件链接、根目录之外（任务目录之内）的目录链接：分别跟着走，摘要与真实文件的一样
	wantUp, err := hashFilesDir(context.Background(), plain, plain, []string{"up/o.txt"}, false)
	if err != nil {
		t.Fatalf("算期望值：%v", err)
	}
	for _, c := range []struct {
		pattern []string
		want    string
	}{{[]string{"link.txt"}, hashA}, {[]string{"up/*"}, wantUp}} {
		if got, err := hashFilesDir(context.Background(), root, task, c.pattern, true); err != nil || got != c.want {
			t.Errorf("%v：%q, %v；want %q", c.pattern, got, err, c.want)
		}
	}
}

func TestHashFilesDirErrors(t *testing.T) {
	root := t.TempDir()
	if _, err := hashFilesDir(context.Background(), filepath.Join(root, "absent"), root, []string{"**"}, false); err == nil ||
		!strings.Contains(err.Error(), "hashFiles() 读不了目录") {
		t.Errorf("搜索根目录不存在应报错：%v", err)
	}
	// 工作目录不在任务目录里：不算（任务目录之外的东西不是构建输入）
	task := filepath.Join(root, "task")
	if err := os.Mkdir(task, 0o755); err != nil {
		t.Fatal(err)
	}
	if got, err := hashFilesDir(context.Background(), root, task, []string{"**"}, false); got != "" ||
		err == nil || !strings.Contains(err.Error(), "不在任务目录里") {
		t.Errorf("工作目录不在任务目录里应报错：%q, %v", got, err)
	}
	writeHashFixture(t, root, hashFixture)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := hashFilesDir(ctx, root, root, []string{"**"}, false); !errors.Is(err, context.Canceled) {
		t.Errorf("上下文取消后应中断：%v", err)
	}
	// 读不了的目录算求值出错（Windows 上 chmod 挡不住读取，根用户也挡不住：读得了的那部分不测）
	if runtime.GOOS == "windows" {
		return
	}
	locked := filepath.Join(root, "locked")
	writeHashFixture(t, root, map[string]string{"locked/x.txt": "x"})
	if err := os.Chmod(locked, 0); err != nil {
		t.Skipf("改不了目录权限：%v", err)
	}
	defer os.Chmod(locked, 0o755)
	if _, err := os.ReadDir(locked); err == nil {
		return // 这台机器上挡不住（比如是根用户）
	}
	if _, err := hashFilesDir(context.Background(), root, root, []string{"**"}, false); err == nil ||
		!strings.Contains(err.Error(), "hashFiles() 读不了目录（locked）") {
		t.Errorf("读不了的目录应报错：%v", err)
	}
}

/* ───────── 接线 ───────── */

// 能用 hashFiles 的位置：if / env / run / name / working-directory / continue-on-error / timeout-minutes / with / shell。
// 摘要只跟工作目录里的文件有关，与当前的工作目录无关；Runner 自己的 .ohpcd-ci 目录不算在内。
func TestActionsHashFilesPositions(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	writeHashFixture(t, h.dir.Host, hashFixture)
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"name": "h=${{ hashFiles('*.txt') }}", "if": "hashFiles('nope') == ''", "run": `echo "all=${{ hashFiles('**/*') }} env=$H"`,
			"env": map[string]any{"H": "${{ hashFiles('b/*.txt') }}"}},
		map[string]any{"run": `echo "in_b=${{ hashFiles('*.txt') }}"`, "working-directory": "b"},
		map[string]any{"run": "exit 3", "continue-on-error": "${{ hashFiles('a.txt') != '' }}"},
		map[string]any{"run": "echo ok", "timeout-minutes": "${{ case(hashFiles('a.txt') != '', 7, 'x') }}"},
		map[string]any{"run": "echo ok", "timeout-minutes": "${{ case(hashFiles('nope') != '', 7, 'x') }}"},
		// shell 里的 hashFiles 没有匹配 → 空串 → shell 求出来是 bash -e {0}
		map[string]any{"run": "echo shell=ok", "shell": "bash ${{ hashFiles('nope') }}-e {0}"},
	}, nil))
	doc := actionsDocOf(t, out)
	if out.Conclusion != "success" || doc.Error != nil {
		t.Fatalf("作业没成功：%s %+v", out.Conclusion, doc.Steps)
	}
	// 作业运行时工作目录里有 .ohpcd-ci（步骤脚本、文件命令），它不算进 hashFiles——这一点另有专门的用例。
	// 步骤脚本在步骤一结束就删掉了，所以这里事后只看它已经不在
	if want := "all=" + hashAll + " env=" + hashBText + "\n"; stepOut(t, doc, 0) != want {
		t.Errorf("run / env 里的 hashFiles：%q，want %q", stepOut(t, doc, 0), want)
	}
	if h.exists(".ohpcd-ci/steps/01.sh") {
		t.Errorf("步骤结束后脚本还留在工作目录里")
	}
	if doc.Steps[0].Name != "h="+hashTexts {
		t.Errorf("name 里的 hashFiles：%q", doc.Steps[0].Name)
	}
	if want := "in_b=" + hashTexts + "\n"; stepOut(t, doc, 1) != want {
		t.Errorf("hashFiles 的根目录是工作目录，不是当前目录：%q，want %q", stepOut(t, doc, 1), want)
	}
	if s := actionsStepAt(t, doc, 2); s.Outcome != "failure" || s.Conclusion != "success" {
		t.Errorf("continue-on-error 里的 hashFiles 求出来是真：%+v", s)
	}
	if s := actionsStepAt(t, doc, 3); s.Conclusion != "success" || len(s.Notes) != 0 {
		t.Errorf("timeout-minutes 里的 hashFiles 有匹配 → case 取 7，这一步照常跑、不该有提醒：%+v", s)
	}
	// hashFiles 没有匹配 → case 取到 'x' → 不是数字：提醒一句、这一步不设上限，步照常跑
	if s := actionsStepAt(t, doc, 4); s.Conclusion != "success" || len(s.Notes) == 0 ||
		!strings.HasPrefix(s.Notes[0], "timeout-minutes 没生效（求值结果不是数字）") {
		t.Errorf("timeout-minutes 里的 hashFiles 没有匹配：%+v", s)
	}
	if s := actionsStepAt(t, doc, 5); s.Conclusion != "success" || stepOut(t, doc, 5) != "shell=ok\n" {
		t.Errorf("shell 里的 hashFiles：%+v %q", s, stepOut(t, doc, 5))
	}

	// with：在调用它的那一步的上下文里求值，值经 inputs 传进复合动作
	h = newActionsHarness(t, actionsBasePath(t, "bash"))
	writeHashFixture(t, h.dir.Host, hashFixture)
	writeTree(t, h, map[string]string{".github/actions/h/action.yml": "name: H\ninputs:\n  h:\n    required: true\nruns:\n  using: composite\n  steps:\n    - run: echo \"with=$H\"\n      shell: bash\n      env:\n        H: ${{ inputs.h }}\n"})
	out = h.mustRun(actionsBashPayload([]any{
		map[string]any{"uses": "./.github/actions/h", "with": map[string]any{"h": "${{ hashFiles('a.txt') }}"}},
	}, nil))
	if doc := actionsDocOf(t, out); out.Conclusion != "success" || doc.Steps[0].Conclusion != "success" {
		t.Fatalf("with 里的 hashFiles：%s %+v", out.Conclusion, doc.Steps)
	}
	recs, _ := readJobLog(t, out.JobLog)
	if got := logDataOf(t, recs, 1, streamOut); !strings.HasSuffix(got, "with="+hashA+"\n") {
		t.Errorf("with 里的 hashFiles：%q", got)
	}
}

// hashFiles 写在不许用的位置：预检就判成写错（不是「不支持」）、指出位置，整个作业一步不跑。
func TestActionsHashFilesDisallowedPositions(t *testing.T) {
	skipWithoutBash(t)
	for _, c := range []struct {
		what string
		job  map[string]any
		want string
	}{
		{"作业 env", map[string]any{"env": map[string]any{"H": "${{ hashFiles('x') }}"}}, "env.H（hashFiles() 只能用在"},
		{"defaults.run.shell", map[string]any{"defaults": map[string]any{"run": map[string]any{"shell": "${{ hashFiles('x') }}"}}},
			"defaults.run.shell（hashFiles() 只能用在"},
		{"defaults.run.working-directory", map[string]any{"defaults": map[string]any{"run": map[string]any{"working-directory": "${{ hashFiles('x') }}"}}},
			"defaults.run.working-directory（hashFiles() 只能用在"},
		{"作业 outputs", map[string]any{"outputs": map[string]any{"h": "${{ hashFiles('x') }}"}}, "outputs.h（hashFiles() 只能用在"},
		{"uses", nil, ""},
	} {
		steps := []any{map[string]any{"run": "echo ran > ran.txt"}}
		if c.what == "uses" {
			steps = []any{map[string]any{"uses": "${{ hashFiles('x') }}"}}
			c.want = "steps[1].uses（hashFiles() 只能用在"
		}
		h := newActionsHarness(t, actionsBasePath(t, "bash"))
		out := h.mustRun(actionsBashPayload(steps, c.job))
		doc := actionsDocOf(t, out)
		if doc.Conclusion != "failure" || len(doc.Steps) != 0 || actionsStr(doc.Error) == "" {
			t.Errorf("%s：整个作业不执行（结论 failure、没有步骤）：%s %+v", c.what, doc.Conclusion, doc.Steps)
		}
		if problem := actionsStr(doc.Error); strings.HasPrefix(problem, "unsupported") || !strings.Contains(problem, c.want) {
			t.Errorf("%s：应是写错并指出位置，期望含 %q：%s", c.what, c.want, problem)
		}
		if h.exists("ran.txt") {
			t.Errorf("%s：有问题的作业一步都不该跑", c.what)
		}
	}
}

// 展示名里的表达式可以引用密钥：求出来之后先打码，结果文件、进度上报、作业日志里都是打码之后的。
func TestActionsStepDisplayNameMasked(t *testing.T) {
	skipWithoutBash(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	h.secrets = map[string]string{"TOKEN": "hunter2-token"}
	out := h.mustRun(actionsBashPayload([]any{
		map[string]any{"name": "key=${{ secrets.TOKEN }} tail=${{ secrets.TOKEN }}x", "run": "echo hi"},
	}, nil))
	doc := actionsDocOf(t, out)
	if out.Conclusion != "success" || len(doc.Steps) != 1 {
		t.Fatalf("作业没成功：%s %+v", out.Conclusion, doc.Steps)
	}
	const want = "key=*** tail=***x"
	if doc.Steps[0].Name != want {
		t.Errorf("结果文件里的展示名：%q，want %q", doc.Steps[0].Name, want)
	}
	for _, r := range h.reports {
		if r["step"] != 1 || r["step_name"] != want {
			t.Errorf("进度上报里的 step_name：%v", r)
		}
	}
	recs, raw := readJobLog(t, out.JobLog)
	starts := 0
	for _, r := range recs {
		if r.str("kind") == "step" && r.str("phase") == "start" && int(r.num("step")) == 1 {
			starts++
			if r.str("name") != want {
				t.Errorf("作业日志里这一步的名字：%q", r.str("name"))
			}
		}
	}
	if starts == 0 || strings.Contains(string(raw), "hunter2-token") {
		t.Errorf("作业日志里要有这一步的 start 记录（%d 条），且不含密钥明文", starts)
	}
}

// newRunForTest 直接建一个作业的运行时状态（不经预检），用来单看某个位置的运行时上下文。
func newRunForTest(t *testing.T, h *actionsHarness, job *actionsJob) *actionsRun {
	t.Helper()
	c := &Context{
		Task: &protocol.ClaimedTask{TaskID: actionsTestTaskID, Type: actionsType, Payload: actionsJSON(t, actionsPayload(nil, nil)),
			IsolationRequirement: isolation.Strong},
		Dir: h.dir, Backend: h.backend, Log: logx.New(h.logs, logx.Debug, nil), Ctx: context.Background(), Secrets: h.secrets,
	}
	r, problem, err := newActionsRun(c, job, h.windows)
	if err != nil || problem != "" {
		t.Fatalf("newActionsRun：%v %s", err, problem)
	}
	r.mask = &masker{}
	for _, v := range h.secrets {
		r.mask.Add(v)
	}
	return r
}

// 步骤 if 的运行时上下文不含 secrets（与预检一致，同 GitHub）：引用了就是求值出错、这一步失败。
// 同一个上下文在步骤的 env / run 里照常能取到密钥。
func TestActionsStepIfHasNoSecretsAtRuntime(t *testing.T) {
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	h.secrets = map[string]string{"TOKEN": "hunter2-token"}
	r := newRunForTest(t, h, actionsParsed(t, []any{map[string]any{"run": "true"}}, nil))
	st := &actionsStep{where: "steps[1]", condition: "secrets.TOKEN != ''"}
	if run, problem := r.evalCondition(st); run || !strings.Contains(problem, "steps[1].if 求值失败：") || !strings.Contains(problem, "secrets") {
		t.Errorf("if 里引用 secrets 应是求值出错：%v %q", run, problem)
	}
	st.condition = "env.TOKEN == ''"
	if run, problem := r.evalCondition(st); !run || problem != "" {
		t.Errorf("别的上下文照常：%v %q", run, problem)
	}
	if v, err := r.evalTemplate("${{ secrets.TOKEN }}"); err != nil || v != "hunter2-token" {
		t.Errorf("步骤的 env / run 里能取到密钥：%q %v", v, err)
	}
	if v, err := r.evalUses("./act@${{ secrets.TOKEN }}"); err == nil || !strings.Contains(err.Error(), "secrets") {
		t.Errorf("uses 里不能引用 secrets：%q %v", v, err)
	}
}

// env 这个根的第一层键区分大小写（同 GitHub 在 Linux / macOS 工位上的行为）：env.FOO 取不到 foo；Windows 工位上不区分。
func TestActionsEnvRootIsCaseSensitive(t *testing.T) {
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	h.windows = false // 按 Linux / macOS 工位行事（与宿主是什么系统无关）
	jobEnv := map[string]any{"env": map[string]any{"FOO": "1", "Bar": "2"}}
	r := newRunForTest(t, h, actionsParsed(t, []any{map[string]any{"run": "true"}}, jobEnv))
	for src, want := range map[string]string{
		"${{ env.FOO }}":    "1",
		"${{ env.foo }}":    "", // 第一层区分大小写
		"${{ env['Foo'] }}": "",
		"${{ env.BAR }}":    "",
		"${{ env.Bar }}":    "2",
	} {
		if got, err := r.evalTemplate(src); err != nil || got != want {
			t.Errorf("%s：%q %v，want %q", src, got, err, want)
		}
	}
	if r.jobEnv["FOO"] != "1" || r.jobEnv["Bar"] != "2" {
		t.Errorf("作业 env：%v", r.jobEnv)
	}

	h = newActionsHarness(t, actionsBasePath(t, "bash"))
	h.windows = true // Windows 工位：环境变量名不分大小写，env 上下文的第一层也不分
	r = newRunForTest(t, h, actionsParsed(t, []any{map[string]any{"run": "true"}}, jobEnv))
	for src, want := range map[string]string{"${{ env.foo }}": "1", "${{ env.BAR }}": "2"} {
		if got, err := r.evalTemplate(src); err != nil || got != want {
			t.Errorf("Windows 工位 %s：%q %v，want %q", src, got, err, want)
		}
	}
}
