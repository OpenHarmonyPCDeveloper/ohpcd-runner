// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

// 任务目录对作业是可写的，作业可以在里面放符号链接。Runner 进程在宿主侧读写任务目录里的文件时经任务目录的根句柄
// （见 isolation.TaskDir.Root）：指向任务目录之外的链接跟不出去，读到 / 写到的必须是普通文件；被拒绝时按作业失败处理，
// 说明里只有任务目录里的相对路径，不带链接目标在宿主机上的路径。
//
// 这里的链接由测试代为放置（等价于作业在自己的步骤里执行 ln -s）。建不了符号链接的机器（Windows 上没有特权）跳过。
// 读写都是 Runner 进程在宿主侧做的，与隔离后端无关，所以用工作目录后端跑。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
)

// requireSymlinks 确认这台机器上建得了符号链接；建不了就跳过（Windows 上需要特权或开发者模式）。
func requireSymlinks(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Symlink(filepath.Join(dir, "absent"), filepath.Join(dir, "probe")); err != nil {
		t.Skipf("这台机器上建不了符号链接，跳过：%v", err)
	}
}

// outsideFile 在任务目录之外放一个文件，内容是 content，返回它的路径。
func outsideFile(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// plantWhenStepRuns 等第 1 步真的跑起来（脚本写出 started 标记）之后再执行 plant，然后放行第 1 步。
// 第 1 步的脚本自己先等 planted 标记，保证 plant 发生在这一步运行期间、第 2 步开始之前。
func plantWhenStepRuns(t *testing.T, h *actionsHarness, plant func()) {
	t.Helper()
	started := h.hostPath(".ohpcd-ci/tmp/started")
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("20 秒内第 1 步没有跑起来")
		}
		time.Sleep(10 * time.Millisecond)
	}
	plant()
	if err := os.WriteFile(h.hostPath(".ohpcd-ci/tmp/planted"), []byte("go"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// twoWaitingSteps：第 1 步等放行标记；第 2 步跑 body。
func twoWaitingSteps(body string) []any {
	return []any{
		map[string]any{"name": "plant", "run": `echo start > "$RUNNER_TEMP/started"` + "\n" +
			`for i in $(seq 1 300); do [ -e "$RUNNER_TEMP/planted" ] && break; sleep 0.1; done`},
		map[string]any{"name": "victim", "run": body},
	}
}

// resultJSON 把结果摘要序列化成文本，供「说明里带没带某个路径」之类的断言用。
func resultJSON(t *testing.T, out *Outcome) string {
	t.Helper()
	if out == nil {
		return ""
	}
	b, err := json.Marshal(out.Result)
	if err != nil {
		t.Fatalf("序列化 result：%v", err)
	}
	return string(b)
}

// 作业把放步骤脚本的目录换成指向任务目录之外的符号链接：Runner 不把第 2 步的脚本写到外面，作业按失败收场，
// 说明里写的是任务目录里的路径，不带外面的路径。
func TestActionsStepScriptNotWrittenThroughSymlinkOutside(t *testing.T) {
	skipWithoutBash(t)
	requireSymlinks(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	outside := t.TempDir()
	type runResult struct {
		out *Outcome
		err error
	}
	done := make(chan runResult, 1)
	go func() {
		out, err := h.run(context.Background(), actionsBashPayload(twoWaitingSteps("echo STEP_2_BODY"), nil))
		done <- runResult{out, err}
	}()
	stepsDir := h.hostPath(".ohpcd-ci/steps")
	plantWhenStepRuns(t, h, func() {
		if err := os.RemoveAll(stepsDir); err != nil {
			t.Error(err)
		}
		if err := os.Symlink(outside, stepsDir); err != nil {
			t.Error(err)
		}
	})
	r := <-done
	// 这一步没起进程，整个 Run 以「作业的失败」返回（同 prepareFiles 原有的报错方式），不记成基础设施错误
	fault, ok := AsFailure(r.err)
	if !ok || fault.IsInfra {
		t.Fatalf("作业放的链接是作业的失败，不是基础设施错误：%v", r.err)
	}
	if !strings.Contains(fault.Msg, "步骤 2（victim）的脚本写不出：.ohpcd-ci/steps 指向了任务目录之外") {
		t.Errorf("说明里应写明任务目录里的哪个路径指向了任务目录之外：%q", fault.Msg)
	}
	if ents, _ := os.ReadDir(outside); len(ents) != 0 {
		t.Errorf("任务目录之外不该出现第 2 步的脚本：outside 里有 %d 项", len(ents))
	}
	if text := fault.Msg + resultJSON(t, r.out) + h.logs.String(); strings.Contains(text, outside) {
		t.Errorf("说明里不该带链接目标在宿主机上的路径：%s", outside)
	}
}

// 作业把文件命令文件（GITHUB_PATH）换成指向任务目录之外某个文件的符号链接：Runner 不读它，这一步失败，
// 外面文件的内容不会出现在后续步骤的 PATH 里。
func TestActionsFileCommandSymlinkOutsideNotRead(t *testing.T) {
	skipWithoutBash(t)
	requireSymlinks(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	secret := outsideFile(t, "worker.json", "SYMLINK-TEST-VALUE\n")
	type runResult struct {
		out *Outcome
		err error
	}
	done := make(chan runResult, 1)
	go func() {
		out, err := h.run(context.Background(), actionsBashPayload(twoWaitingSteps("true"), nil))
		done <- runResult{out, err}
	}()
	addPath := h.hostPath(".ohpcd-ci/file-commands/add_path_01")
	plantWhenStepRuns(t, h, func() {
		if err := os.Remove(addPath); err != nil {
			t.Error(err)
		}
		if err := os.Symlink(secret, addPath); err != nil {
			t.Error(err)
		}
	})
	r := <-done
	// 第 1 步跑完后 Runner 不读这个链接，整个 Run 以「作业的失败」返回，第 2 步不再执行
	fault, ok := AsFailure(r.err)
	if !ok || fault.IsInfra {
		t.Fatalf("作业放的链接是作业的失败，不是基础设施错误：%v", r.err)
	}
	if !strings.Contains(fault.Msg, "GITHUB_PATH 读不出：.ohpcd-ci/file-commands/add_path_01 指向了任务目录之外") {
		t.Errorf("说明里应写明任务目录里的哪个路径指向了任务目录之外：%q", fault.Msg)
	}
	all := fault.Msg + resultJSON(t, r.out) + h.logs.String()
	if strings.Contains(all, "SYMLINK-TEST-VALUE") {
		t.Error("外面文件的内容不该被读到")
	}
	if strings.Contains(all, secret) {
		t.Errorf("说明里不该带链接目标在宿主机上的路径：%s", secret)
	}
}

// writeTaskFile：放文件的目录是指向任务目录之外的链接时写不出去；文件本身是这样的链接时删掉链接、新建文件，
// 链接指向的外面文件原样不动。
func TestWriteTaskFileDoesNotFollowSymlinkOutside(t *testing.T) {
	requireSymlinks(t)
	h := newActionsHarness(t, "")
	outside := t.TempDir()

	stepsDir := h.hostPath(".ohpcd-ci/steps")
	if err := os.MkdirAll(stepsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(stepsDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, stepsDir); err != nil {
		t.Fatal(err)
	}
	err := writeTaskFile(h.dir, ".ohpcd-ci/steps/02.sh", []byte("BODY"))
	var pe *isolation.TaskPathError
	if !errors.As(err, &pe) || pe.Rel != ".ohpcd-ci/steps" || !pe.Escape {
		t.Fatalf("目录指向任务目录之外时应报出是哪个任务目录里的路径：%v", err)
	}
	// 调用方把它折成作业的失败，不记成基础设施错误
	fault, ok := AsFailure(taskFileFailure(h.dir, err, "步骤的脚本写不出"))
	if !ok || fault.IsInfra || fault.Msg != "步骤的脚本写不出：.ohpcd-ci/steps 指向了任务目录之外" {
		t.Errorf("目录指向任务目录之外应是作业的失败，不是基础设施错误：%v", err)
	}
	if strings.Contains(err.Error()+fault.Msg, outside) {
		t.Errorf("说明里只写任务目录里的路径：%q / %q", err, fault.Msg)
	}
	if ents, _ := os.ReadDir(outside); len(ents) != 0 {
		t.Errorf("任务目录之外不该有文件：outside 里有 %d 项", len(ents))
	}

	if err := os.Remove(stepsDir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(stepsDir, 0o755); err != nil { // 换回真实的目录
		t.Fatal(err)
	}
	hostFile := outsideFile(t, "host-only.sh", "IMPORTANT-DATA")
	link := h.hostPath(".ohpcd-ci/steps/03.sh")
	if err := os.Symlink(hostFile, link); err != nil {
		t.Fatal(err)
	}
	if err := writeTaskFile(h.dir, ".ohpcd-ci/steps/03.sh", []byte("NEW-BODY")); err != nil {
		t.Fatalf("文件位置上是指向任务目录之外的链接，应删掉链接后新建：%v", err)
	}
	if b, err := os.ReadFile(hostFile); err != nil || string(b) != "IMPORTANT-DATA" {
		t.Errorf("链接指向的外面文件不该被动：%q %v", b, err)
	}
	if st, err := os.Lstat(link); err != nil || st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
		t.Errorf("这个位置上现在应是新建的普通文件：%v %v", st, err)
	}
	if b := h.file(".ohpcd-ci/steps/03.sh"); string(b) != "NEW-BODY" {
		t.Errorf("新建文件的内容：%q", b)
	}
}

// 作业把 Runner 要写文件的位置换成了一个非空目录：删不掉，也不往里面写，按作业失败处理并说明是哪个路径。
func TestWriteTaskFileRefusesNonEmptyDir(t *testing.T) {
	h := newActionsHarness(t, "")
	rel := ".ohpcd-ci/steps/01.sh"
	child := filepath.Join(h.hostPath(rel), "child")
	if err := os.MkdirAll(child, 0o755); err != nil {
		t.Fatal(err)
	}
	err := writeTaskFile(h.dir, rel, []byte("BODY"))
	var pe *isolation.TaskPathError
	if !errors.As(err, &pe) || pe.Escape || pe.Rel != rel {
		t.Errorf("文件的位置上是非空目录时应报出是哪个路径不是普通文件：%v", err)
	}
	fault, ok := AsFailure(taskFileFailure(h.dir, err, "步骤的脚本写不出"))
	if !ok || fault.IsInfra || fault.Msg != "步骤的脚本写不出：.ohpcd-ci/steps/01.sh 不是普通文件" {
		t.Errorf("应是作业的失败并写明路径：%v", err)
	}
	if _, err := os.Stat(child); err != nil {
		t.Errorf("作业放的目录不该被动：%v", err)
	}
}

// prepareFiles 每步用空内容重建文件命令文件：文件已是指向外面的链接时，只删链接，外面的文件不会被清空。
func TestActionsPrepareFilesReplacesSymlinkOutside(t *testing.T) {
	requireSymlinks(t)
	h := newActionsHarness(t, "")
	victim := outsideFile(t, "victim.conf", "IMPORTANT-DATA")
	r := &actionsRun{c: &Context{Dir: h.dir}, fileEnv: map[string]string{}}
	if _, err := r.prepareFiles("02"); err != nil {
		t.Fatal(err)
	}
	link := h.hostPath(".ohpcd-ci/file-commands/add_path_02")
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, link); err != nil {
		t.Fatal(err)
	}
	if _, err := r.prepareFiles("02"); err != nil {
		t.Fatalf("prepareFiles：%v", err)
	}
	if b, err := os.ReadFile(victim); err != nil || string(b) != "IMPORTANT-DATA" {
		t.Errorf("外面的文件不该被清空：%q %v", b, err)
	}
	if b := h.file(".ohpcd-ci/file-commands/add_path_02"); len(b) != 0 {
		t.Errorf("文件命令文件应是新建的空文件：%q", b)
	}
}

// applyFiles：文件命令文件是指向任务目录之外的链接、或者是个目录，都不读，这一步按作业失败处理。
func TestActionsApplyFilesRejectsSymlinkOutside(t *testing.T) {
	requireSymlinks(t)
	h := newActionsHarness(t, "")
	hostFile := outsideFile(t, "host-only.txt", "SYMLINK-TEST-LINE\n")
	r := &actionsRun{c: &Context{Dir: h.dir}, fileEnv: map[string]string{}, github: map[string]any{}}
	f, err := r.prepareFiles("01")
	if err != nil {
		t.Fatal(err)
	}
	link := h.hostPath(f.pathRel)
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hostFile, link); err != nil {
		t.Fatal(err)
	}
	_, _, _, err = r.applyFiles(&actionsStep{}, f)
	fault, ok := AsFailure(err)
	if !ok || fault.IsInfra {
		t.Fatalf("读到指向任务目录之外的链接应是作业的失败，不是基础设施错误：%v", err)
	}
	if fault.Msg != "GITHUB_PATH 读不出：.ohpcd-ci/file-commands/add_path_01 指向了任务目录之外" ||
		strings.Contains(fault.Msg, filepath.Dir(hostFile)) {
		t.Errorf("说明里只写任务目录里的路径：%q", fault.Msg)
	}
	if got := r.paths.front(); len(got) != 0 {
		t.Errorf("外面文件的内容不该被读到：%q", got)
	}

	// 换成目录：不是普通文件
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(link, 0o755); err != nil {
		t.Fatal(err)
	}
	_, _, _, err = r.applyFiles(&actionsStep{}, f)
	if fault, ok := AsFailure(err); !ok || fault.IsInfra || !strings.Contains(fault.Msg, "add_path_01 不是普通文件") {
		t.Errorf("文件命令文件是个目录时应按作业失败并说明：%v", err)
	}
}

// 指向任务目录里面的链接不拦：os.Root 跟得出去的范围就是任务目录，读写仍在任务目录里。
func TestActionsFileCommandSymlinkInsideTaskDirFollowed(t *testing.T) {
	requireSymlinks(t)
	h := newActionsHarness(t, "")
	if err := os.WriteFile(h.hostPath("extra-path.txt"), []byte("/opt/inside\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &actionsRun{c: &Context{Dir: h.dir}, fileEnv: map[string]string{}, github: map[string]any{}}
	f, err := r.prepareFiles("01")
	if err != nil {
		t.Fatal(err)
	}
	link := h.hostPath(f.pathRel)
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "..", "extra-path.txt"), link); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := r.applyFiles(&actionsStep{}, f); err != nil {
		t.Fatalf("指向任务目录里面的链接可以用：%v", err)
	}
	if got := r.paths.front(); len(got) != 1 || got[0] != "/opt/inside" {
		t.Errorf("应读到链接指向的文件：%q", got)
	}
}

// working-directory 经指向任务目录之外的链接：不建目录，这一步失败并说明是哪个路径。
func TestActionsWorkingDirectorySymlinkOutsideNotCreated(t *testing.T) {
	skipWithoutBash(t)
	requireSymlinks(t)
	h := newActionsHarness(t, actionsBasePath(t, "bash"))
	outside := t.TempDir()
	if err := os.Symlink(outside, h.hostPath("link-out")); err != nil {
		t.Fatal(err)
	}
	out, err := h.run(context.Background(), actionsBashPayload([]any{
		map[string]any{"run": "true", "working-directory": "link-out/new"},
	}, nil))
	if err != nil {
		t.Fatalf("作业放的链接是作业的失败，不该返回错误：%v", err)
	}
	doc := actionsDocOf(t, out)
	step := actionsStepAt(t, doc, 0)
	if out.Conclusion != "failure" || step.Conclusion != "failure" || step.ExitCode != nil ||
		!strings.HasPrefix(step.Error, "工作目录建不出（link-out/new）：") ||
		!strings.Contains(step.Error, "link-out/new 指向了任务目录之外") {
		t.Errorf("工作目录的路径指向任务目录之外 → 这一步 failure 并写明原因：conclusion=%q step=%+v", out.Conclusion, step)
	}
	if strings.Contains(step.Error+resultJSON(t, out)+h.logs.String(), outside) {
		t.Errorf("说明里不该带链接目标在宿主机上的路径：%s", outside)
	}
	if _, err := os.Stat(filepath.Join(outside, "new")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("任务目录之外不该建出目录：%v", err)
	}
}

// ci.job 的 result.from / tests.report：是指向任务目录之外的链接、或者是个目录，都不读。
func TestCIJobReadTextRejectsSymlinkOutside(t *testing.T) {
	requireSymlinks(t)
	h := newActionsHarness(t, "")
	secret := outsideFile(t, "worker.json", "SYMLINK-TEST-VALUE")
	link := h.hostPath("result.json")
	if err := os.Symlink(secret, link); err != nil {
		t.Fatal(err)
	}
	job := &CIJob{ArtifactMaxBytes: 1 << 20}
	_, err := job.readText(h.dir, "result.json")
	f, ok := AsFailure(err)
	if !ok || f.IsInfra {
		t.Fatalf("读到指向任务目录之外的链接应是作业的失败，不是基础设施错误：%v", err)
	}
	if f.Msg != "作业声明的文件 result.json 指向了任务目录之外" || strings.Contains(f.Msg, filepath.Dir(secret)) {
		t.Errorf("说明里只写任务目录里的路径：%q", f.Msg)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(link, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err = job.readText(h.dir, "result.json")
	if f, ok := AsFailure(err); !ok || f.IsInfra || !strings.Contains(f.Msg, "result.json 不是普通文件") {
		t.Errorf("声明的是个目录时应按作业失败并说明：%v", err)
	}
}

// 本地动作的 action.yml 是指向任务目录之外的链接：不读它。
func TestActionManifestSymlinkOutsideNotRead(t *testing.T) {
	requireSymlinks(t)
	h := newActionsHarness(t, "")
	manifest := outsideFile(t, "action.yml", "name: outside\nruns:\n  using: node20\n  main: index.js\n")
	if err := os.MkdirAll(h.hostPath("act"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(manifest, h.hostPath("act/action.yml")); err != nil {
		t.Fatal(err)
	}
	if _, problem := loadActionManifest(h.dir, "act"); problem != "act/action.yml 指向了任务目录之外" {
		t.Errorf("action.yml 是指向任务目录之外的链接时不读：%s", problem)
	}
	if !h.exists("act") {
		t.Error("动作目录还在")
	}
}

// 解包：解包目录里的某一级已经是指向任务目录之外的链接，不在那里落文件。
func TestExtractRefusesSymlinkedDirOutside(t *testing.T) {
	requireSymlinks(t)
	h := newActionsHarness(t, "")
	outside := t.TempDir()
	if err := os.Symlink(outside, h.hostPath("linked")); err != nil {
		t.Fatal(err)
	}
	data := buildTarGz(t, tgzEntry{name: "linked/x.txt", body: "SECRET-BODY"})
	_, problem, err := extractTarGzIn(context.Background(), bytes.NewReader(data), h.dir, "", archiveSpec{limits: sourceArchiveLimits})
	if err != nil || problem == "" {
		t.Fatalf("解包目录里的路径是指向外面的链接时应拒收：problem=%q err=%v", problem, err)
	}
	if strings.Contains(problem, outside) {
		t.Errorf("说明里不该带链接目标在宿主机上的路径：%s", problem)
	}
	if ents, _ := os.ReadDir(outside); len(ents) != 0 {
		t.Errorf("任务目录之外不该落进文件：outside 里有 %d 项", len(ents))
	}
}

// 任务目录本身被换成符号链接：根句柄打不开，按作业失败处理（不记成基础设施错误）。
func TestTaskDirReplacedBySymlinkHasNoRoot(t *testing.T) {
	requireSymlinks(t)
	host := filepath.Join(t.TempDir(), "task-x")
	if err := os.MkdirAll(host, 0o755); err != nil {
		t.Fatal(err)
	}
	dir := &isolation.TaskDir{TaskID: "x", Host: host}
	defer dir.CloseRoot()
	if err := os.Remove(host); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), host); err != nil {
		t.Fatal(err)
	}
	if _, err := dir.Root(); !errors.Is(err, isolation.ErrTaskDirMoved) {
		t.Fatalf("任务目录是符号链接时根句柄不该打开：%v", err)
	}
	f, ok := AsFailure(taskFileFailure(dir, errors.New("x"), "结果文件写不出"))
	if !ok || f.IsInfra || f.Msg != taskDirMovedMsg {
		t.Errorf("应按任务目录被移走处理：%+v", f)
	}
}

// 根句柄打开之后任务目录被移走、原位置换成指向别处的链接：不再经这个任务目录读写（按「任务目录被移走」报错），
// 链接指向的目录里不会多出东西。句柄本身钉在当初那个目录上：越过 TaskDir 直接用它，读写的也还是当初那个目录，跟不到链接那边。
// Windows 上握着目录句柄时目录挪不动，只在其余系统上跑。
func TestTaskDirMovedAfterRootOpened(t *testing.T) {
	requireSymlinks(t)
	if runtime.GOOS == "windows" {
		t.Skip("Windows 上握着目录句柄时目录改不了名，这个场景做不出来")
	}
	work := t.TempDir()
	host := filepath.Join(work, "task-x")
	if err := os.MkdirAll(host, 0o755); err != nil {
		t.Fatal(err)
	}
	dir := &isolation.TaskDir{TaskID: "x", Host: host}
	defer dir.CloseRoot()
	root, err := dir.Root()
	if err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	moved := filepath.Join(work, "moved")
	if err := os.Rename(host, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, host); err != nil {
		t.Fatal(err)
	}
	err = dir.WriteFile(".ohpcd-ci/steps/01.sh", []byte("BODY"), 0o644)
	var escaped *isolation.TaskPathError
	if !errors.Is(err, isolation.ErrTaskDirMoved) || errors.As(err, &escaped) {
		t.Errorf("任务目录被移走之后应按「任务目录被移走」报错：%v", err)
	}
	failure, ok := AsFailure(taskFileFailure(dir, err, "结果文件写不出"))
	if !ok || failure.IsInfra || failure.Msg != taskDirMovedMsg {
		t.Errorf("应按作业失败处理并写明原因：%+v", err)
	}

	// 句柄钉在当初那个目录上
	f, err := root.OpenFile("pinned.txt", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write([]byte("X"))
	_ = f.Close()
	if _, err := os.Stat(filepath.Join(moved, "pinned.txt")); err != nil {
		t.Errorf("经句柄写的东西应落在当初那个目录里：%v", err)
	}
	if ents, _ := os.ReadDir(outside); len(ents) != 0 {
		t.Errorf("链接指向的目录里不该有东西：outside 里有 %d 项", len(ents))
	}
	if _, err := os.Stat(filepath.Join(moved, ".ohpcd-ci", "steps", "01.sh")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("任务目录被移走之后不该再往里写：%v", err)
	}
}
