// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package ghsource

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// privateRoot 造一个私有的根证书，再由它签发一张给本机地址用的证书。
// 返回根证书的 PEM 与叶子证书的 PEM（证书带私钥）。系统里的根证书当然没有这个根。
func privateRoot(t *testing.T) (rootPEM, leafPEM []byte) {
	t.Helper()
	rootKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	rootTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "ohpcd test root"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	rootDER, err := x509.CreateCertificate(rand.Reader, rootTmpl, rootTmpl, &rootKey.PublicKey, rootKey)
	if err != nil {
		t.Fatal(err)
	}
	rootCert, err := x509.ParseCertificate(rootDER)
	if err != nil {
		t.Fatal(err)
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "localhost"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames: []string{"localhost"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, rootCert, &leafKey.PublicKey, rootKey)
	if err != nil {
		t.Fatal(err)
	}
	leafKeyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
	}
	rootPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rootDER})
	leafPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	leafPEM = append(leafPEM, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: leafKeyDER})...)
	return rootPEM, leafPEM
}

// 根证书包：给了就信任包里的根证书（系统里没有这个根的服务器也连得上），不给就用系统里的根证书；
// 包不合法时报错，不悄悄退回系统的根证书。
func TestArchiveTransportTrustsGivenRoot(t *testing.T) {
	rootPEM, leafPEM := privateRoot(t)
	cert, err := tls.X509KeyPair(leafPEM, leafPEM)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "archive")
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	defer srv.Close()

	bare, err := NewArchiveTransport(nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp, err := (&http.Client{Transport: bare}).Get(srv.URL); err == nil {
		_ = resp.Body.Close()
		t.Error("a server certified by a private root must not be trusted unless the root is given")
	}
	tr, err := NewArchiveTransport(rootPEM)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := (&http.Client{Transport: tr}).Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || string(b) != "archive" {
		t.Fatalf("got %q, %v", b, err)
	}
	if _, err := NewArchiveTransport([]byte("this is not a certificate")); err == nil {
		t.Error("an invalid bundle must be rejected")
	}
}

// 取包器用交给它的连接设置发请求：两个主机都是 https、由私有根签发的假 GitHub，给了根证书包才取得到。
// 系统里没有可读的根证书的工位（鸿蒙）靠 --ca-bundle 取源码包，走的就是这条路。
func TestArchiveFetcherUsesGivenTransport(t *testing.T) {
	rootPEM, leafPEM := privateRoot(t)
	cert, err := tls.X509KeyPair(leafPEM, leafPEM)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeArchive{auth: map[string][]string{}, paths: map[string][]string{}}
	var base string
	// 接口与压缩包主机在测试里是同一台服务器；主机名写 localhost，取包器就对它用 https。
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.record("api", r)
		if strings.HasPrefix(r.URL.Path, "/repos/") {
			parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
			w.Header().Set("Location", base+"/"+parts[1]+"/"+parts[2]+"/legacy.tar.gz/"+strings.Join(parts[4:], "/"))
			w.WriteHeader(http.StatusFound)
			return
		}
		f.record("codeload", r)
		w.Header().Set("Content-Type", "application/x-gzip")
		_, _ = w.Write(gzBytes(t, "archive-over-tls"))
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	base = strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)

	a := NewArchiveFetcher(func() string { return archiveTestToken })
	a.apiHost, a.codeloadHost = strings.TrimPrefix(base, "https://"), strings.TrimPrefix(base, "https://")
	a.retryWait = time.Millisecond
	target := base + "/octo/hello-world/tar.gz/v1.2.3"

	// 没有给根证书：系统的根证书里没有这个私有根，取不到；带凭据的请求也没有发出去。
	if body, _, err := a.Download(context.Background(), target); err == nil {
		_ = body.Close()
		t.Fatal("the archive must not be fetched unless the private root is given")
	}
	if n := f.count("api") + f.count("codeload"); n != 0 {
		t.Errorf("%d request(s) reached the servers", n)
	}

	tr, err := NewArchiveTransport(rootPEM)
	if err != nil {
		t.Fatal(err)
	}
	a.SetTransport(tr)
	body, _, err := a.Download(context.Background(), target)
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	got, err := io.ReadAll(body)
	_ = body.Close()
	if err != nil || string(got) != string(gzBytes(t, "archive-over-tls")) {
		t.Fatalf("拿到的内容不对：%d 字节，%v", len(got), err)
	}
	// SetTransport 给空时不换：还是刚才那份连接设置。
	a.SetTransport(nil)
	body, _, err = a.Download(context.Background(), target)
	if err != nil {
		t.Fatalf("Download after SetTransport(nil): %v", err)
	}
	_ = body.Close()
}
