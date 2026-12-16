// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package protocol

import "strings"

// 两种只给 ci.actions 作业用的密钥（PROTOCOL §3.10）：仓库密钥与环境密钥。它们在认领响应 grants[].label
// 里各有一个前缀，任务开始前把这样的标签一次换齐，按密钥名进入 secrets 上下文。
const (
	// RepoSecretLabelPrefix 是仓库密钥的开头：标签写成 repo:<仓库 id>:<密钥名>。
	RepoSecretLabelPrefix = "repo:"
	// EnvSecretLabelPrefix 是环境密钥的开头：标签写成 env:<环境 id>:<密钥名>。只发给写了这个环境、
	// 并且环境的保护规则都通过了的作业；与仓库密钥同名时以环境密钥为准。
	EnvSecretLabelPrefix = "env:"
)

// ParseSecretLabel 解析仓库密钥或环境密钥的标签，返回种类、编号与密钥名。
// 种类是 "repo" 或 "env"，编号是仓库 id 或环境 id；不是这两种写法时 ok 为 false。
func ParseSecretLabel(label string) (kind, id, name string, ok bool) {
	if id, name, ok = parseScopedLabel(label, RepoSecretLabelPrefix); ok {
		return "repo", id, name, true
	}
	if id, name, ok = parseScopedLabel(label, EnvSecretLabelPrefix); ok {
		return "env", id, name, true
	}
	return "", "", "", false
}

// ParseRepoSecretLabel 解析仓库密钥的标签，返回仓库 id 与密钥名；不是这个写法时 ok 为 false。
func ParseRepoSecretLabel(label string) (repoID, name string, ok bool) {
	return parseScopedLabel(label, RepoSecretLabelPrefix)
}

// ParseEnvSecretLabel 解析环境密钥的标签，返回环境 id 与密钥名；不是这个写法时 ok 为 false。
func ParseEnvSecretLabel(label string) (envID, name string, ok bool) {
	return parseScopedLabel(label, EnvSecretLabelPrefix)
}

// parseScopedLabel 解析 <前缀><编号>:<密钥名>：编号与密钥名都不能为空，密钥名里不能再有冒号。
func parseScopedLabel(label, prefix string) (id, name string, ok bool) {
	rest, found := strings.CutPrefix(label, prefix)
	if !found {
		return "", "", false
	}
	id, name, found = strings.Cut(rest, ":")
	if !found || id == "" || name == "" || strings.Contains(name, ":") {
		return "", "", false
	}
	return id, name, true
}
