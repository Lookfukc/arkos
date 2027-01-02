package shard

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"
)

// 内部端口只收 TLS，而且两头都要认得出对方：
//   - 明文的 HTTP 请求，哪怕带着对的口令，也得不到回应；
//   - 只做 TLS、不出示证书的客户端连不上；
//   - 口令不一样的节点，发请求和收请求都连不上，错误里说明是口令不一致；
//   - 口令一样照常。
func TestTheInternalPortOnlySpeaksTLS(t *testing.T) {
	r := newRoster()
	a1, a2 := freeAddr(t), freeAddr(t)
	n1 := newNode(t, r, "n1", a1, t.TempDir(), nil, true)
	// n2 用的是另一个口令。
	takeAddr(a2)
	n2, err := Open(Options{
		ID: "n2", Listen: a2, Advert: a2, Token: "another-secret", Root: t.TempDir(),
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), ReplicasOf: r.ids, ResolveNode: r.addr,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = n2.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// 口令一样：照常。先确认收发两头都通，下面的「连不上」才作数。
	if _, err := n1.m.Request(ctx, a1, http.MethodGet, "/v1/ping", nil); err != nil {
		t.Fatalf("口令一样时应当连得上: %v", err)
	}

	// 明文的 HTTP 请求，带着对的口令。
	conn, err := net.DialTimeout("tcp", a1, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := conn.Write([]byte("GET /v1/ping HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer secret\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	reply, _ := io.ReadAll(conn)
	if bytes.Contains(reply, []byte("200")) || bytes.Contains(reply, []byte("pong")) {
		t.Fatalf("明文的请求不该得到回应，实际收到 %q", reply)
	}

	// 只做 TLS、不出示证书的客户端，带着对的口令。
	bare := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true}}}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+a1+"/v1/ping", nil)
	req.Header.Set("Authorization", "Bearer secret")
	if resp, err := bare.Do(req); err == nil {
		resp.Body.Close()
		t.Fatalf("不出示证书的客户端不该连上，实际回了 %d", resp.StatusCode)
	}

	// 口令不一样的节点。
	if _, err := n2.Request(ctx, a1, http.MethodGet, "/v1/ping", nil); !errors.Is(err, ErrPeerKeyMismatch) {
		t.Fatalf("口令不一样的节点发请求应当被拒并说明原因，实际: %v", err)
	}
	if _, err := n1.m.Request(ctx, a2, http.MethodGet, "/v1/ping", nil); !errors.Is(err, ErrPeerKeyMismatch) {
		t.Fatalf("连到口令不一样的节点应当被拒并说明原因，实际: %v", err)
	}
}

// 证书由口令算出来：同一个口令算出的证书和公钥一模一样，口令不同就算出不同的公钥。
func TestTheNodeCertificateComesFromTheToken(t *testing.T) {
	c1, k1, err := nodeIdentity("same")
	if err != nil {
		t.Fatal(err)
	}
	c2, k2, err := nodeIdentity("same")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(c1.Certificate[0], c2.Certificate[0]) || !bytes.Equal(c1.PrivateKey.(ed25519.PrivateKey).Seed(), c2.PrivateKey.(ed25519.PrivateKey).Seed()) || !bytes.Equal(k1, k2) {
		t.Fatal("同一个口令算出的证书、私钥和公钥应当一模一样")
	}
	c3, k3, err := nodeIdentity("different")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(k1, k3) || bytes.Equal(c1.Certificate[0], c3.Certificate[0]) {
		t.Fatal("不同的口令要算出不同的证书")
	}
}
