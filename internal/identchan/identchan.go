// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

// Package identchan：Runner 与工位应用之间的身份通道（设计稿第 5 节）。
//
// 工位应用把工位令牌存进系统密钥库，启动 Runner 时把一对 AF_UNIX 套接字的一端作为 3 号描述符交给 Runner。
// Runner 通过这条通道向工位应用取用、保存、清除身份和索取票据，自己不把令牌写到磁盘上。
//
// 报文：一行一个 JSON 对象，一问一答，应答带回相同的 id。
//
//	Runner 发出                               工位应用应答
//	{"id":1,"op":"load"}                      {"id":1,"ok":true,"identity":{…}} / {"id":1,"ok":true,"identity":null} / {"id":1,"ok":false,"error":"…"}
//	{"id":2,"op":"save","identity":{…}}       {"id":2,"ok":true}
//	{"id":3,"op":"clear"}                     {"id":3,"ok":true}
//	{"id":4,"op":"ticket"}                    {"id":4,"ok":true,"ticket":"…"} / {"id":4,"ok":true,"ticket":null}
//
// identity 的字段与文件模式下的身份记录相同。每次请求都有超时，每行有长度上限；读到文件结束、写入失败、
// 超时、对端发来没有对应请求的数据，都算「通道断开」：之后这个存储不再可用（Broken 返回 true），
// Runner 不再认领新任务，手上的任务跑完并上报之后以退出码 6 退出。
//
// 通道必须是一对套接字，不能是管道：同一个用户的作业进程能再次打开 Runner 手里的管道，套接字不能。
// 作业进程也不能经 /proc/<Runner 进程号>/fd 打开这条通道（2026-12-10 在真机上验证过）。
package identchan

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/secrets"
)

// ErrClosed：身份通道断开了。通道断开后各个操作的错误都能用 errors.Is 认出它。
var ErrClosed = errors.New("身份通道已断开")

const (
	// MaxLine 是一行报文的长度上限。
	MaxLine = 64 << 10
	// DefaultDeadline 是一次请求（含等待应答）的总时限的缺省值。
	DefaultDeadline = 10 * time.Second
)

// 操作名。
const (
	OpLoad   = "load"
	OpSave   = "save"
	OpClear  = "clear"
	OpTicket = "ticket"
)

// deadline 是现在生效的请求时限（测试里调短）。
var deadline = DefaultDeadline

// Wire 是通道的传输层：一条按字节流读写的连接。*net.UnixConn（真通道）与 net.Pipe 的两端（测试）都满足它。
type Wire interface {
	Read(p []byte) (int, error)
	Write(p []byte) (int, error)
	SetReadDeadline(t time.Time) error
	SetWriteDeadline(t time.Time) error
	Close() error
}

type request struct {
	ID       int               `json:"id"`
	Op       string            `json:"op"`
	Identity *secrets.Identity `json:"identity,omitempty"`
}

type response struct {
	ID       int               `json:"id"`
	OK       bool              `json:"ok"`
	Identity *secrets.Identity `json:"identity"`
	Ticket   *string           `json:"ticket"`
	Error    string            `json:"error,omitempty"`
}

// Store 是通道模式下的身份存储（实现 secrets.Store，另加取票据与查询通道状态）。
type Store struct {
	wire Wire
	// hold：FromFD 里包住原始描述符的文件对象。留着它是为了不被回收（回收时会把描述符关掉）。
	hold *os.File

	// opMu：一次只处理一个请求。
	opMu sync.Mutex
	// mu：通道的使用权。没有请求的时候由空闲监视（watch）拿着，阻塞在读上等对端关闭；有请求时要先把它叫醒。
	mu   sync.Mutex
	want atomic.Bool

	nextID int
	// err：通道断开的原因；一旦非空就不再恢复。它由 errMu 保护，不用 mu——空闲监视拿着 mu 阻塞在读上（对端不发东西时
	// 一直如此），Broken() 不能被它挡住：主循环每次认领之前都要问一次「通道断了没有」。
	err   error
	errMu sync.RWMutex
	// closed：通道断开时关闭。
	closed chan struct{}
}

