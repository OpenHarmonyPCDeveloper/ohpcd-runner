// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

// GITHUB_PATH 的条数上限：整个作业累计至多 actionsPathMaxEntries 条。超限的那一份一条也不收，这一步失败；
// 只写已经在册的目录不算多。
func TestActionsFileCommandPathEntryLimit(t *testing.T) {
	h := newActionsHarness(t, "")
	r := &actionsRun{c: &Context{Dir: h.dir}, fileEnv: map[string]string{}, github: map[string]any{}}
	write := func(step, body string) (string, error) {
		f, err := r.prepareFiles(step)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(h.hostPath(f.pathRel), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		_, problem, _, err := r.applyFiles(&actionsStep{}, f)
		return problem, err
	}
	var b strings.Builder
	for i := 0; i < actionsPathMaxEntries; i++ {
		fmt.Fprintf(&b, "/p%d\n", i)
	}
	if problem, err := write("01", b.String()); err != nil || problem != "" {
		t.Fatalf("正好到上限的这一份应整份生效：%q，%v", problem, err)
	}
	if got := r.paths.front(); len(got) != actionsPathMaxEntries || got[0] != fmt.Sprintf("/p%d", actionsPathMaxEntries-1) {
		t.Fatalf("收下了 %d 条", len(got))
	}
	want := fmt.Sprintf("GITHUB_PATH 超过 %d 条目录（整个作业累计，文件命令的上限）：这一份不生效", actionsPathMaxEntries)
	if problem, err := write("02", "/p999\n/p1000\n\n"); err != nil || problem != want {
		t.Fatalf("再加一条新目录应超限：%q，%v", problem, err)
	}
	if got := r.paths.front(); len(got) != actionsPathMaxEntries {
		t.Errorf("超限的那一份不该收下任何一条：%d", len(got))
	}
	if problem, err := write("03", "/p999\n/p0\n"); err != nil || problem != "" {
		t.Errorf("只写已经在册的目录应可以：%q，%v", problem, err)
	}
	if got := r.paths.front(); len(got) != actionsPathMaxEntries || got[0] != "/p0" || got[1] != "/p999" {
		t.Errorf("重加的目录排到最前：%q", got[:2])
	}
}

// 一份 1 MiB 的 GITHUB_PATH 处理起来是线性的：早先每收一条都把已收下的逐个比一遍，这样的文件要让 Runner 花上几分钟。
func TestActionsFileCommandBigPathFileIsFast(t *testing.T) {
	h := newActionsHarness(t, "")
	r := &actionsRun{c: &Context{Dir: h.dir}, fileEnv: map[string]string{}, github: map[string]any{}}
	write := func(step, body string) (string, error) {
		f, err := r.prepareFiles(step)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(h.hostPath(f.pathRel), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, problem, _, err := r.applyFiles(&actionsStep{}, f)
		if elapsed := time.Since(start); elapsed > 20*time.Second {
			t.Errorf("处理得太慢：%s", elapsed)
		}
		return problem, err
	}
	// 十几万行互不相同的目录：远超条数上限，很快按超限处理，一条也不收
	var b strings.Builder
	for i := 0; b.Len() <= actionsFileLimit-10; i++ {
		fmt.Fprintf(&b, "/d%07x\n", i)
	}
	if problem, err := write("01", b.String()); err != nil || !strings.Contains(problem, "条目录") {
		t.Fatalf("超限：%q，%v", problem, err)
	}
	if got := r.paths.front(); len(got) != 0 {
		t.Errorf("超限的那一份一条也不该收：%d", len(got))
	}
	// 正好 1000 条、每条 1 KiB 出头：整份生效
	b.Reset()
	for i := 0; i < actionsPathMaxEntries; i++ {
		fmt.Fprintf(&b, "/%07x%s\n", i, strings.Repeat("x", 1000))
	}
	if problem, err := write("02", b.String()); err != nil || problem != "" {
		t.Fatalf("正好到上限：%q，%v", problem, err)
	}
	if got := r.paths.front(); len(got) != actionsPathMaxEntries {
		t.Fatalf("收下了 %d 条", len(got))
	}
	// 26 万行全是同一个目录（在册的）：重复的不多占名额，代价与行数成正比
	known := "/" + fmt.Sprintf("%07x", actionsPathMaxEntries-1) + strings.Repeat("x", 1000) + "\n"
	if problem, err := write("03", strings.Repeat(known, actionsFileLimit/len(known))); err != nil || problem != "" {
		t.Fatalf("全是重复的目录应可以：%q，%v", problem, err)
	}
	if got := r.paths.front(); len(got) != actionsPathMaxEntries || !strings.HasSuffix(got[0], strings.Repeat("x", 1000)) || got[0] != known[:len(known)-1] {
		t.Errorf("重复的目录只算一次、排在最前：%d 条", len(got))
	}
	// 名额用完之后再来一个新目录：不收，这一步失败
	if problem, err := write("04", "/abc\n"); err != nil || !strings.Contains(problem, "条目录") {
		t.Fatalf("满了之后的新目录：%q，%v", problem, err)
	}
}

// 不安全的 ::add-path:: 命令与 GITHUB_PATH 共用条数上限：满了之后新目录按命令处理出错，这一步失败；已经在册的可以。
func TestCommandFilterAddPathEntryLimit(t *testing.T) {
	r := &actionsRun{}
	for i := 0; i < actionsPathMaxEntries; i++ {
		r.paths.add(fmt.Sprintf("/d%d", i), false)
	}
	f := testFilter(sinkRecorder{}, nil)
	f.r, f.allowLegacy = r, true
	var got []string
	f.addPath = func(dir string) { got = append(got, dir) }
	f.WriteOutput(streamOut, []byte("::add-path::/new\n::add-path::/d3\n"))
	f.finish()
	if !strings.HasPrefix(f.problem, fmt.Sprintf("PATH 上累计的目录超过 %d 条（上限）", actionsPathMaxEntries)) {
		t.Errorf("超限的那条应按命令处理出错：%q", f.problem)
	}
	if !reflect.DeepEqual(got, []string{"/d3"}) {
		t.Errorf("收下的：%q", got)
	}
}
