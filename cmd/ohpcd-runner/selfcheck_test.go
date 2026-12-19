// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/config"
)

// runSelfCheck 在测试里跑一遍 self-check（状态目录与工作目录都在临时目录里），返回它写到标准输出的内容。
//
// 自检会在后端里起一个子进程（/bin/sh -c "exit 0"）。工作目录后端起进程时先经 ohpcd-runner seal，而这里 seal 程序是测试程序
// 自己（assemble 拿 os.Executable() 当它）：测试程序收到 seal 的参数不会执行那条命令，而是把整套测试再跑一遍。所以关掉系统
// 调用过滤（OHPCD_RUNNER_NO_SEAL=1），子进程就是一条普通的 shell 命令。控制面地址也清掉：自检不去探测它。
func runSelfCheck(t *testing.T, extra ...string) string {
	t.Helper()
	t.Setenv(config.EnvPrefix+"NO_SEAL", "1")
	for _, k := range []string{"URL", "IDENTITY_FD", "TICKET_FILE"} {
		t.Setenv(config.EnvPrefix+k, "")
	}
	t.Setenv(config.EnvPrefix+"LOG_LEVEL", "error")
	dir := t.TempDir()
	args := append([]string{"--state-dir", dir, "--work-root", filepath.Join(dir, "work")}, extra...)
	var stdout, stderr bytes.Buffer
	cmdSelfCheck(args, &stdout, &stderr) // 各项检查过不过不影响这里读的内容：没通过时输出照常有，只是 ok=false
	return stdout.String()
}

// selfCheckReportedOS 跑一遍 self-check --json，返回输出里的 os。
func selfCheckReportedOS(t *testing.T) string {
	t.Helper()
	var out selfCheck
	if err := json.Unmarshal([]byte(runSelfCheck(t, "--json")), &out); err != nil {
		t.Fatalf("自检的 JSON 输出解析不了：%v", err)
	}
	return out.OS
}

// 自检的两种输出里操作系统名是同一个值：JSON 的 os，与文字输出第一行括号里「系统/架构」的那一项。
// 这个值按构建定（见 selfCheckOS），鸿蒙构建与其余构建各自的取值在 selfcheck_ohos_test.go 与 selfcheck_osothers_test.go 里断言。
func TestSelfCheckOutputNamesTheOperatingSystem(t *testing.T) {
	name := selfCheckReportedOS(t)
	if name == "" {
		t.Fatal("自检输出里的 os 是空的")
	}
	first, _, _ := strings.Cut(runSelfCheck(t), "\n")
	if !strings.Contains(first, "（"+name+"/") {
		t.Errorf("文字输出的第一行里没有系统名 %q：%s", name, first)
	}
}
