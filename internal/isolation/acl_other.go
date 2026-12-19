// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package isolation

// resetACLs 见 cleanup.go 的 restoreOwnerAccess。类 Unix 上没有这一组访问控制：这里不做什么，直接说没做过。
func resetACLs(string) bool { return false }