// Wrap 把一条连接包成身份存储。空闲时有一个协程盯着这条连接，对端一关闭就能发现。
func Wrap(w Wire) *Store {
	s := &Store{wire: w, closed: make(chan struct{})}
	go s.watch()
	return s
}

// NewPipe 返回一条内存里的双向通道的两端：a 给 Runner，b 给工位应用（测试用）。
func NewPipe() (a, b Wire) {
	c1, c2 := net.Pipe()
	return c1, c2
}

// Closed 在通道断开时关闭。
func (s *Store) Closed() <-chan struct{} { return s.closed }

// Broken：通道是否已经断开。它不等通道的使用权（见 err 的说明），对端不发东西时也立刻返回。
func (s *Store) Broken() bool {
	return s.failure() != nil
}

// failure 是通道断开的原因；没有断开返回 nil。
func (s *Store) failure() error {
	s.errMu.RLock()
	defer s.errMu.RUnlock()
	return s.err
}

// failLocked 记下通道断开的原因（第一次调用时关上断开的信号并返回它；之后返回最初的原因）。调用方持有 mu。
func (s *Store) failLocked(err error) error {
	s.errMu.Lock()
	defer s.errMu.Unlock()
	if s.err == nil {
		s.err = fmt.Errorf("%w：%s", ErrClosed, err.Error())
		close(s.closed)
	}
	return s.err
}

// acquire 取得通道的使用权：空闲监视正在读的时候先把它叫醒。
func (s *Store) acquire() {
	if s.mu.TryLock() {
		return
	}
	s.want.Store(true)
	_ = s.wire.SetReadDeadline(time.Unix(1, 0)) // 让空闲监视的那次读取立刻返回
	s.mu.Lock()
	s.want.Store(false)
}

// watchWake：空闲监视的一次读取最多等这么久，到点就重新看一眼有没有请求在等通道（见 watch）。
const watchWake = time.Second

// watch：没有请求的时候盯着通道，读到文件结束（对端关了）就标记断开。
//
// 平时它拿着通道的使用权、阻塞在一次读取上。有请求要用通道时，请求方（acquire）置一个标志并把读的期限设到过去，
// 这次读取就带着「超时」返回；watch 看到标志就知道是请求方在等，于是让出。读到了数据说明对端在没有请求的时候发了东西，
// 按协议不该发生，按通道故障处理。
//
// 交接时着重注意两件事，漏了任何一件都会让请求永远等下去（请求方等使用权，这边等对端发东西）：
//   - 设期限之后要再看一次标志。请求方的「置标志、设期限」可能正好落在本协程「看了标志（没有请求）、还没设期限」的空当里，
//     随后设上的新期限会把它设的那个冲掉，那次读取就再也不会因为请求而返回。看完标志有请求在等就不读了，回去让出。
//   - 一次读取最多等 watchWake。读取超时只会是「请求方叫醒了它」或「到了重新看一眼的时候」，都不是通道断了，
//     从头再来就行；通道断了看的是文件结束和别的读取错误。
func (s *Store) watch() {
	var b [1]byte
	for {
		s.mu.Lock()
		if s.failure() != nil {
			s.mu.Unlock()
			return
		}
		if s.want.Load() {
			// 有请求在等通道的使用权：让给它，等它拿到之后再来
			s.mu.Unlock()
			for s.want.Load() {
				time.Sleep(time.Millisecond)
			}
			continue
		}
		_ = s.wire.SetReadDeadline(time.Now().Add(watchWake))
		if s.want.Load() {
			// 设期限之前刚有请求开始等，它设的期限被上面这一句改掉了：不读了，回去让出通道
			s.mu.Unlock()
			continue
		}
		n, err := s.wire.Read(b[:])
		if s.failure() == nil {
			switch {
			case n > 0:
				s.failLocked(errors.New("工位应用发来了没有对应请求的数据"))
			case err == nil, isTimeout(err):
				// 没有读到文件结束：重新来（下一次读取之前再看一遍有没有请求在等）
			default:
				s.failLocked(fmt.Errorf("读取失败：%s", err.Error()))
			}
		}
		s.mu.Unlock()
	}
}

