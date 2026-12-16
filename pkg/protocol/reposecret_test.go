// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package protocol

import "testing"

// 仓库密钥（repo:<仓库 id>:<密钥名>）与环境密钥（env:<环境 id>:<密钥名>）的标签：两种前缀各认各的，
// 写法不全（缺编号、缺名字、名字里带冒号）的都不是。
func TestParseSecretLabels(t *testing.T) {
	const repo = "11111111-1111-4111-8111-111111111111"
	const env = "22222222-2222-4222-8222-222222222222"
	cases := []struct {
		label string
		kind  string // "" = 不是这两种密钥
		id    string
		name  string
	}{
		{"repo:" + repo + ":TOKEN", "repo", repo, "TOKEN"},
		{"env:" + env + ":DEPLOY_KEY", "env", env, "DEPLOY_KEY"},
		{"repo:" + repo, "", "", ""},
		{"env:" + env + ":", "", "", ""},
		{"env:" + env + ":A:B", "", "", ""},
		{"env::TOKEN", "", "", ""},
		{"repo:repo:" + repo + ":TOKEN", "", "", ""},
		{"npm-token", "", "", ""},
		{"", "", "", ""},
	}
	for _, c := range cases {
		kind, id, name, ok := ParseSecretLabel(c.label)
		if ok != (c.kind != "") || kind != c.kind || id != c.id || name != c.name {
			t.Errorf("ParseSecretLabel(%q) = %q, %q, %q, %v，want %q, %q, %q, %v",
				c.label, kind, id, name, ok, c.kind, c.id, c.name, c.kind != "")
		}
		repoID, repoName, repoOK := ParseRepoSecretLabel(c.label)
		if repoOK != (c.kind == "repo") || (repoOK && (repoID != repo || repoName != c.name)) {
			t.Errorf("ParseRepoSecretLabel(%q) = %q, %q, %v", c.label, repoID, repoName, repoOK)
		}
		envID, envName, envOK := ParseEnvSecretLabel(c.label)
		if envOK != (c.kind == "env") || (envOK && (envID != env || envName != c.name)) {
			t.Errorf("ParseEnvSecretLabel(%q) = %q, %q, %v", c.label, envID, envName, envOK)
		}
	}
}
