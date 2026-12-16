// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package task

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/config"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/executor"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/isolation"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/internal/testutil/fakecontrol"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/logx"
	"github.com/OpenHarmonyPCDeveloper/ohpcd-runner/pkg/protocol"
)

// 直连取源码（协议次版本 1.2，PROTOCOL §3.23）。全部不连外网：「托管平台」是一台本机的 https 测试服务器，
// 「控制面」是 fakecontrol。地址里带的凭据一律是明显的占位符（PLACEHOLDER-…），不是真实值。

const (
	directSHA      = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" // 测试用的提交号（40 位）
	directProvider = "example-forge"
	// 占位的限时凭据（不是真实值）
	placeholderTicket = "PLACEHOLDER-TICKET-VALUE"
	placeholderSig    = "PLACEHOLDER-SIG-VALUE"
)

// writeTarTo 把文件（名字 → 内容）按名字排序写成一个 tar。
func writeTarTo(w io.Writer, files map[string]string) error {
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	tw := tar.NewWriter(w)
	for _, n := range names {
		data := []byte(files[n])
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: n, Mode: 0o644, Size: int64(len(data))}); err != nil {
			return err
		}
		if _, err := tw.Write(data); err != nil {
			return err
		}
	}
	return tw.Close()
}

// tarGzOf 在内存里打一份 tar.gz。
func tarGzOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if err := writeTarTo(gz, files); err != nil {
		t.Fatal(err)
	}
	_ = gz.Close()
	return buf.Bytes()
}

// untarOf 解开一份 tar.gz，返回文件名 → 内容。
func untarOf(t *testing.T, raw []byte) map[string]string {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("不是 gzip：%v", err)
	}
	out := map[string]string{}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatalf("tar 读不出来：%v", err)
		}
		if h.Typeflag == tar.TypeReg {
			b, _ := io.ReadAll(tr)
			out[h.Name] = string(b)
		}
	}
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// directFixture：task 夹具之外，再起一台充当「代码托管平台」的 https 测试服务器。工位信任它的证书，
// 所以同一个客户端既走得了控制面（假控制面，明文 http），也直连得上它。假控制面手里另放一份源码包
// （relay），退回控制面转发时回的就是它——与直连取到的那份内容不同，凭内容就能分辨是谁取的。
// 处理函数在请求到来时才拿到夹具本身（第一个参数），所以用例可以按需要回夹具里的那份归档。
//
// 两个与允许名单有关的安排：
//   - 这台服务器不在缺省名单里（名单只有 github.com、codeload.github.com、atomgit.com），按工位设置的办法把一个主机名追加进去
//     （Deps.SourceHosts，就是 --source-hosts / OHPCD_RUNNER_SOURCE_HOSTS 传下来的那一项）：用例里的地址写 directHost，
//     夹具把这个主机名的连接接到本机这台服务器上。名单只收主机名，所以用例里的取源码地址一律写主机名，不写 IP 字面量。
//   - 证书对几个测试里要用的主机名也有效，而且地址里写的是主机名的，连接一律接到这台服务器上——所以用例里的地址
//     可以直接写缺省名单里的主机名（codeload.github.com …），请求不会出本机。
type directFixture struct {
	*fixture
	platform *httptest.Server
	url      string // 这台「托管平台」的地址，写的是主机名（https://<directHost>）：用例里的取源码地址由它拼出来
	relay    []byte
	files    map[string]string // 直连应该取到的那份归档里的文件
	archive  []byte            // 直连应该取到的那份归档
}

const (
	// directHost 是夹具里的「托管平台」的主机名，按工位设置的办法追加进允许名单。
	directHost = "forge.invalid"
	// deadHost 也追加进了允许名单，但夹具把它的连接接到本机一个没有服务的端口上——用例靠它试「连不上」。
	deadHost = "dead.invalid"
)

// platformHosts 是测试服务器的证书覆盖的主机名，加上用例里会写进地址的几个名字。
var platformHosts = []string{"codeload.github.com", "github.com", "atomgit.com", "forge.example", "git.example.com", directHost}

// platformCert 是这组测试里所有测试服务器共用的证书（每个测试进程现签一次，所以多台服务器之间跳转时用的也是同一张）：
// 对 platformHosts 与 127.0.0.1 都有效，只在这组测试里用。用 RSA 签名——本机 git 的 openssl 后端（见
// TestSourceDirectGitOverHTTPS）遇到用 EC 签的自签证书时核不过。
var platformCert = sync.OnceValue(func() tls.Certificate {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "ohpcd test platform"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames: platformHosts, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		panic(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		panic(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		panic(err)
	}
	cert, err := tls.X509KeyPair(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))
	if err != nil {
		panic(err)
	}
	cert.Leaf = leaf
	return cert
})

// newPlatformServer 起一台用 platformCert 的 https 测试服务器。
func newPlatformServer(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(h)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{platformCert()}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

// platformCAPEM 把测试服务器的证书写成 PEM 文件（返回路径），给本机的 git 当根证书用（http.sslCAInfo）。
func platformCAPEM(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "platform-ca.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: platformCert().Leaf.Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func newDirectFixture(t *testing.T, handler func(d *directFixture, w http.ResponseWriter, r *http.Request)) *directFixture {
	t.Helper()
	f := newFixture(t)
	d := &directFixture{
		fixture: f,
		relay:   tarGzOf(t, map[string]string{"FROM.txt": "control plane relay\n"}),
		files:   map[string]string{"README.md": "direct\n", "src/main.c": "int main(void){return 0;}\n"},
	}
	d.archive = tarGzOf(t, d.files)
	srv := newPlatformServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handler(d, w, r) }))
	d.platform = srv
	client, err := protocol.New(f.fc.URL, protocol.Options{CABundle: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})})
	if err != nil {
		t.Fatal(err)
	}
	tr, ok := client.HTTPClient().Transport.(*http.Transport)
	if !ok {
		t.Fatalf("控制面客户端的传输层应当是 *http.Transport，实际 %T", client.HTTPClient().Transport)
	}
	control := hostOf(f.fc.URL) // 假控制面的地址：照常连它自己
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		// 地址里是主机名的，接到本机这台测试服务器上（端口写什么都不影响）；deadHost 接到本机一个没有服务的端口上。
		// 是 IP 字面量的照常连——工位不向 IP 字面量取源码，所以这样连的只有假控制面。
		if host, _, err := net.SplitHostPort(addr); err == nil && net.ParseIP(host) == nil && addr != control {
			addr = srv.Listener.Addr().String()
			if host == deadHost {
				addr = "127.0.0.1:1"
			}
		}
		return net.Dial(network, addr)
	}
	f.deps.Client = client
	f.deps.SourceHosts = []string{directHost, deadHost} // 按工位设置的办法追加的两个主机名
	d.url = "https://" + directHost
	f.fc.Configure(func(s *fakecontrol.Server) { s.SourceArchive = d.relay })
	return d
}

// hostOf 取 https / http 地址里的主机名（连端口）。
func hostOf(raw string) string {
	return strings.TrimPrefix(strings.TrimPrefix(raw, "https://"), "http://")
}

// allow 把主机名追加进这台工位的直连允许名单（工位设置里的 --source-hosts）。
func (d *directFixture) allow(hosts ...string) {
	d.deps.SourceHosts = append(d.deps.SourceHosts, hosts...)
}

// run 认领一个任务：认领应答里的 source 就按 src 给（nil = 没有，照旧经控制面转发）。
func (d *directFixture) run(t *testing.T, id string, src *protocol.Source) (*run, func()) {
	t.Helper()
	claim := d.fc.HandOut(ciTask(id, nil))
	claim.Source = src
	r, cleanup := newRun(d.deps, claim)
	return r, cleanup
}

// readSource 取一次源码并读尽：返回字节、长度与错误。
func readSource(r *run, id string) ([]byte, int64, error) {
	body, n, err := r.fetchSource(context.Background(), id, executor.SourceSpec{Repository: "o/r", Ref: "main", Sha: directSHA})
	if body != nil {
		defer body.Close()
		b, rerr := io.ReadAll(body)
		if err == nil {
			err = rerr
		}
		return b, n, err
	}
	return nil, n, err
}

