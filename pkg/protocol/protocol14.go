// Copyright 2026 goblinrs
//
// SPDX-License-Identifier: Apache-2.0

package protocol

// 协议 1.4：工位级心跳里的两个可选字段（runner_version、cleaning），见 protocol/PROTOCOL.md §3.25。
// 与 1.0–1.3 兼容：1.0–1.3 的类型、字段名与取值都保留。
//
// 这里不带版本号常量：注册请求里报的是 ProtocolVersion13（"1.3"），因为控制面的登记只接受到 1.3，报 1.4 会被拒。
// 1.4 的两项都只出现在请求体里，不讲 1.4 的控制面读请求体时略过，所以报 1.3 是安全的
// （做法同 1.2，见 protocol12.go）。
//
// 这个包被控制面的 Go 模块复用，所以这里只加不减：已有的标识符一个都不动。

import "encoding/json"

// MarshalJSON 序列化心跳请求体。带任务号的心跳（给任务续租的那一种）里不带 1.4 的两个字段——它们说的是工位，
// 不是任务；调用方不必为此区分两种心跳，填了也不会发出去。其余字段按普通结构体的写法序列化。
func (b HeartbeatBody) MarshalJSON() ([]byte, error) {
	type plain HeartbeatBody // 不带方法：下面按普通结构体序列化，不会再回到这里
	p := plain(b)
	if p.TaskID != nil {
		p.RunnerVersion, p.Cleaning = "", false
	}
	return json.Marshal(p)
}
