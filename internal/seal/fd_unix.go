// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package seal

import "syscall"

// 状态管道的写入端直接按编号操作，不包成文件对象：包成文件对象之后，对象被回收时运行时会把描述符再关一次，
// 而握手写完之后、目标命令执行之前这个描述符要一直开着，关不关只能由 closeFD 决定。
// 握手很短，被信号打断（EINTR）或只写出去一部分时接着写完。

func writeFD(fd int, b []byte) error {
	for len(b) > 0 {
		n, err := syscall.Write(fd, b)
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			return err
		}
		b = b[n:]
	}
	return nil
}

func closeFD(fd int) { _ = syscall.Close(fd) }
