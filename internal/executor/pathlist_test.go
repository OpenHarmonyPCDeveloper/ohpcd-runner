// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"fmt"
	"os"
	"reflect"
	"testing"
)

// GITHUB_PATH 累积的目录：同一个目录只算一次、以最后一次为准；反复重加不会让列表越攒越长；整个作业有条数上限。
func TestPathListOrderDedupAndLimit(t *testing.T) {
	var p pathList
	for _, d := range []string{"/a", "/b", "/a"} {
		if !p.add(d, false) {
			t.Fatalf("%s 收不下", d)
		}
	}
	if got := p.front(); !reflect.DeepEqual(got, []string{"/a", "/b"}) {
		t.Errorf("最后收下的在最前、重复的只留一次：%q", got)
	}
	// 同一个目录重加十万次：作废的位置及时整理，切片不跟着涨
	for i := 0; i < 100000; i++ {
		if !p.add("/b", false) {
			t.Fatal("已经在册的目录总是可以收")
		}
	}
	if len(p.dirs) > 6 {
		t.Errorf("作废的位置没有及时整理：len(dirs)=%d holes=%d", len(p.dirs), p.holes)
	}
	if got := p.front(); !reflect.DeepEqual(got, []string{"/b", "/a"}) {
		t.Errorf("%q", got)
	}

	// 上限：新目录满了不收，已经在册的可以
	var q pathList
	for i := 0; i < actionsPathMaxEntries; i++ {
		if !q.add(fmt.Sprintf("/d%d", i), false) {
			t.Fatalf("第 %d 条收不下", i+1)
		}
	}
	if !q.fullFor("/new", false) || q.fullFor("/d5", false) {
		t.Error("满没满的判断不对")
	}
	if q.add("/new", false) {
		t.Error("超过上限的新目录不应收下")
	}
	if !q.add("/d5", false) || len(q.index) != actionsPathMaxEntries {
		t.Error("已经在册的目录应可以重加，在册的条数不变")
	}
	if got := q.front(); len(got) != actionsPathMaxEntries || got[0] != "/d5" || got[len(got)-1] != "/d0" || got[1] != fmt.Sprintf("/d%d", actionsPathMaxEntries-1) {
		t.Errorf("顺序：前两项 %q，共 %d 项", got[:2], len(got))
	}

	// 复制品上试收，不影响原件
	c := p.clone()
	c.add("/c", false)
	if got := p.front(); !reflect.DeepEqual(got, []string{"/b", "/a"}) {
		t.Errorf("复制品上的改动不该影响原件：%q", got)
	}

	// Windows 上不分大小写
	var f pathList
	f.add("/Bin", true)
	f.add("/bin", true)
	if got := f.front(); !reflect.DeepEqual(got, []string{"/bin"}) {
		t.Errorf("不分大小写时算同一个目录：%q", got)
	}
}

// 拼出来的 PATH：GITHUB_PATH 收下的目录排在最前面，后收下的更靠前，后面才是原来的 PATH。
func TestPrependPathLatestFirst(t *testing.T) {
	var p pathList
	for _, d := range []string{"/a", "/b", "/a"} {
		p.add(d, false)
	}
	env := prependPath([]string{"HOME=/h", "PATH=/usr/bin:/bin"}, p.front())
	sep := string(os.PathListSeparator)
	if got := getEnv(env, "PATH"); got != "/a"+sep+"/b"+sep+"/usr/bin:/bin" {
		t.Errorf("PATH：%q", got)
	}
	if got := getEnv(env, "HOME"); got != "/h" {
		t.Errorf("别的变量不应变：%q", got)
	}
	if env := prependPath([]string{"PATH=/usr/bin"}, nil); getEnv(env, "PATH") != "/usr/bin" {
		t.Errorf("没有要接的目录时 PATH 不应变：%q", getEnv(env, "PATH"))
	}
}
