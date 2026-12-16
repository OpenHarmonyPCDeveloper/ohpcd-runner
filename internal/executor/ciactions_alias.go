// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/expr"
)

// 密钥别名（PROTOCOL §3.13「secrets 上下文」）：由作业级 uses（调用另一个工作流）展开出来的作业里，
// 写的是被调用的工作流里的密钥名；调用方用 jobs.<id>.secrets 传了什么，这个名字就取什么——
// {"secret": 名字}：这个作业拿到的仓库密钥里叫这个名字的那个（不分大小写）；{"value": 值}：不保密的
// 定值（调用方传的是字面量或不含密钥的表达式）。控制面在建 run 时算好、随任务下发，Runner 照着换。

const (
	maxSecretAliases     = 100  // 每个作业最多 100 个（同每个仓库的密钥数上限）
	maxSecretAliasChars  = 64   // 密钥名的长度上限（同仓库密钥）
	maxSecretValue4Alias = 4096 // 定值的长度上限
)

var secretAliasNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

type secretAlias struct {
	isValue bool
	secret  string // {"secret": 名字}
	value   string // {"value": 值}
}

// parseSecretAliases：payload.job.secret_aliases → 密钥别名。没写就是 nil；写了形状不对是任务级失败。
func parseSecretAliases(raw any) (map[string]secretAlias, error) {
	if raw == nil {
		return nil, nil
	}
	m, ok := raw.(map[string]any)
	if !ok || len(m) > maxSecretAliases {
		return nil, Fail(fmt.Sprintf(
			"job.secret_aliases 必须是对象（密钥名 → {secret: 名字} 或 {value: 值}），最多 %d 个", maxSecretAliases))
	}
	out := make(map[string]secretAlias, len(m))
	for name, item := range m {
		at := "job.secret_aliases." + name
		if !secretAliasNameRe.MatchString(name) || len(name) > maxSecretAliasChars {
			return nil, Fail(fmt.Sprintf(
				"%s：密钥名只能由字母、数字、下划线组成，不以数字开头，最长 %d 个字符", at, maxSecretAliasChars))
		}
		obj, ok := item.(map[string]any)
		if !ok {
			return nil, Fail(at + " 必须是 {secret: 名字} 或 {value: 值}")
		}
		secret, hasSecret := obj["secret"].(string)
		value, hasValue := obj["value"].(string)
		switch {
		case len(obj) != 1 || hasSecret == hasValue:
			return nil, Fail(at + " 必须是 {secret: 名字} 或 {value: 值}")
		case hasSecret:
			if !secretAliasNameRe.MatchString(secret) || len(secret) > maxSecretAliasChars {
				return nil, Fail(at + ".secret：仓库密钥的名字只能由字母、数字、下划线组成，不以数字开头")
			}
			out[name] = secretAlias{secret: secret}
		default:
			if len(value) > maxSecretValue4Alias {
				return nil, Fail(fmt.Sprintf("%s.value 太长（最多 %d 个字符）", at, maxSecretValue4Alias))
			}
			out[name] = secretAlias{isValue: true, value: value}
		}
	}
	return out, nil
}

// applySecretAliases 按别名改写这个作业的 secrets 上下文：别名指到的名字放对应的值。指到仓库密钥而这个
// 作业没有拿到那个密钥时放空串（同 GitHub：没传的密钥是空的）——哪怕仓库里正好有一个同名的密钥，被调用
// 的工作流也看不到它。定值不保密：不登记打码（打码器登记的是任务拿到的仓库密钥的值，见 execute）。
// 先全部查好再写入：别名指到的名字只在任务拿到的仓库密钥里找，不会撞上另一个别名刚写进去的值。
func applySecretAliases(secrets *expr.Object, aliases map[string]secretAlias) {
	names := sortedKeys(aliases)
	values := make(map[string]string, len(names))
	for _, name := range names {
		if aliases[name].isValue {
			values[name] = aliases[name].value
		} else {
			values[name] = lookupSecret(secrets, aliases[name].secret)
		}
	}
	for _, name := range names {
		secrets.Set(name, values[name])
	}
}

// lookupSecret 在 secrets 上下文里按名字找仓库密钥（不分大小写，同 GitHub）。只差大小写的两个名字里
// 先写入的为准（按名字排序写入，结果是确定的）。没有 → 空串。
func lookupSecret(secrets *expr.Object, name string) string {
	for i := 0; i < secrets.Len(); i++ {
		if key, value := secrets.At(i); strings.EqualFold(key, name) {
			text, _ := value.(string)
			return text
		}
	}
	return ""
}