func isTimeout(err error) bool {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	return errors.Is(err, os.ErrDeadlineExceeded)
}

// call 发一个请求、收一个应答。通道断开时返回的错误能用 errors.Is(err, ErrClosed) 认出来。
func (s *Store) call(op string, id *secrets.Identity) (*response, error) {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	s.acquire()
	defer s.mu.Unlock()
	if err := s.failure(); err != nil {
		return nil, err
	}
	s.nextID++
	req := request{ID: s.nextID, Op: op, Identity: id}
	line, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if err := s.wire.SetWriteDeadline(time.Now().Add(deadline)); err != nil {
		return nil, s.failLocked(err)
	}
	if _, err := s.wire.Write(append(line, '\n')); err != nil {
		return nil, s.failLocked(fmt.Errorf("写入失败：%s", err.Error()))
	}
	if err := s.wire.SetReadDeadline(time.Now().Add(deadline)); err != nil {
		return nil, s.failLocked(err)
	}
	data, err := readLine(s.wire, MaxLine)
	if err != nil {
		return nil, s.failLocked(fmt.Errorf("等待应答失败：%s", err.Error()))
	}
	var resp response
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, s.failLocked(errors.New("应答不是合法的 JSON"))
	}
	if resp.ID != req.ID {
		return nil, s.failLocked(fmt.Errorf("应答的编号对不上（发出 %d，收到 %d）", req.ID, resp.ID))
	}
	return &resp, nil
}

// readLine 读到换行为止；超过 max 字节还没有换行就报错。
func readLine(w Wire, max int) ([]byte, error) {
	var buf []byte
	chunk := make([]byte, 4096)
	for {
		n, err := w.Read(chunk)
		buf = append(buf, chunk[:n]...)
		if i := bytes.IndexByte(buf, '\n'); i >= 0 {
			return buf[:i], nil
		}
		if len(buf) > max {
			return nil, fmt.Errorf("对端发来的数据超过 %d 字节", max)
		}
		if err != nil {
			return nil, err
		}
	}
}

// Load 取出工位应用保存的身份；没有身份返回 (nil, nil)。
func (s *Store) Load() (*secrets.Identity, error) {
	resp, err := s.call(OpLoad, nil)
	if err != nil {
		return nil, err
	}
	if !resp.OK {
		// 工位应用这边出的问题（密钥库读不了等）：算身份不可用，不算通道断开
		return nil, fmt.Errorf("%w：工位应用取不出身份：%s", secrets.ErrUnusable, resp.Error)
	}
	return resp.Identity, nil
}

// Save 把身份交给工位应用保存（工位应用先写进密钥库再应答）。
func (s *Store) Save(id *secrets.Identity) error {
	resp, err := s.call(OpSave, id)
	if err != nil {
		return err
	}
	if !resp.OK {
		return fmt.Errorf("工位应用没能保存身份：%s", resp.Error)
	}
	return nil
}

// Clear 让工位应用删掉保存的身份。
func (s *Store) Clear() error {
	resp, err := s.call(OpClear, nil)
	if err != nil {
		return err
	}
	if !resp.OK {
		return fmt.Errorf("工位应用没能清除身份：%s", resp.Error)
	}
	return nil
}

// Ticket 向工位应用要一张一次性注册票据；没有返回 ("", nil)。
func (s *Store) Ticket() (string, error) {
	resp, err := s.call(OpTicket, nil)
	if err != nil {
		return "", err
	}
	if !resp.OK {
		return "", fmt.Errorf("工位应用给不出票据：%s", resp.Error)
	}
	if resp.Ticket == nil {
		return "", nil
	}
	return *resp.Ticket, nil
}
