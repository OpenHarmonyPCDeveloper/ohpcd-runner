// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package task

// 续做的准备（协议 1.1，PROTOCOL §3.20–3.21）。
//
// 任务是续做的时候，认领应答带 resume：等子任务的结果（kind=children，每个子任务可能带一个产物引用），或者等到的
// 回答（kind=answer）。第一步开始之前，Runner 把上一次的进度取回来放进任务目录：
//
//	.ohpcd-resume/resume.json                     认领应答里 resume 的原文
//	.ohpcd-resume/children/<子任务编号>/artifact    子任务上传的产物（带产物引用的才下载）
//
// 再给每一步注入 OHPCD_RESUME_FILE（任务进程眼里的 resume.json 路径）与 OHPCD_RESUME_KIND（children / answer）。
//
// 取不回来（摘要不符、控制面存储故障）是基础设施错误：重试三次仍失败，按 /fail 且 is_infra_error: true 上报。
// 不能带着残缺的进度从头再跑一遍——那会把子任务再委派一次。

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/executor"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

const (
	// resumeDirName 是任务目录里放续做准备的小目录（作业的文件之外，Runner 自己的）。
	resumeDirName  = ".ohpcd-resume"
	resumeFileName = "resume.json"
	// resumeAttempts 是取一个子任务产物的总尝试次数：首次一次，失败再重试三次。
	resumeAttempts = 4
	// defaultResumeRetryWait 是两次尝试之间的基础等待（Deps.ResumeRetryWait <= 0 时用），之后逐次加倍。
	defaultResumeRetryWait = time.Second
	// defaultResumeArtifactMax 是子任务产物的大小上限（Deps.ArtifactMaxBytes <= 0 时用）。
	defaultResumeArtifactMax = 64 << 20
)

// prepareResume 做续做的准备。不是续做的任务（res 为 nil）什么都不做，两个环境变量也不注入。
func (r *run) prepareResume(res *protocol.Resume) error {
	if res == nil {
		return nil
	}
	if err := res.Problem(); err != nil {
		// 写坏的 resume 不能按「没有」处理：续做的任务从头再跑一遍会把子任务再委派一次
		return executor.Infra("认领应答里的 resume 不合法，续做的准备做不了：" + errMessage(err))
	}
	if res.Kind != "children" && res.Kind != "answer" {
		return executor.Infra("认领应答里的 resume.kind 无法识别：" + logx.Clip(res.Kind, 32))
	}
	data := res.Raw
	if len(data) == 0 {
		b, err := json.Marshal(res)
		if err != nil {
			return executor.Infra("续做的准备序列化失败：" + err.Error())
		}
		data = b
	}
	// 先取产物（可能要重试），最后才写 resume.json：半截的准备不留成功的样子
	for i := range res.Children {
		child := &res.Children[i]
		if child.Artifact == nil {
			continue
		}
		if err := r.fetchResumeArtifact(child); err != nil {
			return err
		}
	}
	// 经任务目录的根句柄写：上一次运行留在那里的符号链接不会被跟随到任务目录之外
	if err := r.putTaskFile(resumeDirName+"/"+resumeFileName, resumeFileName, data); err != nil {
		return err
	}
	guest, err := r.dir.TaskPath(resumeDirName + "/" + resumeFileName)
	if err != nil {
		return executor.Infra("续做的准备落位失败：" + err.Error())
	}
	r.resumeFile, r.resumeKind = guest, res.Kind
	r.log.Info("task 续做的准备已就绪",
		r.kv("kind", res.Kind, "children", len(res.Children), "resume_file", guest, "resume_bytes", len(data))...)
	return nil
}

