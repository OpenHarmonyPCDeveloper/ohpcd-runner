// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package isolation

// Select：只有工作目录后端，按平台默认级别登记；显式指定只能往低报。
func Select(opt SelectOptions) (Backend, Assessment, error) {
	b, err := New(opt.WorkRoot, opt.BasePath, opt.Isolation, opt.PlatformLevel)
	if err != nil {
		return nil, Assessment{}, err
	}
	b.SetSeal(opt.SealProgram, opt.NoSeal)
	return b, Assessment{Backend: b.Kind(), Level: b.Level()}, nil
}
