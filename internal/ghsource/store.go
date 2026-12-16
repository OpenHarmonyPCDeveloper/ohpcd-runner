// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package ghsource

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// CredentialFileName 是登记结果在状态目录下的文件名。
const CredentialFileName = "github.json"

// CredentialFile 是落盘的登记（文件模式）：登记结果加上长期私钥。
//
// 登记令牌一小时后失效，而登记本身要用到 runner 被删除为止，所以登记结果要跨次运行保存：
// 换访问令牌要用的客户端编号与私钥，以及取任务用的地址。官方客户端的做法相同（.credentials）。
// 文件权限 0600，只有运行 Runner 的用户读得到；作业进程与 Runner 是同一个用户时也读得到它——
// 与工位令牌的文件模式是同一个限制（见文档「已知限制」）。
type CredentialFile struct {
	Registration
	PrivateKey string    `json:"private_key"` // PKCS#8、base64
	SavedAt    time.Time `json:"saved_at"`
}

// ErrUnusableCredential：状态目录里的登记文件读不出来或不能用。
var ErrUnusableCredential = errors.New("状态目录里的 GitHub 登记文件不能用")

// credentialFileMax 是登记文件的大小上限：登记结果加一把长期私钥只有几 KiB，比这大得多就不是这个文件。
const credentialFileMax = 64 << 10

// SaveRegistration 把登记结果与私钥写到 path（0600）；path 已经存在时覆盖。
// 先写临时文件再改名：进程中途退出不会留下半个文件。临时文件的名字带随机后缀、以只建新文件的方式创建，
// 同一个目录下的其他进程既猜不到名字，也没法抢先把一个符号链接放在那里。改名之后同步目录项（见 syncDirectory）。
func SaveRegistration(path string, reg *Registration, key *Key) error {
	if err := reg.validate(); err != nil {
		return err
	}
	encoded, err := key.PrivateKeyPKCS8()
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(CredentialFile{Registration: *reg, PrivateKey: encoded, SavedAt: time.Now().UTC()}, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, werr := f.Write(append(b, '\n'))
	if werr == nil {
		werr = f.Sync()
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil && runtime.GOOS != "windows" {
		werr = os.Chmod(tmp, 0o600)
	}
	if werr != nil {
		_ = os.Remove(tmp)
		return werr
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	syncDirectory(dir)
	return nil
}

// syncDirectory 在改名之后同步目录项：断电时登记结果不会落空——那时登记令牌已经删掉、GitHub 上已经有这个 runner，
// 登记结果丢了就只能到 GitHub 上删掉它再重新登记。只是尽力而为：有些文件系统不支持同步目录，登记文件本身已经写好并
// 同步过，不能因为这一步把保存好的登记报成失败。Windows 上不打开目录。
func syncDirectory(dir string) {
	if runtime.GOOS == "windows" {
		return
	}
	if f, err := os.Open(dir); err == nil {
		_ = f.Sync()
		_ = f.Close()
	}
}

// LoadRegistration 读回登记结果与私钥。文件不存在时返回的两个指针都是空，表示还没有登记。
// 文件不是普通文件、比登记文件该有的大小大得多时不去读它。
func LoadRegistration(path string) (*Registration, *Key, error) {
	st, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%w：不是普通文件：%s", ErrUnusableCredential, path)
	}
	if st.Size() > credentialFileMax {
		return nil, nil, fmt.Errorf("%w：文件过大（%d 字节）：%s", ErrUnusableCredential, st.Size(), path)
	}
	if runtime.GOOS != "windows" && st.Mode().Perm()&0o077 != 0 {
		return nil, nil, fmt.Errorf("%w：权限过宽（%o），应为 0600：%s", ErrUnusableCredential, st.Mode().Perm()&0o777, path)
	}
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	defer f.Close()
	// 打开之后再限一次读入的量：查过大小之后文件又变大也读不进来多少
	b, err := io.ReadAll(io.LimitReader(f, credentialFileMax+1))
	if err != nil {
		return nil, nil, err
	}
	if len(b) > credentialFileMax {
		return nil, nil, fmt.Errorf("%w：文件过大：%s", ErrUnusableCredential, path)
	}
	var cf CredentialFile
	if err := json.Unmarshal(b, &cf); err != nil {
		return nil, nil, fmt.Errorf("%w：不是合法 JSON：%s", ErrUnusableCredential, path)
	}
	if err := cf.Registration.validate(); err != nil {
		return nil, nil, fmt.Errorf("%w—— %v", ErrUnusableCredential, err)
	}
	key, err := ParseKey(cf.PrivateKey)
	if err != nil {
		return nil, nil, fmt.Errorf("%w—— %v", ErrUnusableCredential, err)
	}
	reg := cf.Registration
	return &reg, key, nil
}

// validate 核对登记结果里的必要项：两种流程都要有客户端编号与换令牌的地址，新流程还要有取消息的地址，
// 旧流程还要有租户地址与 runner 池。各个地址都要合规矩（见 serviceBase）：登记文件被改坏时不拿它去连。
func (r *Registration) validate() error {
	switch {
	case r.Endpoint.RepoURL == "" || r.Endpoint.APIBase == "":
		return errors.New("没有登记到的仓库")
	case r.RunnerID == 0 || r.Name == "":
		return errors.New("没有 runner 编号或名字")
	case r.ClientID == "" || r.AuthURL == "":
		return errors.New("没有换访问令牌用的客户端编号或地址")
	}
	for _, u := range []struct{ what, raw string }{
		{"换访问令牌的地址", r.AuthURL},
		{"取消息的地址", r.ServerURL},
		{"租户地址", r.TenantURL},
	} {
		if u.raw == "" {
			continue
		}
		if err := serviceBase(u.raw); err != nil {
			return fmt.Errorf("%s%s", u.what, err)
		}
	}
	switch r.Flow {
	case FlowV2:
		if r.ServerURL == "" {
			return errors.New("没有取消息的地址")
		}
	case FlowLegacy:
		if r.TenantURL == "" || r.PoolID == 0 {
			return errors.New("没有租户地址或 runner 池")
		}
	default:
		return fmt.Errorf("不认识的流程 %q", r.Flow)
	}
	return nil
}

// serviceBase 是登记结果里的各个服务地址都要满足的：https（本机回环地址可以是 http）、有主机名、不带用户名口令。
// 不像 serviceURL 那样拒绝查询串与片段：这里防的是登记文件被改成明文连接或者别的协议，不是地址的完整写法。
func serviceBase(raw string) error {
	u, err := url.Parse(raw)
	switch {
	case err != nil || u.Host == "" || u.User != nil:
		return errors.New("应当是一个不带用户名口令的 https 地址")
	case u.Scheme != "https" && !(u.Scheme == "http" && loopbackHost(u.Hostname())):
		return errors.New("应当是一个 https 地址")
	}
	return nil
}
