// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

//go:build !unix

package seal

import (
	"errors"
	"os"
)

// 非 Unix 平台只用于本机开发，这些平台上不支持过滤：状态管道的写入端按编号包成文件对象来写。

func writeFD(fd int, b []byte) error {
	f := os.NewFile(uintptr(fd), "seal-status")
	if f == nil {
		return errors.New("状态管道不存在")
	}
	_, err := f.Write(b)
	return err
}

func closeFD(fd int) {
	if f := os.NewFile(uintptr(fd), "seal-status"); f != nil {
		_ = f.Close()
	}
}
