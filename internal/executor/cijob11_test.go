// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"strings"
	"testing"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

// 协议 1.1：ci.job 的步骤环境变量——回环任务接口（OHPCD_TASK_API / OHPCD_TASK_TOKEN）与续做的准备
// （OHPCD_RESUME_FILE / OHPCD_RESUME_KIND）都是任务层给了才带；没给时与 1.0 一字不差。

func TestStepEnvCarriesTaskAPIAndResumeOnlyWhenGiven(t *testing.T) {
	backend, err := isolation.New(t.TempDir(), "", "auto", isolation.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	c := &Context{Task: &protocol.ClaimedTask{TaskID: "t-1", Type: "ci.job"}, Backend: backend}
	has := func(env []string, kv string) bool {
		for _, e := range env {
			if e == kv {
				return true
			}
		}
		return false
	}
	anyWithPrefix := func(env []string, prefix string) bool {
		for _, e := range env {
			if strings.HasPrefix(e, prefix) {
				return true
			}
		}
		return false
	}
	base := backend.BaseEnv()

	// 1.0 的任务：只有基础环境加任务标识
	env := stepEnv(c)
	if len(env) != len(base)+2 || !has(env, "OHPCD_TASK_ID=t-1") || !has(env, "OHPCD_TASK_TYPE=ci.job") {
		t.Errorf("1.0 的步骤环境不对：%v", env)
	}
	for _, prefix := range []string{"OHPCD_TASK_API=", "OHPCD_TASK_TOKEN=", "OHPCD_RESUME_FILE=", "OHPCD_RESUME_KIND="} {
		if anyWithPrefix(env, prefix) {
			t.Errorf("没给就不该带 %s：%v", prefix, env)
		}
	}
	for i, e := range base {
		if env[i] != e {
			t.Errorf("隔离后端的基础环境应原样在前：%v", env)
			break
		}
	}

	// 认领应答带 task.protocol.task_api：地址与令牌都给
	c.TaskAPIURL, c.TaskAPIToken = "http://127.0.0.1:41234", "restricted-token"
	env = stepEnv(c)
	if !has(env, "OHPCD_TASK_API=http://127.0.0.1:41234") || !has(env, "OHPCD_TASK_TOKEN=restricted-token") {
		t.Errorf("应带回环任务接口的地址与令牌：%v", env)
	}
	// 只给了一半：都不带（免得步骤拿着一个用不了的接口）
	c.TaskAPIToken = ""
	if env = stepEnv(c); anyWithPrefix(env, "OHPCD_TASK_API=") || anyWithPrefix(env, "OHPCD_TASK_TOKEN=") {
		t.Errorf("只给了地址没给令牌时不该带：%v", env)
	}
	c.TaskAPIURL, c.TaskAPIToken = "", "restricted-token"
	if env = stepEnv(c); anyWithPrefix(env, "OHPCD_TASK_API=") || anyWithPrefix(env, "OHPCD_TASK_TOKEN=") {
		t.Errorf("只给了令牌没给地址时不该带：%v", env)
	}

	// 续做的任务
	c.TaskAPIURL, c.TaskAPIToken = "", ""
	c.ResumeFile, c.ResumeKind = "/work/t-1/.ohpcd-resume/resume.json", "children"
	env = stepEnv(c)
	if !has(env, "OHPCD_RESUME_FILE=/work/t-1/.ohpcd-resume/resume.json") || !has(env, "OHPCD_RESUME_KIND=children") {
		t.Errorf("续做的任务应带续做的环境变量：%v", env)
	}
	c.ResumeFile = ""
	if env = stepEnv(c); anyWithPrefix(env, "OHPCD_RESUME_FILE=") {
		t.Errorf("不是续做的任务不该带 OHPCD_RESUME_FILE：%v", env)
	}
}

func TestHandedBackChannel(t *testing.T) {
	// HandedBack：通道没关 = 没交还；关了 = 已交还；没有通道（1.0 的调用方直接构造的上下文）= 没交还
	c := &Context{}
	if HandedBack(c) {
		t.Error("没有通道时应视为没交还")
	}
	ch := make(chan struct{})
	c.HandedBack = ch
	if HandedBack(c) {
		t.Error("通道没关时应视为没交还")
	}
	close(ch)
	if !HandedBack(c) {
		t.Error("通道关了应视为已交还")
	}
}

func TestExternalHasFullTokenAccess(t *testing.T) {
	if _, ok := interface{}(NewExternal("x.ext", "true", 0)).(FullTokenAccess); !ok {
		t.Error("外部执行器应实现 FullTokenAccess：处理程序是工位应用自带的，回环令牌的权限与从前一样")
	}
	if _, ok := interface{}(&CIJob{}).(FullTokenAccess); ok {
		t.Error("ci.job 的步骤不该拿到完整令牌")
	}
}
