// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package isolation

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/config"
)

// Select 启动时选后端并自评：工位登记的 isolation_level 来自这里的实测，不是配置写死的。
//
// Linux 上有 bwrap 就试 bwrap 后端（命名空间探针过了才采用）；没装 / 探针没过 → 工作目录后端。
// 显式指定的级别高于自评结果 → 配置错误（不得虚报）。WorkspaceOnly 时不试 bwrap 后端。
func Select(opt SelectOptions) (Backend, Assessment, error) {
	a := Assessment{}
	// 任务目录是作业步骤的当前目录，交给作业步骤的路径都从工作目录算出来，所以工作目录先换成绝对路径
	// （相对的工作目录在鸿蒙电脑上试过：第一个 run 步骤找不到自己的脚本，退出码 127）。
	if opt.WorkRoot != "" {
		abs, err := filepath.Abs(opt.WorkRoot)
		if err != nil {
			return nil, a, err
		}
		opt.WorkRoot = abs
	}
	wb, err := New(opt.WorkRoot, opt.BasePath, "auto", opt.PlatformLevel)
	if err != nil {
		return nil, a, err
	}
	// 工作目录后端启动的作业步骤经 ohpcd-runner seal 装系统调用过滤；bwrap 后端有自己的内核边界，不做这一步
	wb.SetSeal(opt.SealProgram, opt.NoSeal)
	var backend Backend = wb
	a = Assessment{Backend: backend.Kind(), Level: backend.Level()}
	if opt.Isolation == "" {
		opt.Isolation = "auto" // 调用方没给就是 auto，别当成「显式指定了一个空级别」
	}
	opt.Limits = opt.Limits.WithDefaults()

	switch {
	case opt.WorkspaceOnly:
		// 只用工作目录后端：不试 bwrap 后端，自评结果里也不写它
	case opt.BwrapPath == "" && !exists("/usr/bin/bwrap"):
		a.Notes = append(a.Notes, "本机没有 /usr/bin/bwrap：按工作目录后端登记")
	default:
		b, err := NewBwrap(opt.WorkRoot, opt.BasePath, opt.Limits)
		if err == nil {
			if opt.BwrapPath != "" {
				b.bwrapPath = opt.BwrapPath
			}
			if opt.SystemdRunPath != "" {
				b.systemdRunPath = opt.SystemdRunPath
			}
			err = b.Init()
		}
		if err == nil {
			var caps Caps
			var detail map[string]string
			caps, detail, err = b.SelfCheck(context.Background())
			switch {
			case err != nil:
				a.Notes = append(a.Notes, "bwrap 自评失败，按工作目录后端登记："+err.Error())
			case !caps.Namespaces:
				a.Notes = append(a.Notes, "bwrap 命名空间探针未通过，按工作目录后端登记")
			default:
				backend = b
				a = Assessment{Backend: b.Kind(), Level: b.Level(), Caps: caps, Detail: detail}
				if b.Level() != Strong {
					a.Notes = append(a.Notes, fmt.Sprintf("bwrap 自评只到 %s：namespaces=%t cgroup_limits=%t network_isolated=%t",
						b.Level(), caps.Namespaces, caps.CgroupLimits, caps.NetworkIsolated))
				}
				// 启动信号收不到的机器上（见 bwrap_args.go 的 sandboxStartWrapper）：沙箱是否启动只能按标准错误判断，
				// 作业自己打印的 bwrap 报错行仍会被当成沙箱启动失败（安全审计 R-08 的问题在这台机器上没有解决）
				if !b.usesStartSignal() {
					a.Notes = append(a.Notes, "这台机器上没有收到沙箱里的启动信号：沙箱是否启动按标准错误里 bwrap 的报错行判断，作业伪造的这类报错行仍会被当成沙箱启动失败")
				}
			}
		} else {
			a.Notes = append(a.Notes, "bwrap 后端初始化失败，按工作目录后端登记："+err.Error())
		}
	}

	if opt.Isolation != "auto" {
		if Rank(opt.Isolation) > Rank(backend.Level()) {
			return nil, a, fmt.Errorf("%w：本机自评隔离级别只到 %s（%s），不能登记 %s——不得虚报",
				config.ErrConfig, backend.Level(), backend.Kind(), opt.Isolation)
		}
		backend.SetLevel(opt.Isolation)
	}
	if err := privateWorkRoot(opt.WorkRoot); err != nil {
		return nil, a, err
	}
	a.Level = backend.Level()
	return backend, a, nil
}

// privateWorkRoot 保证工作目录只让本用户进出：任务目录里有作业的输出、步骤脚本（可能带着密钥明文）和结果文件，
// 作业生成的文件是通常的 0644，别的用户能进工作目录就读得到。新建的目录是 0700；管理员事先建好的目录权限过宽
// （组或其他用户能进）时收紧到 0700。工作目录必须是运行 Runner 的用户自己的（里面只有它的任务目录），
// 收紧不了说明它是别人的目录，这时不启动。
func privateWorkRoot(workRoot string) error {
	if err := os.MkdirAll(workRoot, 0o700); err != nil {
		return err
	}
	st, err := os.Stat(workRoot)
	if err != nil {
		return err
	}
	if st.Mode().Perm()&0o077 == 0 {
		return nil
	}
	if err := os.Chmod(workRoot, 0o700); err != nil {
		return fmt.Errorf("工作目录 %s 的权限是 %o，组或其他用户能进出，应当是 0700；收紧没有成功—— %w",
			workRoot, st.Mode().Perm()&0o777, err)
	}
	return nil
}
