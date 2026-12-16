// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

//go:build !unix

package identchan

import "os"

// setCloseOnExec：非 Unix 平台（实际只有 Windows，只用于本机开发；发布的目标都是 Linux，见 scripts/build.sh）
// 这里什么都不做。这些平台上不存在「用到了身份通道、却没有在执行时关闭这个描述符」的情况：
//   - Windows 上工位应用惯用的交接办法（把套接字放在 3 号描述符上）用不了：Runner 按句柄理解这个编号，3 不是套接字，
//     FromFD 拒绝（本机开发环境实测），身份通道在这里实际上启用不了；
//   - 即便用别的办法把套接字交了进来，Runner 经 os/exec 启动子进程时，子进程只继承明确交给它的句柄（标准输入输出；
//     Windows 上不支持 ExtraFiles），不会顺带继承 Runner 手里的其他句柄。
func setCloseOnExec(*os.File) error { return nil }
