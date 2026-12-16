// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package isolation

import (
	"os"
	"path/filepath"
	"testing"
)

// 任务目录有两条路径：Runner 进程用 Host，任务进程用 Guest（沙箱里任务目录挂在别处）。两边都不能越出任务目录。
func TestTaskDirHostAndGuestPaths(t *testing.T) {
	host := filepath.Join(string(os.PathSeparator), "srv", "work", "task-1")
	for _, tc := range []struct {
		name      string
		dir       *TaskDir
		wantGuest string
	}{
		{"没说 Guest = 与 Host 相同（工作目录后端 / 测试里直接构造的）", &TaskDir{TaskID: "1", Host: host}, host},
		{"bwrap：任务进程眼里的根是挂载点", &TaskDir{TaskID: "1", Host: host, Guest: SandboxWork}, SandboxWork},
	} {
		got, err := tc.dir.TaskPath(".ohpcd-ci/steps/01.sh")
		if err != nil {
			t.Fatalf("%s：%v", tc.name, err)
		}
		if want := filepath.Join(tc.wantGuest, ".ohpcd-ci", "steps", "01.sh"); got != want {
			t.Errorf("%s：TaskPath = %q，应为 %q", tc.name, got, want)
		}
		if got, err = tc.dir.TaskPath(""); err != nil || got != filepath.Clean(tc.wantGuest) {
			t.Errorf("%s：TaskPath(\"\") = %q, %v，应为 %q", tc.name, got, err, tc.wantGuest)
		}
		hp, err := tc.dir.HostPath("out/proof.tgz")
		if err != nil || hp != filepath.Join(host, "out", "proof.tgz") {
			t.Errorf("%s：HostPath = %q, %v", tc.name, hp, err)
		}
		for _, bad := range []string{"../x", "a/../../x"} {
			if p, err := tc.dir.TaskPath(bad); err == nil {
				t.Errorf("%s：TaskPath(%q) 应拒绝，得到 %q", tc.name, bad, p)
			}
			if p, err := tc.dir.HostPath(bad); err == nil {
				t.Errorf("%s：HostPath(%q) 应拒绝，得到 %q", tc.name, bad, p)
			}
		}
	}
	// 前缀相同的兄弟目录不算在任务目录里
	if p, err := (&TaskDir{Host: host}).TaskPath("../task-1x/secret"); err == nil {
		t.Errorf("兄弟目录应拒绝，得到 %q", p)
	}
}
