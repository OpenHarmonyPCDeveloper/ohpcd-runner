// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package isolation

import "errors"

// ValidTaskID：任务号只由字母、数字、下划线和连字符组成，长度 1 到 128。
//
// 任务目录的路径由任务号拼出（工作根目录下的 task-<任务号>），后端在准备和清理之前都要先过这一道：
// 带斜杠或「..」的任务号会让目录落到工作根目录之外，清理时还会把它整个删掉。控制面不会发出这样的任务号，
// 这里是纵深防御。
func ValidTaskID(id string) bool {
	if len(id) < 1 || len(id) > 128 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// checkTaskID：准备与清理的入口检查。错误信息里不回显任务号——它可能带着路径分隔符。
func checkTaskID(id string) error {
	if !ValidTaskID(id) {
		return errors.New("任务号不合规：只允许字母、数字、下划线和连字符")
	}
	return nil
}
