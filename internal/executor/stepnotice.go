// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

import "github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"

/* ───────── Runner 自己写进步骤日志的提醒 ─────────
 *
 * 两条都是一步跑完之后由 Runner 写的提醒，不影响这一步的结论：
 *
 *   - 这一步没能带着系统调用过滤运行（隔离后端交回 RunResult.Unsealed，原因在 UnsealedReason 里）；
 *   - 这一步以 126 结束（exitCodeDenied）。
 *
 * ci.actions 有作业日志：写成这一步名下的一条 ##[warning] 行，另记一条注解（同工作流命令的写法）。
 * ci.job 没有作业日志：步骤失败时它的输出尾部进失败详情，提醒接在那一段的后面。
 */

// exitCodeDenied：命令找得到、系统却不让执行时 shell 给出的退出码（POSIX 的 126）。
const exitCodeDenied = 126

// exitDeniedReminder 是步骤以 126 结束时 Runner 写的提醒。只看退出码，不看输出里的文字，也不判断是哪一种原因
// （鸿蒙电脑上，作业运行时自己下载的二进制程序不带代码签名，系统不允许执行；文件没有执行权限时也是 126。
// 在工位上用它自己的编译器编译出来的程序带着链接时加上的签名，可以运行）。
const exitDeniedReminder = "这一步以退出码 126 结束：可能是系统不允许执行某个程序，或者文件没有执行权限。" +
	"鸿蒙电脑上，作业运行时自己下载的二进制程序不带代码签名时不允许执行；脚本和预先装好的工具不受影响。" +
	"需要二进制程序时，请用预先装好的工具（由工位应用的开发环境安装），或者在工位上编译。"

// unsealedReminder 是步骤没装上系统调用过滤时的提醒正文（原因另接在后面）。
const unsealedReminder = "这一步没有装上系统调用过滤，照原方式运行"

// stepNoticeText：没装上过滤的提醒全文（带原因）。
func unsealedText(reason string) string {
	if reason == "" {
		return unsealedReminder
	}
	return unsealedReminder + "：" + reason
}

// stepNotices 在 ci.actions 的一步跑完之后写 Runner 自己的提醒（见文件头的说明）。没有起进程时什么都不写。
// 这一步被取消、被杀、超时都不写：那几种情况的结果不是程序自己交回来的。
func stepNotices(c *Context, r *actionsRun, st *actionsStep, out *stepRun, lg *jobLog) {
	if out == nil || out.res == nil || !out.exitKnown {
		return
	}
	res := out.res
	if res.Aborted || res.TimedOut {
		return
	}
	if res.Unsealed {
		msg := unsealedText(res.UnsealedReason)
		say(lg, "##[warning]"+msg)
		r.note(annotation{Level: "warning", Message: msg, Source: "runner"})
		if c.Unsealed != nil {
			c.Unsealed(rawStepName(st), res.UnsealedReason)
		}
		res.Unsealed = false // 已经提醒过：外层（复合动作的那一步）不再重复
	}
	if res.Code == exitCodeDenied {
		say(lg, "##[warning]"+exitDeniedReminder)
		r.note(annotation{Level: "notice", Message: exitDeniedReminder, Source: "runner"})
	}
}

// ciJobNotice 是 ci.job 的 shell 步骤的同类提醒：没装上过滤时告知 Runner（步骤名用 step）；
// 这一步失败时把提醒接在它的输出尾部（stderrTail）后面，返回新的输出尾部。没有要写的就原样返回。
func ciJobNotice(c *Context, r *isolation.RunResult, step, stderrTail string) string {
	if r == nil || r.Aborted || r.TimedOut {
		return stderrTail
	}
	tail := stderrTail
	if r.Unsealed {
		if c.Unsealed != nil {
			c.Unsealed(step, r.UnsealedReason)
		}
		if r.Code != 0 {
			tail = withTrailingNewline(tail) + "##[warning]" + unsealedText(r.UnsealedReason) + "\n"
		}
		r.Unsealed = false
	}
	if r.Code == exitCodeDenied {
		tail = withTrailingNewline(tail) + "##[warning]" + exitDeniedReminder + "\n"
	}
	return tail
}

// withTrailingNewline：文本非空且末尾没有换行时补一个。
func withTrailingNewline(s string) string {
	if s == "" || s[len(s)-1] == '\n' {
		return s
	}
	return s + "\n"
}
