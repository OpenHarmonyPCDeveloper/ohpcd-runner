// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package seal

import (
	"errors"
	"syscall"
	"time"
)

// execRetries / execRetryDelay：替换进程映像被信号打断时最多试几次、两次之间等多久。
const (
	execRetries    = 20
	execRetryDelay = 2 * time.Millisecond
)

// retryExec 调用 attempt 替换当前进程映像。execve 被信号处理函数打断之后系统不会自己重来（信号处理函数运行过之后
// 它一律返回 EINTR），而进程里随时可能有信号到（Go 运行时抢占用的信号就是其中之一）：被信号打断时重来，
// 别的错误原样返回。真机上见过一次：装过滤之前「无法重新启动自身：interrupted system call」，那一步没有带上过滤。
// 试满了次数还被打断，返回最后那个错误。
func retryExec(attempt func() error) error {
	var err error
	for try := 1; try < execRetries; try++ {
		if err = attempt(); !errors.Is(err, syscall.EINTR) {
			return err
		}
		time.Sleep(execRetryDelay)
	}
	return attempt()
}
