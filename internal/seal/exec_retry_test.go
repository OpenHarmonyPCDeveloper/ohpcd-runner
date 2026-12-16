// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package seal

import (
	"errors"
	"syscall"
	"testing"
)

// 被信号打断时重来，直到成功；别的错误不重来；一直被打断时试满次数后把错误交回去。
func TestRetryExec(t *testing.T) {
	calls := 0
	if err := retryExec(func() error {
		calls++
		if calls < 3 {
			return syscall.EINTR
		}
		return nil
	}); err != nil || calls != 3 {
		t.Errorf("被信号打断两次之后成功：calls=%d err=%v", calls, err)
	}

	boom := errors.New("装不上")
	calls = 0
	if err := retryExec(func() error { calls++; return boom }); err != boom || calls != 1 {
		t.Errorf("别的错误不重来：calls=%d err=%v", calls, err)
	}

	calls = 0
	if err := retryExec(func() error { calls++; return syscall.EINTR }); !errors.Is(err, syscall.EINTR) || calls != execRetries {
		t.Errorf("一直被打断：试满 %d 次后返回被打断的错误，实际 calls=%d err=%v", execRetries, calls, err)
	}
}