func expectFailure(t *testing.T, err error, infra bool, text ...string) {
	t.Helper()
	var tf *executor.Failure
	if !errors.As(err, &tf) || tf.IsInfra != infra {
		t.Fatalf("应当是基础设施失败=%t 的任务级失败，实际：%v", infra, err)
	}
	for _, s := range text {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("错误信息应含 %q，实际：%v", s, err)
		}
	}
}

// expectResultSource 核对结果上报里的 source 对象；want.Error 为空表示不核对原因文字（另见 cleanReason）。
func expectResultSource(t *testing.T, got *protocol.ResultSource, want protocol.ResultSource, reasonHas ...string) *protocol.ResultSource {
	t.Helper()
	if got == nil {
		t.Fatalf("结果里应有 source 对象（%+v）", want)
	}
	if got.Mode != want.Mode || got.Method != want.Method || got.Fallback != want.Fallback ||
		got.ArchiveSha256 != want.ArchiveSha256 || got.ArchiveBytes != want.ArchiveBytes {
		t.Errorf("source 对象不对：实际 %+v，应为 %+v", *got, want)
	}
	if want.Error != "" && got.Error != want.Error {
		t.Errorf("source.error 实际 %q，应为 %q", got.Error, want.Error)
	}
	for _, s := range reasonHas {
		if !strings.Contains(got.Error, s) {
			t.Errorf("source.error 应含 %q，实际 %q", s, got.Error)
		}
	}
	return got
}

// cleanReason：原因文字里不留地址、凭据，不超过 200 个字符；日志里同样不该出现凭据。
func cleanReason(t *testing.T, d *directFixture, reason string) {
	t.Helper()
	for _, bad := range []string{"://", "PLACEHOLDER", "127.0.0.1", "@", "?"} {
		if strings.Contains(reason, bad) {
			t.Errorf("原因文字里不该有 %q：%q", bad, reason)
		}
	}
	if n := len([]rune(reason)); n > maxSourceErrorChars {
		t.Errorf("原因文字 %d 个字符，超过 %d", n, maxSourceErrorChars)
	}
	if logs := d.logs.String(); strings.Contains(logs, placeholderTicket) || strings.Contains(logs, placeholderSig) {
		t.Errorf("日志里出现了取源码地址里的凭据")
	}
}

// 认领应答里没有要求直连（没有 source、mode 是 relay、或者写坏了）：照旧经控制面转发，内容与从前完全一样，
// 只是结果里记下「经控制面转发」。不访问托管平台，也不去换下载地址。
func TestSourceRelayWhenNotDirect(t *testing.T) {
	d := newDirectFixture(t, func(d *directFixture, w http.ResponseWriter, r *http.Request) {
		t.Errorf("没有要求直连时不应访问托管平台：%s", r.URL.Path)
		w.WriteHeader(http.StatusTeapot)
	})
	var broken protocol.Source
	// 写坏了的 source：解的时候不报错（不让认领失败），原因留在字段里
	if err := json.Unmarshal([]byte(`{"mode":"direct","url":5}`), &broken); err != nil || broken.Problem() == nil {
		t.Fatalf("写坏的 source 应当解得出来、原因留在字段里：%v %v", err, broken.Problem())
	}
	names := []string{"没有 source", "mode 是 relay", "写坏了"}
	sources := []*protocol.Source{nil, {Mode: protocol.SourceModeRelay}, &broken}
	for i, name := range names {
		src := sources[i]
		id := "t-relay-" + strconv.Itoa(i)
		r, cleanup := d.run(t, id, src)
		got, n, err := readSource(r, id)
		if err != nil {
			t.Fatalf("%s：取源码：%v", name, err)
		}
		if !bytes.Equal(got, d.relay) || n != int64(len(d.relay)) {
			t.Errorf("%s：应当原样拿到控制面转发的源码包：%d 字节（应为 %d）", name, len(got), len(d.relay))
		}
		expectResultSource(t, r.src.report(), protocol.ResultSource{Mode: protocol.SourceModeRelay, Method: protocol.SourceMethodControl,
			ArchiveSha256: sha256Hex(d.relay), ArchiveBytes: int64(len(d.relay))})
		if st := d.fc.State(id); st.SourceArchiveHit != 1 || st.SourceTickets != 0 {
			t.Errorf("%s：应当只经控制面取一次、不换下载地址：%+v", name, st)
		}
		cleanup()
	}
	if n := count(d.fc.Ops(), "source-ticket"); n != 0 {
		t.Errorf("没有要求直连时不应去换下载地址，实际 %d 次", n)
	}

	// 交给执行器的通道也还是那条：没有要求直连时从 Context.Source 取到的就是控制面转发的源码包
	r, cleanup := d.run(t, "t-relay-ctx", nil)
	defer cleanup()
	api, err := startTaskAPI()
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	r.api = api
	body, _, err := r.contextFor(nil).Source.Open(context.Background(), "t-relay-ctx", executor.SourceSpec{Ref: "main"})
	if err != nil {
		t.Fatalf("经 Context.Source 取源码：%v", err)
	}
	got, _ := io.ReadAll(body)
	_ = body.Close()
	if !bytes.Equal(got, d.relay) {
		t.Errorf("经 Context.Source 取到的应是控制面转发的源码包")
	}
}

// 直连取归档成功：工位自己向托管平台取，地址用认领应答里给的；请求不带任何凭据；不碰控制面的取源码接口；
// 结果里记下办法、摘要与字节数。
func TestSourceDirectArchiveSuccess(t *testing.T) {
	var hits int
	var auth, accept, gotPath string
	d := newDirectFixture(t, func(d *directFixture, w http.ResponseWriter, r *http.Request) {
		hits++
		auth, accept, gotPath = r.Header.Get("Authorization"), r.Header.Get("Accept"), r.URL.EscapedPath()
		if r.Header.Get("Cookie") != "" {
			t.Errorf("直连取归档不应带 Cookie")
		}
		w.Header().Set("Content-Type", "application/gzip")
		_, _ = w.Write(d.archive)
	})
	rawURL := d.url + "/o/r/tar.gz/" + directSHA + "?token=" + placeholderTicket
	r, cleanup := d.run(t, "t-direct-ok", &protocol.Source{Mode: protocol.SourceModeDirect, Provider: directProvider,
		Method: protocol.SourceMethodArchive, URL: rawURL, Fallback: protocol.SourceFallbackRelay})
	defer cleanup()
	got, n, err := readSource(r, "t-direct-ok")
	if err != nil {
		t.Fatalf("直连取源码：%v", err)
	}
	if !bytes.Equal(got, d.archive) || n != int64(len(d.archive)) {
		t.Fatalf("应原样拿到托管平台的归档：%d 字节（应为 %d）%v", len(got), len(d.archive), err)
	}
	if files := untarOf(t, got); files["README.md"] != "direct\n" || files["src/main.c"] == "" || files["FROM.txt"] != "" {
		t.Errorf("取到的不是托管平台那一份：%v", files)
	}
	expectResultSource(t, r.src.report(), protocol.ResultSource{Mode: protocol.SourceModeDirect, Method: protocol.SourceMethodArchive,
		ArchiveSha256: sha256Hex(d.archive), ArchiveBytes: int64(len(d.archive))})
	if hits != 1 || gotPath != "/o/r/tar.gz/"+directSHA {
		t.Errorf("应向托管平台请求一次：%d 次 %s", hits, gotPath)
	}
	if auth != "" {
		t.Errorf("直连请求不带任何凭据：Authorization=%q", auth)
	}
	// scheme 不必另查：这台「托管平台」只听得见 https，取到了就说明走的是 https
	if accept != "application/gzip" {
		t.Errorf("Accept：%q", accept)
	}
	if st := d.fc.State("t-direct-ok"); st.SourceArchiveHit != 0 || st.SourceTickets != 0 {
		t.Errorf("直连成功时不应碰控制面的取源码接口：%+v", st)
	}
	// 地址带着只对本任务有效的凭据：进日志脱敏表。故意把它写进日志，日志里也不该出现
	r.log.Warn("probe", "url", rawURL)
	if logs := d.logs.String(); strings.Contains(logs, placeholderTicket) || strings.Contains(logs, rawURL) {
		t.Errorf("认领应答里的取源码地址应被脱敏")
	}
}

