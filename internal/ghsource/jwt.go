// Copyright 2026 OpenHarmonyPCDeveloper
//
// SPDX-License-Identifier: Apache-2.0

package ghsource

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"time"
)

// assertionLifetime 是自签 JWT 的有效期：与官方客户端一致，五分钟。
const assertionLifetime = 5 * time.Minute

// jsonWebToken 是一段自签的 JWT（头部 alg、typ，负载由 claims 给出）。
type jsonWebToken struct {
	key    *Key
	pss    bool // 真：PS256；假：RS256
	claims any
}

// encode 产出 `头部.负载.签名`。
func (t jsonWebToken) encode() (string, error) {
	alg := "RS256"
	if t.pss {
		alg = "PS256"
	}
	header, err := json.Marshal(struct {
		Alg string `json:"alg"`
		Typ string `json:"typ"`
	}{Alg: alg, Typ: "JWT"})
	if err != nil {
		return "", err
	}
	payload, err := json.Marshal(t.claims)
	if err != nil {
		return "", err
	}
	signing := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload)
	digest := sha256.Sum256([]byte(signing))
	sig, err := t.key.sign(digest[:], t.pss)
	if err != nil {
		return "", err
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// assertionClaims 是换访问令牌时用的自签 JWT 的负载：签发方与主题都是客户端编号，受众是换令牌的地址。
type assertionClaims struct {
	Iss string `json:"iss"`
	Sub string `json:"sub"`
	Aud string `json:"aud"`
	Jti string `json:"jti"`
	Iat int64  `json:"iat"`
	Nbf int64  `json:"nbf"`
	Exp int64  `json:"exp"`
}

// clientAssertion 造一枚换访问令牌用的自签 JWT。
func clientAssertion(key *Key, pss bool, clientID, audience string, now time.Time) (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	iat := now.UTC().Unix()
	return jsonWebToken{key: key, pss: pss, claims: assertionClaims{
		Iss: clientID,
		Sub: clientID,
		Aud: audience,
		Jti: hex.EncodeToString(id[:]),
		Iat: iat,
		Nbf: iat,
		Exp: now.Add(assertionLifetime).UTC().Unix(),
	}}.encode()
}
