// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package ghsource

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"math/big"
	"strings"
)

// Key 是 runner 的长期身份：RSA 2048 位。登记时交给 GitHub 的只有公钥；私钥是本机的凭据，
// 需要跨次运行时保存在状态目录的 0600 文件里（见 store.go）。
type Key struct {
	priv *rsa.PrivateKey
}

// NewKey 生成一把新的私钥。
func NewKey() (*Key, error) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	return &Key{priv: priv}, nil
}

// Public 是公钥。
func (k *Key) Public() *rsa.PublicKey { return &k.priv.PublicKey }

// PublicKeyXML 是登记时交给 GitHub 的公钥写法（.NET 的 RSAKeyValue）。
func (k *Key) PublicKeyXML() string {
	return "<RSAKeyValue><Modulus>" + base64.StdEncoding.EncodeToString(k.priv.N.Bytes()) +
		"</Modulus><Exponent>" + base64.StdEncoding.EncodeToString(exponentBytes(k.priv.E)) + "</Exponent></RSAKeyValue>"
}

// exponentBytes 把公钥指数写成大端字节串，去掉开头的零。
func exponentBytes(e int) []byte {
	bs := make([]byte, 4)
	bs[0] = byte(e >> 24)
	bs[1] = byte(e >> 16)
	bs[2] = byte(e >> 8)
	bs[3] = byte(e)
	i := 0
	for i < 3 && bs[i] == 0 {
		i++
	}
	return bs[i:]
}

// PrivateKeyPKCS8 是私钥的 PKCS#8 写法（base64），只在落盘保存登记结果时用（见 store.go）。
func (k *Key) PrivateKeyPKCS8() (string, error) {
	der, err := x509.MarshalPKCS8PrivateKey(k.priv)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(der), nil
}

// ParseKey 读回 PrivateKeyPKCS8 的写法。
func ParseKey(encoded string) (*Key, error) {
	der, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return nil, errors.New("保存的私钥不是合法的 base64")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, errors.New("保存的私钥读不出来")
	}
	priv, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("保存的私钥不是 RSA 私钥")
	}
	return &Key{priv: priv}, nil
}

// sign 用私钥对一段数据的 SHA-256 摘要签名。PSS 为真时用 RSASSA-PSS（PS256），否则用 PKCS#1 v1.5（RS256）。
func (k *Key) sign(digest []byte, pss bool) ([]byte, error) {
	if pss {
		return rsa.SignPSS(rand.Reader, k.priv, crypto.SHA256, digest, &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash})
	}
	return rsa.SignPKCS1v15(rand.Reader, k.priv, crypto.SHA256, digest)
}

// decrypt 用私钥解开服务端用公钥加密的一段数据（OAEP，SHA-1，官方客户端的写法）。
func (k *Key) decrypt(ciphertext []byte) ([]byte, error) {
	return k.priv.Decrypt(nil, ciphertext, &rsa.OAEPOptions{Hash: crypto.SHA1})
}

// ParsePublicKeyXML 读回登记时用的公钥写法。
func ParsePublicKeyXML(modulusB64, exponentB64 string) (*rsa.PublicKey, error) {
	n, err := base64.StdEncoding.DecodeString(modulusB64)
	if err != nil {
		return nil, err
	}
	e, err := base64.StdEncoding.DecodeString(exponentB64)
	if err != nil {
		return nil, err
	}
	if len(e) == 0 || len(e) > 4 {
		return nil, errors.New("公钥指数的长度不对")
	}
	var ev int
	for _, b := range e {
		ev = ev<<8 | int(b)
	}
	return &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: ev}, nil
}