// 私有仓库的归档地址不在认领应答里给：到取的时候才向控制面换（POST、工位令牌、fencing 头、不带请求体）。
// 换来的地址同样进脱敏表；任务结束后注销。
func TestSourceDirectArchiveViaTicket(t *testing.T) {
	var hits int
	d := newDirectFixture(t, func(d *directFixture, w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("Content-Type", "application/gzip")
		_, _ = w.Write(d.archive)
	})
	ticketURL := d.url + "/private/o/r/tar.gz/" + directSHA + "?token=" + placeholderTicket + "&sig=" + placeholderSig
	d.fc.Configure(func(s *fakecontrol.Server) {
		s.SourceTicketReply = &protocol.SourceTicket{Method: protocol.SourceMethodArchive, URL: ticketURL,
			ExpiresAt: "2099-01-01T00:03:00Z", Fallback: protocol.SourceFallbackRelay}
	})
	r, cleanup := d.run(t, "t-ticket", &protocol.Source{Mode: protocol.SourceModeDirect, Provider: directProvider, Method: protocol.SourceMethodArchive})
	defer cleanup()
	got, n, err := readSource(r, "t-ticket")
	if err != nil {
		t.Fatalf("换地址后直连取源码：%v", err)
	}
	if !bytes.Equal(got, d.archive) || n != int64(len(d.archive)) || hits != 1 {
		t.Fatalf("应取到托管平台的归档：%d 字节，托管平台被请求 %d 次，%v", len(got), hits, err)
	}
	expectResultSource(t, r.src.report(), protocol.ResultSource{Mode: protocol.SourceModeDirect, Method: protocol.SourceMethodArchive,
		ArchiveSha256: sha256Hex(d.archive), ArchiveBytes: int64(len(d.archive))})

	var tickets []fakecontrol.Call
	for _, c := range d.fc.Calls() {
		if c.Op == "source-ticket" {
			tickets = append(tickets, c)
		}
	}
	if len(tickets) != 1 {
		t.Fatalf("应向控制面换一次下载地址，实际 %d 次", len(tickets))
	}
	tk := tickets[0]
	if tk.Auth != "Bearer "+d.fc.WorkerToken() || tk.Fencing != int(r.lease.FencingToken) || len(tk.Body) != 0 || tk.Path != "/v1/runners/tasks/t-ticket/source-ticket" {
		t.Errorf("换地址的请求形状不对：%+v", tk)
	}

	// 换来的地址带着限时凭据：是机密。故意按日志的两种写法写进去，日志里不该出现主机名、路径与凭据。
	// 脱敏是按随机次序逐个替换的，所以多写几轮：每一轮都必须遮干净（登记的几段互不包含，结果不随次序变）；
	// 留下来的只有 token=、sig= 这样的参数名，参数名不是机密。
	head := d.url + "/private/o/r/tar.gz/" + directSHA + "?"
	for i := 0; i < 40; i++ {
		r.log.Warn("probe-raw", "url", ticketURL)
		r.log.Warn("probe-json", "q", "token="+placeholderTicket+"&sig="+placeholderSig)
	}
	logs := d.logs.String()
	for _, bad := range []string{placeholderTicket, placeholderSig, head, "token=" + placeholderTicket} {
		if strings.Contains(logs, bad) {
			t.Errorf("日志里出现了换来的下载地址（%q）", bad)
		}
	}
	if !strings.Contains(logs, "probe-json") {
		t.Fatalf("探针日志没写出来：%s", logs)
	}
	// 任务结束：注销。之后同样的文字再进日志就不会被遮（脱敏表里不留已经结束的任务的地址）
	cleanup()
	d.deps.Log.Warn("probe-after", "url", ticketURL)
	if !strings.Contains(d.logs.String(), placeholderTicket) {
		t.Errorf("任务结束后应把取源码地址从脱敏表注销")
	}
}

// 直连取不到的几种情形：允许退回（fallback = relay）的改走控制面转发，并在结果里记下原因；
// 不允许退回（fallback = none）的按基础设施错误处理，不去碰控制面的取源码接口。
func TestSourceDirectArchiveFallback(t *testing.T) {
	big := append([]byte{0x1f, 0x8b, 0x08, 0x00}, bytes.Repeat([]byte{0}, 4096)...)
	var hits int
	d := newDirectFixture(t, func(d *directFixture, w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("Content-Type", "application/gzip")
		switch r.URL.Path {
		case "/ok.tar.gz", "/hop.tar.gz":
			if r.URL.Path == "/hop.tar.gz" {
				http.Redirect(w, r, d.url+"/ok.tar.gz", http.StatusFound)
				return
			}
			_, _ = w.Write(d.archive)
		case "/away.tar.gz":
			http.Redirect(w, r, "https://elsewhere.invalid/o/r.tar.gz", http.StatusFound)
		case "/loop.tar.gz":
			http.Redirect(w, r, d.url+"/loop.tar.gz", http.StatusFound)
		case "/notgzip":
			_, _ = w.Write([]byte("<html>please sign in</html>"))
		case "/big.tar.gz":
			_, _ = w.Write(big)
		case "/truncated.tar.gz":
			w.Header().Set("Content-Length", strconv.Itoa(len(d.archive)+100))
			_, _ = w.Write(d.archive)
		case "/slow.tar.gz":
			// 一直不回：直到工位放弃这次请求
			select {
			case <-r.Context().Done():
			case <-time.After(20 * time.Second):
			}
		default:
			if code, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/status/")); err == nil {
				w.WriteHeader(code)
				_, _ = w.Write([]byte("try later"))
				return
			}
			http.NotFound(w, r)
		}
	})
	// 「连不上」用的是 deadHost：它在允许名单里（按工位设置的办法追加的），但夹具把它接到本机上没有服务的一个端口，
	// 所以这一条用例试的确实是连不上，不是名单
	d.allow(deadHost)
	cases := []struct {
		name   string
		url    string
		reason string // 原因里应有的文字
	}{
		{"跳到别的主机", "/away.tar.gz", "跳转不被允许"},
		{"跳转太多次", "/loop.tar.gz", "跳转不被允许"},
		{"不是 https", "http://" + directHost + "/x.tar.gz", "不是 https 地址"},
		{"地址里带口令", "https://user:PLACEHOLDER-PW@" + strings.TrimPrefix(d.url, "https://") + "/ok.tar.gz", "用户名或口令"},
		{"超过大小上限", "/big.tar.gz", "超过大小上限"},
		{"不是归档", "/notgzip", "不是源码归档"},
		{"没有传完", "/truncated.tar.gz", "没有传完"},
		{"限流", "/status/429", "HTTP 429"},
		{"平台故障", "/status/500", "HTTP 500"},
		{"平台故障 503", "/status/503", "HTTP 503"},
		{"连不上", "https://" + deadHost + "/x.tar.gz", "连不上托管平台"},
		{"超时", "/slow.tar.gz", "直连超时"},
	}
	for i, tc := range cases {
		rawURL := tc.url
		if strings.HasPrefix(tc.url, "/") {
			rawURL = d.url + tc.url
		}
		for _, fb := range []string{protocol.SourceFallbackRelay, protocol.SourceFallbackNone} {
			id := "t-fb-" + strconv.Itoa(i) + "-" + fb // 每个用例一个自己的任务编号
			r, cleanup := d.run(t, id, &protocol.Source{Mode: protocol.SourceModeDirect, Method: protocol.SourceMethodArchive,
				URL: rawURL, Fallback: fb})
			r.srcMaxBytes = 1024 // 归档上限调小，用小归档就能试出「超过上限」
			r.srcTimeout = 800 * time.Millisecond
			got, _, err := readSource(r, id)
			st := d.fc.State(id)
			if fb == protocol.SourceFallbackRelay {
				if err != nil || !bytes.Equal(got, d.relay) {
					t.Errorf("%s：允许退回时应改走控制面转发拿到源码包，实际 %d 字节 %v", tc.name, len(got), err)
					cleanup()
					continue
				}
				if st.SourceArchiveHit != 1 {
					t.Errorf("%s：应经控制面转发取一次，实际 %d 次", tc.name, st.SourceArchiveHit)
				}
				rep := expectResultSource(t, r.src.report(), protocol.ResultSource{Mode: protocol.SourceModeRelay, Method: protocol.SourceMethodControl,
					Fallback: true, ArchiveSha256: sha256Hex(d.relay), ArchiveBytes: int64(len(d.relay))}, tc.reason)
				cleanReason(t, d, rep.Error)
			} else {
				expectFailure(t, err, true, tc.reason, "不允许退回")
				if got != nil || st.SourceArchiveHit != 0 {
					t.Errorf("%s：不允许退回时不应去碰控制面的取源码接口", tc.name)
				}
				rep := expectResultSource(t, r.src.report(), protocol.ResultSource{Mode: protocol.SourceModeDirect,
					Method: protocol.SourceMethodArchive}, tc.reason)
				cleanReason(t, d, rep.Error)
			}
			cleanup()
		}
	}
}

