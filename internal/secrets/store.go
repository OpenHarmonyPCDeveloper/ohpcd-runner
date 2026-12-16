// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

// Package secrets：工位身份的持久化。
//
// 协议要求 worker_token「存平台密钥库」。没有平台密钥库的环境（Linux 服务、鸿蒙沙箱）用等价做法：
// 专用目录 + 0600 文件；读取时校验权限，过宽就拒绝使用（宁可不起来，也不读一个别人也能读的令牌）。
// 文件是状态目录下的 worker.json。
package secrets

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// identityFileMax 是身份文件的大小上限：一份身份只有几百字节，比这大得多就不是这个文件。
const identityFileMax = 64 << 10

// Identity 是注册后保存的身份。
type Identity struct {
	WorkerID             string  `json:"worker_id"`
	TenantID             string  `json:"tenant_id"`
	WorkerToken          string  `json:"worker_token"`
	ExpiresAt            string  `json:"expires_at"`
	HeartbeatIntervalSec float64 `json:"heartbeat_interval_sec"`
	// RenewBeforeSec：剩余有效期不足这么多秒就该续期（PROTOCOL §3.12，注册 / 续期响应里的 renew_before_sec）。
	// 0 = 服务端没给，按 6 小时理解；旧身份文件没有这一项。
	RenewBeforeSec int    `json:"renew_before_sec,omitempty"`
	Hostname       string `json:"hostname"`
	// IsolationLevel：登记时自评的隔离级别。启动时与现在的自评不一致就得重新注册（控制面按它派任务）。
	IsolationLevel string `json:"isolation_level"`
	Version        string `json:"version"`
	RegisteredAt   string `json:"registered_at"`
	// RegFingerprint 是登记参数（主机名 / 协议版本 / 隔离级别 / 任务类型 / 能力 / 并发）的指纹。
	// 启动时与现在的配置比对：不一致说明控制面那边的登记已经过时，必须重新注册。
	// 早期的身份文件没有这一项（空串）→ 同样按需要重新注册处理。
	RegFingerprint string `json:"reg_fingerprint,omitempty"`
	// ControlEndpoint 是登记这份身份时用的控制面地址：协议、主机、端口（协议://主机[:端口]），不带路径、
	// 查询串与用户信息。启动时与现在配置的控制面地址比较，不一致就不加载这份身份——改了控制面地址之后，
	// 不能把原来那个控制面签发的工位令牌发给新的地址。旧的身份记录没有这一项（空串），同样按不一致处理。
	ControlEndpoint string `json:"control_endpoint,omitempty"`
}

// ErrUnusable：身份文件存在但不可用（旧格式 / 损坏 / 权限过宽）。调用方按「需要重新注册」处理。
var ErrUnusable = errors.New("工位身份文件不可用")

// Store 是工位身份的保存方式：文件模式写进状态目录里的文件；身份通道模式只放在内存里，由宿主应用保管。
type Store interface {
	// Load 返回身份；没有文件返回 (nil, nil)；不可用返回 ErrUnusable 包裹的错误。
	Load() (*Identity, error)
	Save(*Identity) error
	Clear() error
}

// AsideStore 是能把当前的身份记录挪开留底的存储（文件模式）：控制面地址变了、旧身份不再使用时，
// 把它改名留底而不是直接删掉。通道模式的存储不实现它（原来那个控制面的身份留在工位应用里，Runner 不去动它）。
type AsideStore interface {
	Store
	Aside() error
}

func validate(id *Identity) error {
	for k, v := range map[string]string{
		"worker_id": id.WorkerID, "tenant_id": id.TenantID, "worker_token": id.WorkerToken,
		"expires_at": id.ExpiresAt, "hostname": id.Hostname, "isolation_level": id.IsolationLevel,
	} {
		if strings.TrimSpace(v) == "" {
			return fmt.Errorf("%w：缺少 %s", ErrUnusable, k)
		}
	}
	if id.HeartbeatIntervalSec <= 0 {
		return fmt.Errorf("%w：heartbeat_interval_sec 非法", ErrUnusable)
	}
	return nil
}

// MemoryStore 用于测试。
type MemoryStore struct{ id *Identity }

func (m *MemoryStore) Load() (*Identity, error) { return m.id, nil }
func (m *MemoryStore) Save(id *Identity) error {
	c := *id
	m.id = &c
	return nil
}
func (m *MemoryStore) Clear() error { m.id = nil; return nil }

// FileStore：状态目录下的 JSON 文件。
type FileStore struct{ Path string }

