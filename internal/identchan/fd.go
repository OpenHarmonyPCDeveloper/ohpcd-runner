// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package identchan

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
)

// FromFD 把启动参数给的描述符包成身份存储。
//
// 要求它是套接字对（字节流）的一端：不是套接字（例如管道）、或者是别种套接字，都拒绝启动并说明原因。
// 管道不行，因为同一个用户的作业进程能经 /proc 再次打开 Runner 手里的管道，多开一个读端抢读通道里的令牌；
// 套接字不能被再次打开。
//
// 从启动参数得到的描述符不一定带 close-on-exec，这里先给它设上；之后实际收发用的是 net.FileConn 复制出来的
// 另一个描述符（Go 新建的一律带 close-on-exec）。两个都不会被 Runner 启动的子进程继承。
func FromFD(fd int) (*Store, error) {
	if fd < 3 {
		return nil, fmt.Errorf("--identity-fd 的编号不能小于 3（0、1、2 是标准输入输出），收到 %d", fd)
	}
	f := os.NewFile(uintptr(fd), "identity-channel")
	if f == nil {
		return nil, errors.New("--identity-fd 指向的描述符不存在")
	}
	if err := setCloseOnExec(f); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("给身份通道的描述符设置 close-on-exec 失败：%w", err)
	}
	conn, err := net.FileConn(f)
	if err != nil {
		what := describeFD(f)
		_ = f.Close()
		return nil, fmt.Errorf("--identity-fd 指向的不是套接字（身份通道必须是一对套接字的一端，不能是管道）：%s", what)
	}
	uc, ok := conn.(*net.UnixConn)
	if !ok || !isStream(uc) {
		_ = conn.Close()
		_ = f.Close()
		return nil, errors.New("--identity-fd 指向的不是一对字节流套接字的一端（身份通道必须是一对套接字，不能是管道或数据报套接字）")
	}
	s := &Store{wire: conn, hold: f, closed: make(chan struct{})}
	go s.watch()
	return s, nil
}

// describeFD：FromFD 拿到的描述符实际是什么（它不是套接字时 FromFD 拒绝启动，原因里要说清楚）。
// 只说它是哪一类，不带上系统调用的原始报错——那一串里带着 Go 内部起的名字，对看日志的人没有用。
func describeFD(f *os.File) string {
	st, err := f.Stat()
	if err != nil {
		return "无法查看它是什么"
	}
	m := st.Mode()
	switch {
	case m&os.ModeNamedPipe != 0:
		return "它是管道"
	case m.IsRegular():
		return "它是普通文件"
	case m&os.ModeDevice != 0:
		return "它是设备文件"
	case m.IsDir():
		return "它是目录"
	}
	return "它是别的不受支持的描述符"
}

// isStream：这条连接是不是本机字节流套接字（socketpair 的一端）。
func isStream(uc *net.UnixConn) bool {
	return uc.RemoteAddr() != nil && strings.HasPrefix(uc.LocalAddr().Network(), "unix") &&
		uc.LocalAddr().Network() != "unixgram" && uc.LocalAddr().Network() != "unixpacket"
}
