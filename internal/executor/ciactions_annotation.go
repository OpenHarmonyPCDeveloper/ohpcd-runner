// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"path/filepath"
	"strconv"
	"strings"
)

/* ───────── 注解（PROTOCOL §3.13） ─────────
 *
 * 同 actions/runner：工作流命令 ::warning:: / ::error:: / ::notice::、问题匹配器的命中、Runner 自己写的错误与提醒
 * （context.Error / context.Warning）都记成 Issue，挂在出现它的那一步上。这里记进作业结果文件的 annotations，
 * 由控制面取出来给页面。行列的规矩逐条同 actions/runner 的 ValidateLinesAndColumns 与 ConvertToIssue。
 */

// annotationLevel 把工作流命令的级别（error / warning / notice）、问题匹配器的级别换成注解的等级：
// GitHub 检查结果里注解的取值是 notice / warning / failure。
func annotationLevel(level string) string {
	if level == "error" {
		return "failure"
	}
	return level
}

// note 往这个作业的注解里加一条，记在正在跑的顶层步骤名下。每个作业最多记 maxAnnotationsPerJob 条，超出的只计数。
// 步骤是依次跑的，一步之内由命令处理器的锁管：这里不用再加锁。
func (r *actionsRun) note(a annotation) {
	a.Step = r.stepNumber
	if len(r.annotations) >= maxAnnotationsPerJob {
		r.annotationsDropped++
		return
	}
	r.annotations = append(r.annotations, a)
}

// noteLocked 记一条注解。调用方持锁。r 为 nil（单测里不起作业）时记在处理器自己身上，上限相同。
func (f *commandFilter) noteLocked(a annotation) {
	if f.r != nil {
		f.r.note(a)
		return
	}
	if len(f.annotations) >= maxAnnotationsPerJob {
		f.annotationsDropped++
		return
	}
	f.annotations = append(f.annotations, a)
}

// noteCommandLocked 把 ::warning:: / ::error:: / ::notice:: 记成一条注解。调用方持锁。
// 行与列按 actions/runner 的 ValidateLinesAndColumns 整理（只给了结束行 / 结束列的，起始的按结束的算）：
//   - 没有起始行却给了列；起始行与结束行不同却给了列：列与结束列都去掉
//   - 结束行比起始行小：两个行都去掉；结束列比起始列小：两个列都去掉
func (f *commandFilter) noteCommandLocked(cmd workflowCommand) {
	props := cmd.props
	rawLine, rawEndLine := props["line"], props["endline"]
	line, hasLine := commandNumber(rawLine)
	endLine, hasEndLine := commandNumber(rawEndLine)
	col, hasCol := commandNumber(props["col"])
	endCol, hasEndCol := commandNumber(props["endcolumn"])
	hasColumn := hasCol || hasEndCol
	if hasEndLine && !hasLine {
		rawLine, line, hasLine = rawEndLine, endLine, true
	}
	if hasEndCol && !hasCol {
		col, hasCol = endCol, true
	}
	// 「起始行与结束行不同」比的是属性的原文（同 actions/runner：line=5 与 endLine=05 也算不同）
	if (!hasLine && hasColumn) || (hasEndLine && rawLine != rawEndLine && hasColumn) {
		col, endCol, hasCol, hasEndCol = 0, 0, false, false
	}
	if hasLine && hasEndLine && endLine < line {
		line, endLine, hasLine, hasEndLine = 0, 0, false, false
	}
	if hasCol && hasEndCol && endCol < col {
		col, endCol, hasCol, hasEndCol = 0, 0, false, false
	}
	a := annotation{Level: annotationLevel(cmd.name), Message: clipExact(cmd.data, maxIssueMessage), Source: "command", Title: props["title"]}
	if file := props["file"]; file != "" {
		a.Path = f.issueFile(file, nil)
	}
	if hasLine {
		a.StartLine = &line
	}
	if hasEndLine {
		a.EndLine = &endLine
	}
	if hasCol {
		a.StartColumn = &col
	}
	if hasEndCol {
		a.EndColumn = &endCol
	}
	f.noteLocked(a)
}

// noteMatchLocked 把问题匹配器的一次命中记成一条注解（同 actions/runner 的 ConvertToIssue）。调用方持锁。
// hit.level() 非空调用方已经判过，所以说明是有的。
func (f *commandFilter) noteMatchLocked(level string, hit *issueMatch) {
	a := annotation{Level: annotationLevel(level), Message: clipExact(*hit.message, maxIssueMessage), Source: "matcher"}
	a.StartLine, a.StartColumn = issueNumber(hit.line), issueNumber(hit.column)
	if hit.code != nil {
		a.Code = strings.TrimSpace(*hit.code)
	}
	if hit.file != nil {
		if file := strings.TrimSpace(*hit.file); file != "" {
			a.Path = f.issueFile(file, hit.fromPath)
		}
	}
	f.noteLocked(a)
}

// commandNumber 把 ::error:: 等命令的行号 / 列号属性换成整数（同 actions/runner 的 int.TryParse：首尾可以有空白、可以带符号）。
func commandNumber(s string) (int, bool) {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	return n, err == nil
}

// issueNumber 把问题匹配器取到的行号 / 列号换成整数（同 actions/runner 的 int.TryParse(…, NumberStyles.None)：只认
// 不带符号、不带空白的十进制非负整数）；其它的返回 nil。
func issueNumber(s *string) *int {
	if s == nil || *s == "" {
		return nil
	}
	for _, c := range *s {
		if c < '0' || c > '9' {
			return nil
		}
	}
	n, err := strconv.Atoi(*s)
	if err != nil {
		return nil
	}
	return &n
}

// issueFile 是注解里文件的写法。file 是相对路径、fromPath 也给了时，先按 fromPath 所在的目录补（问题匹配器的 fromPath）；
// 补完在工作目录里的，写成相对工作目录的路径（分隔符用 /，同 actions/runner）；其余的原样保留
// （本来就是相对路径的、不在工作目录里的——不带上 Runner 这边的绝对路径）。f.r 为 nil（单测里不起作业）时原样返回。
func (f *commandFilter) issueFile(file string, fromPath *string) string {
	if f.r == nil {
		return file
	}
	joined := file
	if fromPath != nil && !filepath.IsAbs(joined) && !filepath.IsAbs(*fromPath) {
		joined = filepath.Join(filepath.Dir(*fromPath), joined)
	}
	workspace := f.r.workspaceHost()
	full := joined
	if !filepath.IsAbs(full) {
		full = filepath.Join(workspace, full)
	}
	rel, err := filepath.Rel(workspace, filepath.Clean(full))
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return joined
	}
	return filepath.ToSlash(rel)
}