// fetchResumeArtifact 取一个子任务的产物（PROTOCOL §3.21）并核对摘要。失败就重试，总共最多 resumeAttempts 次
// （首次一次 + 重试三次）；租约丢失、令牌失效、工位关停不重试。三次重试之后仍失败，交回基础设施错误。
func (r *run) fetchResumeArtifact(child *protocol.ResumeChild) error {
	name := childDirName(child.TaskID)
	limit := r.deps.ArtifactMaxBytes
	if limit <= 0 {
		limit = defaultResumeArtifactMax
	}
	var last error
	for attempt := 1; attempt <= resumeAttempts; attempt++ {
		if attempt > 1 {
			wait := r.deps.ResumeRetryWait
			if wait <= 0 {
				wait = defaultResumeRetryWait
			}
			wait *= time.Duration(1) << (attempt - 2)
			if err := sleepCtx(r.abort, wait); err != nil {
				return err
			}
		}
		err := r.fetchResumeOnce(child, name, limit)
		if err == nil {
			return nil
		}
		if errors.Is(err, errLeaseLost) || errors.Is(err, errUnauthorized) {
			return err
		}
		if r.deps.Signal.Err() != nil {
			return err
		}
		last = err
		r.log.Warn("task 取子任务的产物失败",
			r.kv("child_task_id", shortID(child.TaskID), "attempt", attempt, "attempts", resumeAttempts, "error", errMessage(err))...)
	}
	return executor.Infra(fmt.Sprintf("取子任务 %s 的产物失败（首次加 %d 次重试都没有成功）：%s",
		shortID(child.TaskID), resumeAttempts-1, errMessage(last)))
}

// fetchResumeOnce 取一次子任务的产物：下载、核对摘要与长度、写进任务目录。返回的错误已经排除租约丢失与令牌失效，
// 其余一律可以重试。
func (r *run) fetchResumeOnce(child *protocol.ResumeChild, name string, limit int64) error {
	art, err := r.deps.Client.FetchResumeArtifact(r.abort, r.taskToken(), r.task.TaskID, r.lease.FencingToken, child.TaskID, limit)
	err = r.guard(r.scoped(err))
	if err != nil {
		if errors.Is(err, errLeaseLost) || errors.Is(err, errUnauthorized) || errors.Is(err, errCredentialRejected) {
			return err
		}
		return errors.New(errMessage(err))
	}
	got := protocol.Sha256Hex(art.Data)
	switch {
	case art.Sha256 == "":
		return errors.New("控制面的应答没有带 X-Ohpcd-Sha256")
	case !strings.EqualFold(got, art.Sha256):
		return fmt.Errorf("摘要不符：X-Ohpcd-Sha256 是 %s，下载内容的 sha256 是 %s", logx.Clip(art.Sha256, 80), got)
	}
	if want := child.Artifact.Sha256; want != "" && !strings.EqualFold(want, art.Sha256) {
		return fmt.Errorf("摘要不符：认领应答里的 artifact.sha256 是 %s，控制面给的是 %s", logx.Clip(want, 80), logx.Clip(art.Sha256, 80))
	}
	if child.Artifact.Bytes > 0 && child.Artifact.Bytes != int64(len(art.Data)) {
		return fmt.Errorf("长度不符：认领应答里是 %d 字节，实际下载到 %d 字节", child.Artifact.Bytes, len(art.Data))
	}
	if err := r.putTaskFile(resumeDirName+"/children/"+name+"/artifact", "子任务产物", art.Data); err != nil {
		return err
	}
	r.log.Info("task 子任务的产物已取回", r.kv("child_task_id", shortID(child.TaskID), "bytes", len(art.Data))...)
	return nil
}

// childDirName 把子任务编号变成目录名。编号来自控制面，但要落在任务目录里，所以只保留字母、数字和 - _ .，
// 别的字符（路径分隔符、冒号之类）一律换成下划线，首尾的点去掉（不留 "." 和 ".."）；什么都没剩下时用 unknown。
func childDirName(id string) string {
	var b strings.Builder
	for _, c := range id {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_', c == '.':
			b.WriteRune(c)
		default:
			b.WriteByte('_')
		}
		if b.Len() >= 80 {
			break
		}
	}
	if name := strings.Trim(b.String(), "."); name != "" {
		return name
	}
	return "unknown"
}
