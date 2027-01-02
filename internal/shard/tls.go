package shard

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"time"
)

// ErrPeerKeyMismatch：对面出示的公钥和按本机口令算出来的不一样，也就是两边的口令不一致。
var ErrPeerKeyMismatch = errors.New("对面节点的口令和本机不一致")

// 内部端口上的连接一律是 TLS。证书和私钥由口令算出来：同一个口令在任何节点上算出的都是同一对，
// 所以不用分发证书，拿到口令的节点就是自己人。两边互相核对对方的公钥；不看域名，因为节点地址是容器名或 IP，证书里写不了。
// 私钥只在内存里，不落盘。

// nodeIdentity 由口令算出一对证书和私钥，以及给对面核对用的公钥。
func nodeIdentity(token string) (tls.Certificate, ed25519.PublicKey, error) {
	seed := sha256.Sum256([]byte("arkos-node-tls:" + token))
	priv := ed25519.NewKeyFromSeed(seed[:])
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "arkos-node"},
		// 有效期写死，不随生成的时间变。
		NotBefore:   time.Unix(946684800, 0),  // 2000-01-01
		NotAfter:    time.Unix(4102444799, 0), // 2099-12-31
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, priv.Public(), priv)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}, priv.Public().(ed25519.PublicKey), nil
}

// peerTLS 给出内部端口上收连接用的（server 为真）和往别的节点拨号用的 TLS 配置。两边都出示同一张证书。
func peerTLS(token string, server bool) (*tls.Config, error) {
	cert, pin, err := nodeIdentity(token)
	if err != nil {
		return nil, err
	}
	cfg := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
		// 不按域名核对，只认按口令算出来的那一把公钥。
		InsecureSkipVerify:    true,
		VerifyPeerCertificate: pinnedKey(pin),
	}
	if server {
		// 对面也要出示证书并证明持有私钥；是不是自己人由 VerifyPeerCertificate 判断。
		cfg.ClientAuth = tls.RequireAnyClientCert
	}
	return cfg, nil
}

// pinnedKey 核对对面出示的证书：只能有一张，公钥要和按口令算出来的一模一样。
func pinnedKey(pin ed25519.PublicKey) func(rawCerts [][]byte, verifiedChains [][]*x509.Certificate) error {
	return func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
		if len(rawCerts) != 1 {
			return ErrPeerKeyMismatch
		}
		c, err := x509.ParseCertificate(rawCerts[0])
		if err != nil {
			return err
		}
		pub, ok := c.PublicKey.(ed25519.PublicKey)
		if !ok || !bytes.Equal(pub, pin) {
			return ErrPeerKeyMismatch
		}
		return nil
	}
}