// 平台回 404 / 410：提交不存在，或已无权访问——与现状（控制面回 404）一致，这一步判为失败，不退回控制面转发。
func TestSourceDirectArchiveNotFoundIsStepFailure(t *testing.T) {
	status := http.StatusNotFound
	d := newDirectFixture(t, func(d *directFixture, w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"message":"Repository not found"}`))
	})
	for _, code := range []int{http.StatusNotFound, http.StatusGone} {
		status = code
		for _, fb := range []string{protocol.SourceFallbackRelay, protocol.SourceFallbackNone} {
			id := "t-gone-" + strconv.Itoa(code) + "-" + fb
			r, cleanup := d.run(t, id, &protocol.Source{Mode: protocol.SourceModeDirect, Method: protocol.SourceMethodArchive,
				URL: d.url + "/o/r/tar.gz/" + directSHA, Fallback: fb})
			_, _, err := readSource(r, id)
			expectFailure(t, err, false, "托管平台没有给出源码", "HTTP "+strconv.Itoa(code))
			if st := d.fc.State(id); st.SourceArchiveHit != 0 {
				t.Errorf("404 / 410 不应退回控制面转发（fallback=%s）", fb)
			}
			rep := expectResultSource(t, r.src.report(), protocol.ResultSource{Mode: protocol.SourceModeDirect, Method: protocol.SourceMethodArchive,
				Error: "托管平台返回 HTTP " + strconv.Itoa(code)})
			cleanReason(t, d, rep.Error)
			cleanup()
		}
	}
}

// 向控制面换下载地址这一步失败：502 upstream_error、409 source_mode_conflict（控制面说这个任务没有走直连）——
// 按退回规则处理；租约丢失（409 fencing_conflict）则原样返回，不退回。
func TestSourceDirectTicketFaults(t *testing.T) {
	d := newDirectFixture(t, func(d *directFixture, w http.ResponseWriter, r *http.Request) {
		t.Errorf("换不到下载地址时不应访问托管平台：%s", r.URL.Path)
	})
	direct := func(fb string) *protocol.Source {
		return &protocol.Source{Mode: protocol.SourceModeDirect, Method: protocol.SourceMethodArchive, Fallback: fb}
	}
	// 缺省：假控制面回 502 upstream_error（托管平台暂时取不到下载地址）
	for _, fb := range []string{protocol.SourceFallbackRelay, protocol.SourceFallbackNone} {
		id := "t-tk502-" + fb
		r, cleanup := d.run(t, id, direct(fb))
		got, _, err := readSource(r, id)
		if fb == protocol.SourceFallbackRelay {
			if err != nil || !bytes.Equal(got, d.relay) {
				t.Errorf("换地址得到 502：允许退回时应改走控制面转发，实际 %v", err)
			}
			rep := expectResultSource(t, r.src.report(), protocol.ResultSource{Mode: protocol.SourceModeRelay, Method: protocol.SourceMethodControl,
				Fallback: true, ArchiveSha256: sha256Hex(d.relay), ArchiveBytes: int64(len(d.relay))}, "502")
			cleanReason(t, d, rep.Error)
		} else {
			expectFailure(t, err, true, "502", "不允许退回")
		}
		cleanup()
	}
	// 控制面说这个任务现在不用直连（409 source_mode_conflict）：工位不自己拿主意，按认领应答给的退回规则处理——
	// 允许退回就照旧经控制面转发，不允许退回才算失败（两种含义与 Runner 的处理见 TestSourceTicketRejectionsWithTaskCredential）
	d.fc.Configure(func(s *fakecontrol.Server) {
		s.Always["source-ticket"] = http.StatusConflict
		s.FailCode = map[string]string{"source-ticket": "source_mode_conflict"}
	})
	for _, fb := range []string{protocol.SourceFallbackRelay, protocol.SourceFallbackNone} {
		id := "t-tk-conflict-" + fb
		r, cleanup := d.run(t, id, direct(fb))
		got, _, err := readSource(r, id)
		if fb == protocol.SourceFallbackRelay {
			if err != nil || !bytes.Equal(got, d.relay) {
				t.Errorf("409 source_mode_conflict：允许退回时应照旧经控制面转发，实际 %d 字节 %v", len(got), err)
			}
			rep := expectResultSource(t, r.src.report(), protocol.ResultSource{Mode: protocol.SourceModeRelay, Method: protocol.SourceMethodControl,
				Fallback: true, ArchiveSha256: sha256Hex(d.relay), ArchiveBytes: int64(len(d.relay))}, "source_mode_conflict")
			cleanReason(t, d, rep.Error)
		} else {
			expectFailure(t, err, true, "source_mode_conflict")
		}
		cleanup()
	}
	// 租约丢失：409 fencing_conflict → 原样返回 errLeaseLost，不去碰控制面的取源码接口
	id := "t-tk-lost"
	d.fc.Configure(func(s *fakecontrol.Server) { s.FailCode = map[string]string{"source-ticket": "fencing_conflict"} })
	r, cleanup := d.run(t, id, direct(protocol.SourceFallbackRelay))
	_, _, err := readSource(r, id)
	if !errors.Is(err, errLeaseLost) || !r.leaseLost.Load() {
		t.Errorf("409 fencing_conflict 应判为租约丢失：%v", err)
	}
	if st := d.fc.State(id); st.SourceArchiveHit != 0 {
		t.Errorf("租约丢失后不应再去取源码")
	}
	cleanup()
	d.fc.Configure(func(s *fakecontrol.Server) { delete(s.Always, "source-ticket"); s.FailCode = nil })
	// 换来的地址是空的
	d.fc.Configure(func(s *fakecontrol.Server) {
		s.SourceTicketReply = &protocol.SourceTicket{Method: protocol.SourceMethodArchive, URL: "", ExpiresAt: "2099-01-01T00:03:00Z", Fallback: protocol.SourceFallbackRelay}
	})
	r, cleanup = d.run(t, "t-tk-empty", direct(protocol.SourceFallbackRelay))
	got, _, err := readSource(r, "t-tk-empty")
	if err != nil || !bytes.Equal(got, d.relay) {
		t.Errorf("换来的地址是空的：应退回控制面转发，实际 %v", err)
	}
	if rep := r.src.report(); rep == nil || !rep.Fallback || !strings.Contains(rep.Error, "下载地址是空的") {
		t.Errorf("结果里应记下退回与原因：%+v", rep)
	}
	cleanup()
}

// 换下载地址是任务级接口：认领应答带任务级凭据时（协议 1.3）带它去调。它收到的这几种拒绝都不是「凭据被拒」
// （凭据被拒只有 401 与 409 fencing_conflict 两种）：
//   - 409 source_mode_conflict：控制面说这个任务现在不用直连——认领之后直连开关被关掉、仓库登记有变化；
//     或者仓库是公开的、本来就不需要换地址。工位不停任务，照旧经控制面转发；
//   - 429 source_ticket_limit、422 validation_error、502 upstream_error：这次换不到地址，按「直连取不到」处理。
//
// 整个任务跑下来：认领应答说这个仓库要直连、归档地址另外换 → 换地址时被拒 → 允许退回的任务经控制面转发取到源码、
// 照常上报结果；不允许退回的按基础设施错误上报失败。两种情况都不把任务记成「凭据被拒」，换地址的那一次请求带的
// 确实是任务级凭据，托管平台一次也没有被访问。
func TestSourceTicketRejectionsWithTaskCredential(t *testing.T) {
	for _, tc := range []struct {
		status int
		code   string
	}{
		{http.StatusConflict, "source_mode_conflict"},
		{http.StatusTooManyRequests, "source_ticket_limit"},
		{http.StatusUnprocessableEntity, "validation_error"},
		{http.StatusBadGateway, "upstream_error"},
	} {
		for _, fb := range []string{protocol.SourceFallbackRelay, protocol.SourceFallbackNone} {
			t.Run(tc.code+" "+fb, func(t *testing.T) {
				d := newDirectFixture(t, func(d *directFixture, w http.ResponseWriter, r *http.Request) {
					t.Errorf("换不到下载地址时不应访问托管平台：%s", r.URL.Path)
				})
				d.fc.Configure(func(s *fakecontrol.Server) {
					s.IssueCredential = true       // 认领应答带任务级凭据
					s.RequireTaskCredential = true // 任务级接口只认任务级凭据：带错了令牌整条路都走不通
					s.Always["source-ticket"] = tc.status
					s.FailCode = map[string]string{"source-ticket": tc.code}
				})
				d.execs[config.CIJob] = &sourceProbe{fetch: 1, sha: directSHA}
				id := "t-tk-cred-" + tc.code
				claim := d.fc.HandOut(ciTask(id, nil))
				claim.Source = &protocol.Source{Mode: protocol.SourceModeDirect, Provider: directProvider, Method: protocol.SourceMethodArchive, Fallback: fb}
				cred := claim.TaskCredential
				if !cred.Usable() {
					t.Fatalf("假控制面没有下发任务级凭据：%+v", cred)
				}
				res := Run(d.deps, claim)
				if res.CredentialRejected || res.Outcome == Unreported || res.Outcome == LeaseLost || res.Unauthorized {
					t.Fatalf("%s：换地址被拒不该当成凭据被拒、租约丢失或工位令牌失效，实际 %+v；日志：\n%s", tc.code, res, d.logs.String())
				}
				st := d.fc.State(id)
				tickets := 0
				for _, c := range d.fc.Calls() {
					if c.Op != "source-ticket" {
						continue
					}
					tickets++
					if c.Auth != "Bearer "+cred.Token {
						t.Errorf("换下载地址的请求应带任务级凭据，实际 %q", c.Auth)
					}
				}
				if tickets != 1 {
					t.Errorf("应向控制面换一次下载地址，实际 %d 次", tickets)
				}
				if fb == protocol.SourceFallbackRelay {
					if res.Outcome != Reported {
						t.Fatalf("%s：允许退回时任务应照常上报结果，实际 %+v；日志：\n%s", tc.code, res, d.logs.String())
					}
					if st.SourceArchiveHit != 1 || st.Failed != nil {
						t.Errorf("%s：应经控制面转发取一次源码、不走 /fail，实际转发 %d 次、失败上报 %+v", tc.code, st.SourceArchiveHit, st.Failed)
					}
					rep := expectResultSource(t, st.Result.Source, protocol.ResultSource{Mode: protocol.SourceModeRelay, Method: protocol.SourceMethodControl,
						Fallback: true, ArchiveSha256: sha256Hex(d.relay), ArchiveBytes: int64(len(d.relay))}, tc.code)
					cleanReason(t, d, rep.Error)
				} else {
					if res.Outcome != Failed || !res.IsInfra {
						t.Fatalf("%s：不允许退回时应按基础设施错误上报失败，实际 %+v；日志：\n%s", tc.code, res, d.logs.String())
					}
					if st.SourceArchiveHit != 0 {
						t.Errorf("%s：不允许退回时不应去碰控制面的取源码接口，实际 %d 次", tc.code, st.SourceArchiveHit)
					}
					if st.Failed == nil || !strings.Contains(st.Failed.Error, "不允许退回") || !strings.Contains(st.Failed.Error, tc.code) || !st.Failed.IsInfraError {
						t.Errorf("%s：失败上报里应写明不允许退回与原因，实际 %+v", tc.code, st.Failed)
					}
				}
			})
		}
	}
}

// 同一个主机名内的跳转是允许的（平台自己把地址挪了一下）：跟上之后照常取到，仍算直连。
func TestSourceDirectArchiveSameHostRedirect(t *testing.T) {
	var hits int
	d := newDirectFixture(t, func(d *directFixture, w http.ResponseWriter, r *http.Request) {
		hits++
		switch r.URL.Path {
		case "/hop.tar.gz":
			http.Redirect(w, r, "/moved"+r.URL.Path, http.StatusFound)
		case "/moved/hop.tar.gz":
			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(d.archive)
		default:
			http.NotFound(w, r)
		}
	})
	r, cleanup := d.run(t, "t-hop", &protocol.Source{Mode: protocol.SourceModeDirect, Method: protocol.SourceMethodArchive,
		URL: d.url + "/hop.tar.gz", Fallback: protocol.SourceFallbackNone})
	defer cleanup()
	got, n, err := readSource(r, "t-hop")
	if err != nil || !bytes.Equal(got, d.archive) || n != int64(len(d.archive)) || hits != 2 {
		t.Fatalf("同一主机名内的跳转应跟上：%d 字节，请求 %d 次，%v", len(got), hits, err)
	}
	expectResultSource(t, r.src.report(), protocol.ResultSource{Mode: protocol.SourceModeDirect, Method: protocol.SourceMethodArchive,
		ArchiveSha256: sha256Hex(d.archive), ArchiveBytes: int64(len(d.archive))})
}

// 归档先落在任务目录之外的辅助目录里（作业进程看不到的地方），核对过了才交给解包器；关闭后删掉。
// 任务目录里自始至终没有写入任何东西。
func TestSourceDirectArchiveSpooledOutsideTaskDir(t *testing.T) {
	archive := tarGzOf(t, map[string]string{"README.md": "direct\n"})
	d := newDirectFixture(t, func(d *directFixture, w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/gzip")
		_, _ = w.Write(archive)
	})
	r, cleanup := d.run(t, "t-spool", &protocol.Source{Mode: protocol.SourceModeDirect, Method: protocol.SourceMethodArchive,
		URL: d.url + "/o/r/tar.gz/" + directSHA})
	defer cleanup()
	host := filepath.Join(t.TempDir(), "task-t-spool")
	if err := os.MkdirAll(host, 0o755); err != nil {
		t.Fatal(err)
	}
	r.dir = &isolation.TaskDir{TaskID: "t-spool", Host: host, Guest: host}
	aux := r.dir.AuxDir()
	spools := func() []string {
		names, _ := filepath.Glob(filepath.Join(aux, "source-*.tar.gz"))
		return names
	}
	body, n, err := r.fetchSource(context.Background(), "t-spool", executor.SourceSpec{Ref: "main", Sha: directSHA})
	if err != nil {
		t.Fatalf("直连取源码：%v", err)
	}
	inside, _ := os.ReadDir(host)
	if len(inside) != 0 {
		t.Errorf("任务目录里不该有任何东西：%v", inside)
	}
	if len(spools()) != 1 {
		t.Fatalf("取源码期间辅助目录里应有一个临时归档，实际 %v", spools())
	}
	got, _ := io.ReadAll(body)
	_ = body.Close()
	if !bytes.Equal(got, archive) || n != int64(len(archive)) {
		t.Errorf("内容不对：%d 字节", len(got))
	}
	if len(spools()) != 0 {
		t.Errorf("关闭后临时归档应删掉：%v", spools())
	}
}

// git 方式（只有公开仓库会用）：用本机的 git 从本地裸仓库按提交号浅取、核对提交号、导出交给解包器。
// 地址是一个 https 地址，测试里用 url.insteadOf 把它改写到本地裸仓库——真实运行时这个改写配置不存在，
// 而且只放行 https 传输（下面单独有用例证明别的传输会被拒）。
func TestSourceDirectGitFetch(t *testing.T) {
	bare, sha := makeBareRepo(t)
	d := newDirectFixture(t, func(d *directFixture, w http.ResponseWriter, r *http.Request) {
		t.Errorf("git 方式不应访问归档接口：%s", r.URL.Path)
	})
	const url = "https://forge.invalid/o/r"
	r, cleanup := d.run(t, "t-git", &protocol.Source{Mode: protocol.SourceModeDirect, Provider: directProvider,
		Method: protocol.SourceMethodGit, URL: url, Fallback: protocol.SourceFallbackNone})
	defer cleanup()
	var saw [][]string
	pre := append(append([]string{}, gitHardening...), "-c", "url."+filepath.ToSlash(bare)+".insteadOf="+url, "-c", "protocol.file.allow=always")
	r.gitRun = func(ctx context.Context, bin, dir string, args []string, stdout io.Writer) (string, error) {
		saw = append(saw, append([]string(nil), args...))
		tail, err := runGit(ctx, bin, dir, "", pre, args, stdout)
		if err != nil {
			t.Logf("git %v 没跑成：%v\n%s", args, err, tail) // 只在用例失败时才有用
		}
		return tail, err
	}
	body, n, err := r.fetchSource(context.Background(), "t-git", executor.SourceSpec{Repository: "o/r", Ref: "main", Sha: sha})
	if err != nil {
		t.Fatalf("git 方式取源码：%v", err)
	}
	got, readErr := io.ReadAll(body)
	_ = body.Close()
	if readErr != nil {
		t.Fatalf("读 git 导出的归档：%v", readErr)
	}
	if files := untarOf(t, got); files["hello.txt"] != "hello from repo\n" || len(files) != 1 {
		t.Errorf("应只取到那个提交里的文件：%v", files)
	}
	rep := expectResultSource(t, r.src.report(), protocol.ResultSource{Mode: protocol.SourceModeDirect, Method: protocol.SourceMethodGit})
	if b, _ := json.Marshal(rep); strings.Contains(string(b), "archive_sha256") || strings.Contains(string(b), "archive_bytes") {
		t.Errorf("git 方式没有归档，不该带摘要与字节数：%s", b)
	}
	if n != 0 {
		t.Errorf("git 方式没有预先知道的长度：%d", n)
	}
	// 取的时候只按提交号浅取；地址原样作为参数交给 git，里面没有凭据
	var fetch []string
	for _, a := range saw {
		if a[0] == "fetch" {
			fetch = a
		}
	}
	if fetch == nil || strings.Join(fetch, " ") != "fetch --depth=1 --no-tags "+url+" "+sha {
		t.Errorf("浅取的命令不对：%v", fetch)
	}
	if st := d.fc.State("t-git"); st.SourceArchiveHit != 0 || st.SourceTickets != 0 {
		t.Errorf("git 方式不应碰控制面的取源码接口：%+v", st)
	}
	if logs := d.logs.String(); strings.Contains(logs, "--depth") {
		t.Errorf("日志里不该出现 git 命令行")
	}

	// 仓库里没有这个提交：真的 git 取不到（平台回「not our ref」）——按「用 git 浅取失败」走退回规则
	r2, cleanup2 := d.run(t, "t-git-nosuch", &protocol.Source{Mode: protocol.SourceModeDirect, Method: protocol.SourceMethodGit,
		URL: url, Fallback: protocol.SourceFallbackRelay})
	defer cleanup2()
	r2.gitRun = r.gitRun
	got2, _, err := readSource(r2, "t-git-nosuch")
	if err != nil || !bytes.Equal(got2, d.relay) {
		t.Fatalf("取不到要求的提交、允许退回时应改走控制面转发：%d 字节 %v", len(got2), err)
	}
	if rep := r2.src.report(); rep == nil || !rep.Fallback || !strings.Contains(rep.Error, "浅取失败") {
		t.Errorf("结果里应记下退回与原因：%+v", rep)
	}
}

// 只放行 https：不带测试用的放行配置时，同一个本地裸仓库（file 传输）被拒——真实运行时的配置就是这一套。
func TestSourceDirectGitRefusesOtherTransports(t *testing.T) {
	bare, _ := makeBareRepo(t)
	d := newDirectFixture(t, func(d *directFixture, w http.ResponseWriter, r *http.Request) {
		t.Errorf("不应访问归档接口：%s", r.URL.Path)
	})
	const url = "https://forge.invalid/o/r"
	r, cleanup := d.run(t, "t-git-file", &protocol.Source{Mode: protocol.SourceModeDirect, Method: protocol.SourceMethodGit,
		URL: url, Fallback: protocol.SourceFallbackRelay})
	defer cleanup()
	pre := append(append([]string{}, gitHardening...), "-c", "url."+filepath.ToSlash(bare)+".insteadOf="+url)
	r.gitRun = func(ctx context.Context, bin, dir string, args []string, stdout io.Writer) (string, error) {
		return runGit(ctx, bin, dir, "", pre, args, stdout)
	}
	got, _, err := readSource(r, "t-git-file")
	if err != nil || !bytes.Equal(got, d.relay) {
		t.Fatalf("只放行 https 时取不到本地仓库，应退回控制面转发：%v", err)
	}
	rep := expectResultSource(t, r.src.report(), protocol.ResultSource{Mode: protocol.SourceModeRelay, Method: protocol.SourceMethodControl,
		Fallback: true, ArchiveSha256: sha256Hex(d.relay), ArchiveBytes: int64(len(d.relay))}, "浅取失败")
	cleanReason(t, d, rep.Error)
}

// git 方式取不到：按退回规则处理；提交号核对不上、平台回 404 / 410 则这一步失败，不退回。
// 这里的 git 是替身：记下每条命令，按用例的意思给出 fetch / rev-parse 的结果。
func TestSourceDirectGitFaults(t *testing.T) {
	const url = "https://forge.invalid/o/r"
	d := newDirectFixture(t, func(d *directFixture, w http.ResponseWriter, r *http.Request) {
		t.Errorf("不应访问归档接口：%s", r.URL.Path)
	})
	gitURL := func(u string) *protocol.Source {
		return &protocol.Source{Mode: protocol.SourceModeDirect, Method: protocol.SourceMethodGit, URL: u}
	}
	other := strings.Repeat("b", 40)
	type fault struct {
		name     string
		src      *protocol.Source // nil = 用正常的地址
		sha      string           // 任务给的提交号（空 = 正常的那个）
		code     string           // 托管平台回给 git 的 HTTP 状态（出现在 git 的报错里）
		fetchErr error            // fetch 失败（nil = 成功）
		parsed   string           // rev-parse 报出来的提交号
		noGit    bool
		reject   bool   // 应这一步失败、不退回
		reason   string // 原因里应有的文字
	}
	cases := []fault{
		{name: "找不到 git", noGit: true, reason: "找不到 git"},
		{name: "提交号不是完整的 40 位", src: gitURL(url), sha: "abc123", reason: "40 位提交号"},
		{name: "地址不是 https", src: gitURL("http://forge.invalid/o/r"), reason: "不是 https 地址"},
		{name: "地址里带查询串", src: gitURL(url + "?token=" + placeholderTicket), reason: "不得带查询串"},
		{name: "地址里带口令", src: gitURL("https://user:PLACEHOLDER-PW@forge.invalid/o/r"), reason: "用户名或口令"},
		{name: "平台回 404", src: gitURL(url), code: "404", reject: true, reason: "HTTP 404"},
		{name: "平台回 410", src: gitURL(url), code: "410", reject: true, reason: "HTTP 410"},
		{name: "平台回 429", src: gitURL(url), code: "429", reason: "HTTP 429"},
		{name: "平台回 500", src: gitURL(url), code: "500", reason: "HTTP 500"},
		{name: "浅取失败", src: gitURL(url), fetchErr: errors.New("exit status 128"), reason: "浅取失败"},
		{name: "提交号对不上", src: gitURL(url), parsed: other, reject: true, reason: "不是要求的提交"},
	}
	for i, tc := range cases {
		for _, fb := range []string{protocol.SourceFallbackRelay, protocol.SourceFallbackNone} {
			if tc.reject && fb == protocol.SourceFallbackNone {
				continue // 这一类与退回规则无关，验一种就够
			}
			src := gitSource(url, fb)
			if tc.src != nil {
				c := *tc.src
				c.Fallback = fb
				src = &c
			}
			id := "t-gitfault-" + strconv.Itoa(i) + "-" + fb
			r, cleanup := d.run(t, id, src)
			if tc.noGit {
				r.gitBin = func() (string, error) { return "", errors.New("executable file not found in $PATH") }
			} else {
				stderr, fetchErr := "", tc.fetchErr
				if tc.code != "" {
					// git 把平台的 HTTP 状态写在自己的报错里
					stderr, fetchErr = "fatal: unable to access '"+url+"/': The requested URL returned error: "+tc.code, errors.New("exit status 128")
				}
				r.gitBin = func() (string, error) { return "git", nil }
				r.gitRun = func(ctx context.Context, bin, dir string, args []string, stdout io.Writer) (string, error) {
					switch args[0] {
					case "fetch":
						return stderr, fetchErr
					case "rev-parse":
						fmt.Fprint(stdout, tc.parsed)
					}
					return "", nil
				}
			}
			sha := directSHA
			if tc.sha != "" {
				sha = tc.sha
			}
			body, _, err := r.fetchSource(context.Background(), id, executor.SourceSpec{Repository: "o/r", Ref: "main", Sha: sha})
			if body != nil {
				body.Close()
			}
			st := d.fc.State(id)
			if tc.reject {
				expectFailure(t, err, false, tc.reason)
				if st.SourceArchiveHit != 0 {
					t.Errorf("%s：不应退回控制面转发", tc.name)
				}
				rep := expectResultSource(t, r.src.report(), protocol.ResultSource{Mode: protocol.SourceModeDirect, Method: protocol.SourceMethodGit}, tc.reason)
				cleanReason(t, d, rep.Error)
			} else if fb == protocol.SourceFallbackRelay {
				if err != nil || st.SourceArchiveHit != 1 {
					t.Errorf("%s：允许退回时应改走控制面转发：%v", tc.name, err)
				}
				rep := expectResultSource(t, r.src.report(), protocol.ResultSource{Mode: protocol.SourceModeRelay, Method: protocol.SourceMethodControl,
					Fallback: true}, tc.reason)
				cleanReason(t, d, rep.Error)
			} else {
				expectFailure(t, err, true, tc.reason, "不允许退回")
				if st.SourceArchiveHit != 0 {
					t.Errorf("%s：不允许退回时不应碰控制面的取源码接口", tc.name)
				}
			}
			cleanup()
		}
	}
}

func gitSource(url, fb string) *protocol.Source {
	return &protocol.Source{Mode: protocol.SourceModeDirect, Method: protocol.SourceMethodGit, URL: url, Fallback: fb}
}

// makeBareRepo 用本机的 git 在临时目录里建一个裸仓库，里面只有一个提交（一个文件）；返回裸仓库的路径与提交号。
// 本机没有 git 时跳过。
func makeBareRepo(t *testing.T) (string, string) {
	t.Helper()
	bin, err := exec.LookPath("git")
	if err != nil {
		t.Skipf("本机没有 git，跳过：%v", err)
	}
	root := t.TempDir()
	work, bare := filepath.Join(root, "work"), filepath.Join(root, "repo.git")
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command(bin, append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_TERMINAL_PROMPT=0")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v：%v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	git(work, "init", "--quiet", ".")
	if err := os.WriteFile(filepath.Join(work, "hello.txt"), []byte("hello from repo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(work, "add", "hello.txt")
	git(work, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "commit", "--quiet", "-m", "init")
	sha := git(work, "rev-parse", "HEAD")
	git(root, "init", "--quiet", "--bare", bare)
	git(work, "push", "--quiet", bare, "HEAD")
	return bare, sha
}

// 这一步自己结束了（租约丢失、工位关停、控制面请求取消，或者到了这一步的时间上限）：直连到此为止，
// 不退回控制面转发——上下文的错误原样交回，到了时间上限的按基础设施错误。
func TestSourceDirectCallerStopped(t *testing.T) {
	d := newDirectFixture(t, func(d *directFixture, w http.ResponseWriter, r *http.Request) {
		// 一直不回，直到工位放弃这次请求
		select {
		case <-r.Context().Done():
		case <-time.After(20 * time.Second):
		}
	})
	direct := func(url string) *protocol.Source {
		return &protocol.Source{Mode: protocol.SourceModeDirect, Method: protocol.SourceMethodArchive, URL: url, Fallback: protocol.SourceFallbackRelay}
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	r, cleanup := d.run(t, "t-stopped-cancel", direct(d.url+"/o/r/tar.gz/"+directSHA))
	_, _, err := r.fetchSource(cancelled, "t-stopped-cancel", executor.SourceSpec{Ref: "main", Sha: directSHA})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("调用方取消时应原样交回 context.Canceled：%v", err)
	}
	if st := d.fc.State("t-stopped-cancel"); st.SourceArchiveHit != 0 {
		t.Errorf("调用方已经结束，不应退回控制面转发")
	}
	cleanup()

	expired, cancel2 := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel2()
	r, cleanup = d.run(t, "t-stopped-deadline", direct(d.url+"/o/r/tar.gz/"+directSHA))
	_, _, err = r.fetchSource(expired, "t-stopped-deadline", executor.SourceSpec{Ref: "main", Sha: directSHA})
	expectFailure(t, err, true, "限定的时间")
	if st := d.fc.State("t-stopped-deadline"); st.SourceArchiveHit != 0 {
		t.Errorf("到了这一步的时间上限，不应退回控制面转发")
	}
	cleanup()
}

// sourceProbe 是替身执行器：取 fetch 次源码（读尽、关闭），然后交回结果。不起进程，哪里都跑得了。
type sourceProbe struct {
	fetch int
	sha   string
}

func (p *sourceProbe) Type() string { return config.CIJob }

func (p *sourceProbe) Run(c *executor.Context) (*executor.Outcome, error) {
	for i := 0; i < p.fetch; i++ {
		body, _, err := c.Source.Open(c.Ctx, c.Task.TaskID, executor.SourceSpec{Repository: "o/r", Ref: "main", Sha: p.sha})
		if err != nil {
			return nil, err
		}
		_, _ = io.Copy(io.Discard, body)
		_ = body.Close()
	}
	return &executor.Outcome{Result: map[string]any{"fetched": p.fetch}}, nil
}

// 跑完一个任务，/result 的请求体里带着 source 对象（协议次版本 1.2）；没取过源码的任务没有这个键。
// 直连失败退回后，上报的是「实际怎么取的」：经控制面转发、fallback = true、原因。
func TestSourceReportedInResult(t *testing.T) {
	var status int
	d := newDirectFixture(t, func(d *directFixture, w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok.tar.gz":
			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(d.archive)
		case "/busy.tar.gz":
			w.WriteHeader(status)
		default:
			http.NotFound(w, r)
		}
	})
	run := func(id string, src *protocol.Source, fetch int) *fakecontrol.TaskState {
		t.Helper()
		d.execs[config.CIJob] = &sourceProbe{fetch: fetch, sha: directSHA}
		claim := d.fc.HandOut(ciTask(id, nil))
		claim.Source = src
		res := Run(d.deps, claim)
		if res.Outcome != Reported {
			t.Fatalf("%s：任务应照常上报结果，实际 %+v；日志：\n%s", id, res, d.logs.String())
		}
		return d.fc.State(id)
	}
	// 没取过源码：没有 source 这个键
	if st := run("t-res-none", nil, 0); st.Result == nil || st.Result.Source != nil {
		t.Fatalf("没取过源码的任务不该带 source：%+v", st.Result)
	}
	// 没要求直连：经控制面转发
	st := run("t-res-relay", nil, 1)
	expectResultSource(t, st.Result.Source, protocol.ResultSource{Mode: protocol.SourceModeRelay, Method: protocol.SourceMethodControl,
		ArchiveSha256: sha256Hex(d.relay), ArchiveBytes: int64(len(d.relay))})
	// 直连成功
	st = run("t-res-direct", &protocol.Source{Mode: protocol.SourceModeDirect, Method: protocol.SourceMethodArchive, URL: d.url + "/ok.tar.gz"}, 1)
	expectResultSource(t, st.Result.Source, protocol.ResultSource{Mode: protocol.SourceModeDirect, Method: protocol.SourceMethodArchive,
		ArchiveSha256: sha256Hex(d.archive), ArchiveBytes: int64(len(d.archive))})
	// 直连被限流，退回控制面转发
	status = http.StatusTooManyRequests
	st = run("t-res-fallback", &protocol.Source{Mode: protocol.SourceModeDirect, Method: protocol.SourceMethodArchive,
		URL: d.url + "/busy.tar.gz", Fallback: protocol.SourceFallbackRelay}, 1)
	expectResultSource(t, st.Result.Source, protocol.ResultSource{Mode: protocol.SourceModeRelay, Method: protocol.SourceMethodControl,
		Fallback: true, ArchiveSha256: sha256Hex(d.relay), ArchiveBytes: int64(len(d.relay))}, "HTTP 429")
	if st.Failed != nil {
		t.Errorf("退回后取到了源码，不应走 /fail：%+v", st.Failed)
	}
}

// 脱敏表里登记的几段（地址在日志里有两种写法：原样，或按 JSON 转义之后），以及写进结果与日志的原因文字的清理。
//
// logx 的脱敏按随机次序逐个替换，互相包含的两段谁先换结果就不同——所以登记的几段必须互不包含：
// 换多少轮结果都一样，主机名与路径、每个参数的值都被遮掉，只留下参数名。
func TestSourceSecretPartsAndReason(t *testing.T) {
	raw := "https://forge.invalid/o/r/tar.gz/" + directSHA + "?token=" + placeholderTicket + "&sig=" + placeholderSig
	head := "https://forge.invalid/o/r/tar.gz/" + directSHA + "?"
	parts := secretURLParts(raw)
	has := func(list []string, want string) bool {
		for _, p := range list {
			if p == want {
				return true
			}
		}
		return false
	}
	for _, want := range []string{head, placeholderTicket, placeholderSig} {
		if !has(parts, want) {
			t.Errorf("脱敏表应登记 %q，实际 %q", want, parts)
		}
	}
	for _, unwanted := range []string{raw, jsonEscaped(raw), "token=" + placeholderTicket, "token=" + placeholderTicket + "&sig=" + placeholderSig} {
		if has(parts, unwanted) {
			t.Errorf("不该登记包含着另一段的整串（先换掉里面那段它就对不上了）：%q，实际 %q", unwanted, parts)
		}
	}
	red := logx.NewRedactor()
	red.Add(parts...)
	cases := []struct{ line, want string }{
		{`{"url":"` + raw + `"}`, `{"url":"***token=***&sig=***"}`},
		{`{"url":"` + jsonEscaped(raw) + `"}`, `{"url":"***token=***\u0026sig=***"}`},
		// 只出现查询串（比如有人把地址拆开打印）
		{`{"q":"token=` + placeholderTicket + `\u0026sig=` + placeholderSig + `"}`, `{"q":"token=***\u0026sig=***"}`},
		// 只出现其中一个值
		{`{"v":"` + placeholderSig + `"}`, `{"v":"***"}`},
		// Go 的网络错误原样带着地址：Get "https://…?token=…&sig=…": dial tcp …
		{`{"e":"Get \"` + raw + `\": dial tcp: lookup forge.invalid"}`, `{"e":"Get \"***token=***&sig=***\": dial tcp: lookup forge.invalid"}`},
	}
	for _, c := range cases {
		out := red.Scrub(c.line)
		if out != c.want {
			t.Errorf("脱敏结果不对：\n 得到 %s\n 应为 %s", out, c.want)
		}
		for i := 0; i < 300; i++ { // 替换的次序是随机的：多换几轮，每一轮的结果都必须一样
			if again := red.Scrub(c.line); again != c.want {
				t.Fatalf("脱敏结果随替换次序变化：\n 这一次 %s\n 应为   %s", again, c.want)
			}
		}
		for _, bad := range []string{placeholderTicket, placeholderSig, head, directSHA} {
			if strings.Contains(out, bad) {
				t.Errorf("脱敏之后仍带着地址或凭据：%s", out)
			}
		}
	}
	// 没有查询串的地址（公开仓库）：整个地址就是一段
	plain := "https://forge.invalid/o/r/tar.gz/" + directSHA
	if got := secretURLParts(plain); len(got) != 1 || got[0] != plain {
		t.Errorf("没有查询串时应登记整个地址：%q", got)
	}
	// 值太短（脱敏表不收短于 6 个字符的值）时登记整个「名=值」；带井号的把井号之后的一段也登记
	short := secretURLParts("https://forge.invalid/dl?expiry=1&token=" + placeholderTicket + "#fragment")
	for _, want := range []string{"https://forge.invalid/dl?", "expiry=1", placeholderTicket, "#fragment"} {
		if !has(short, want) {
			t.Errorf("短值、片段：%q 应在 %q 里", want, short)
		}
	}
	if got := sourceReason("托管平台返回 429，见 " + raw + " 与 http://127.0.0.1:8443/x?y=1 。"); got != "托管平台返回 429，见 <地址> 与 <地址> 。" {
		t.Errorf("原因里的地址应换成占位符：%q", got)
	}
	if got := sourceReason("a\nb\x00c\td"); got != "a b c d" {
		t.Errorf("控制字符应换成空格：%q", got)
	}
	if got := sourceReason(strings.Repeat("长", 300)); len(got) > maxSourceErrorChars || !strings.HasPrefix(got, "长") {
		t.Errorf("原因应截到 %d 字节以内：%d", maxSourceErrorChars, len(got))
	}
}

// sourceRecord 的记录规则：一个作业取了几次就记最后一次怎么取的；退回过一次 fallback 就是真；原因取最近一次的。
func TestSourceRecordSemantics(t *testing.T) {
	var rec sourceRecord
	if rec.report() != nil {
		t.Fatalf("没取过源码不应有 source 对象")
	}
	rec.note(protocol.ResultSource{Mode: protocol.SourceModeDirect, Method: protocol.SourceMethodArchive}, "托管平台返回 HTTP 500", false)
	rec.note(protocol.ResultSource{Mode: protocol.SourceModeRelay, Method: protocol.SourceMethodControl}, "托管平台返回 HTTP 500", true)
	rec.digest("ab", 12)
	rec.note(protocol.ResultSource{Mode: protocol.SourceModeDirect, Method: protocol.SourceMethodArchive}, "", false)
	got := rec.report()
	if got == nil || got.Mode != protocol.SourceModeDirect || got.Method != protocol.SourceMethodArchive || got.ArchiveSha256 != "" || got.ArchiveBytes != 0 {
		t.Errorf("应记最后一次怎么取的：%+v", got)
	}
	if !got.Fallback || got.Error != "托管平台返回 HTTP 500" {
		t.Errorf("退回过一次 fallback 就是真，原因取最近一次的：%+v", got)
	}
	rec.note(protocol.ResultSource{Mode: protocol.SourceModeRelay, Method: protocol.SourceMethodControl}, "换不到下载地址", true)
	if got := rec.report(); !got.Fallback || got.Error != "换不到下载地址" || got.Method != protocol.SourceMethodControl {
		t.Errorf("原因应换成最近一次的：%+v", got)
	}
}

// 一份归档被并发读的时候记录不串（取源码在执行器的协程里，上报在另一条路径上）。
func TestSourceRecordConcurrent(t *testing.T) {
	var rec sourceRecord
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rec.note(protocol.ResultSource{Mode: protocol.SourceModeDirect, Method: protocol.SourceMethodArchive}, "x", i%2 == 0)
			_ = rec.report()
			rec.digest("ab", int64(i))
		}(i)
	}
	wg.Wait()
	if rec.report() == nil {
		t.Fatal("记录丢了")
	}
}
