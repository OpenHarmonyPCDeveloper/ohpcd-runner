// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

import "testing"

// 直连取源码（协议次版本 1.2）在解包之前按 SourceArchiveMaxBytes 拦一次，所以它必须与解包器自己的
// 「压缩后」上限是同一个数：两边不一样的话，要么直连放过去了一个解包器会拒收的包，要么提前拦掉了一个本来取得到的包。
func TestSourceArchiveMaxBytesMatchesExtractorLimit(t *testing.T) {
	if sourceArchiveLimits.compressed != SourceArchiveMaxBytes {
		t.Fatalf("SourceArchiveMaxBytes = %d，解包器的压缩后上限 = %d，两者必须相等", SourceArchiveMaxBytes, sourceArchiveLimits.compressed)
	}
	if SourceArchiveMaxBytes != 256<<20 {
		t.Errorf("PROTOCOL §3.15 / §3.23 规定压缩后上限是 256 MiB，现在是 %d 字节", SourceArchiveMaxBytes)
	}
}