func (f *FileStore) Load() (*Identity, error) {
	st, err := os.Lstat(f.Path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	// 路径本身是符号链接时不读：读的必须是状态目录里的这个文件，不能是链接指到的别处（与 GitHub 登记文件的做法相同）
	if st.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w：是符号链接：%s", ErrUnusable, f.Path)
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%w：不是普通文件：%s", ErrUnusable, f.Path)
	}
	if st.Size() > identityFileMax {
		return nil, fmt.Errorf("%w：文件过大（%d 字节）：%s", ErrUnusable, st.Size(), f.Path)
	}
	if !isWindows() && st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%w：权限过宽（%o），应为 0600：%s", ErrUnusable, st.Mode().Perm()&0o777, f.Path)
	}
	file, err := os.Open(f.Path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer file.Close()
	// 打开之后再按打开到的那个文件核对一次，并把读入的量限住：查过之后文件被换掉或变大也读不进来多少
	st, err = file.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%w：不是普通文件：%s", ErrUnusable, f.Path)
	}
	if !isWindows() && st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%w：权限过宽（%o），应为 0600：%s", ErrUnusable, st.Mode().Perm()&0o777, f.Path)
	}
	b, err := io.ReadAll(io.LimitReader(file, identityFileMax+1))
	if err != nil {
		return nil, err
	}
	if len(b) > identityFileMax {
		return nil, fmt.Errorf("%w：文件过大：%s", ErrUnusable, f.Path)
	}
	var id Identity
	if err := json.Unmarshal(b, &id); err != nil {
		return nil, fmt.Errorf("%w：不是合法 JSON：%s", ErrUnusable, f.Path)
	}
	if err := validate(&id); err != nil {
		return nil, fmt.Errorf("%w（%s）", err, f.Path)
	}
	return &id, nil
}

func (f *FileStore) Save(id *Identity) error {
	if err := validate(id); err != nil {
		return err
	}
	dir := filepath.Dir(f.Path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(id, "", "  ")
	if err != nil {
		return err
	}
	// 先写临时文件再改名：进程中途退出不会留下半个令牌文件。临时文件的名字带随机后缀、以只建新文件的方式创建，
	// 同一个目录下的其他进程既猜不到名字，也没法抢先把一个符号链接放在那里。改名之后同步目录项（见 syncDirectory）。
	file, err := os.CreateTemp(dir, filepath.Base(f.Path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := file.Name()
	_, werr := file.Write(append(b, '\n'))
	if werr == nil {
		werr = file.Sync()
	}
	if cerr := file.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil && !isWindows() {
		werr = os.Chmod(tmp, 0o600)
	}
	if werr != nil {
		_ = os.Remove(tmp)
		return werr
	}
	if err := os.Rename(tmp, f.Path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	syncDirectory(dir)
	return nil
}

// syncDirectory 在改名之后同步目录项：断电时刚登记的身份不会落空（落空了就得重新录入票据）。只是尽力而为：
// 有些文件系统不支持同步目录，身份文件本身已经写好并同步过，不能因为这一步把保存好的身份报成失败。Windows 上不打开目录。
func syncDirectory(dir string) {
	if runtime.GOOS == "windows" {
		return
	}
	if f, err := os.Open(dir); err == nil {
		_ = f.Sync()
		_ = f.Close()
	}
}

func (f *FileStore) Clear() error {
	if err := os.Remove(f.Path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// PrevSuffix 是留底文件的后缀：worker.json 改名成 worker.json.prev，只保留最近一份。
const PrevSuffix = ".prev"

// Aside 把当前的身份文件改名留底（worker.json.prev），原来那份留底被替换；没有文件时什么也不做。
func (f *FileStore) Aside() error {
	prev := f.Path + PrevSuffix
	if _, err := os.Stat(f.Path); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if err := os.Remove(prev); err != nil && !os.IsNotExist(err) {
		return err
	}
	return os.Rename(f.Path, prev)
}

// IsUnusable 判断 err 是否「身份文件不可用」。
func IsUnusable(err error) bool { return errors.Is(err, ErrUnusable) }

// TTL 返回身份距过期的剩余时间；解析失败返回负数。
func (id *Identity) TTL() time.Duration {
	t, err := time.Parse(time.RFC3339, id.ExpiresAt)
	if err != nil {
		return -time.Hour
	}
	return time.Until(t)
}

// HostIDFile 是主机名缺省值用的稳定随机 id 文件名（主机名是 localhost 的设备——比如鸿蒙——必须有
// 一个跨重启不变的 id，否则每次启动都注册成新工位）。
const HostIDFile = "host-id"

// StableHostID 读取（没有就生成）状态目录里的稳定 id，返回 12 位十六进制。
func StableHostID(stateDir string) (string, error) {
	p := filepath.Join(stateDir, HostIDFile)
	if b, err := os.ReadFile(p); err == nil {
		if s := strings.TrimSpace(string(b)); len(s) >= 8 {
			return s, nil
		}
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return "", err
	}
	raw := make([]byte, 6)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	s := hex.EncodeToString(raw)
	if err := os.WriteFile(p, []byte(s+"\n"), 0o600); err != nil {
		return s, nil // 写不进去也先用这一次的值
	}
	return s, nil
}
