package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"
)

// testSSHServer - SSH-сервер с парольной аутентификацией и пересылкой direct-tcpip.
type testSSHServer struct {
	addr        string
	fingerprint string
	mu          sync.Mutex
	targets     []string
}

func startTestSSHServer(t *testing.T, user, pass string) *testSSHServer {
	t.Helper()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{PasswordCallback: func(c ssh.ConnMetadata, p []byte) (*ssh.Permissions, error) {
		if c.User() == user && string(p) == pass {
			return nil, nil
		}
		return nil, errors.New("denied")
	}}
	cfg.AddHostKey(signer)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	s := &testSSHServer{addr: l.Addr().String(), fingerprint: ssh.FingerprintSHA256(signer.PublicKey())}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go s.serve(c, cfg)
		}
	}()
	return s
}

func (s *testSSHServer) serve(c net.Conn, cfg *ssh.ServerConfig) {
	conn, chans, reqs, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		return
	}
	defer conn.Close()
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		if nc.ChannelType() != "direct-tcpip" {
			nc.Reject(ssh.UnknownChannelType, "only direct-tcpip")
			continue
		}
		var p struct {
			Host     string
			Port     uint32
			OrigHost string
			OrigPort uint32
		}
		if err := ssh.Unmarshal(nc.ExtraData(), &p); err != nil {
			nc.Reject(ssh.ConnectionFailed, "bad payload")
			continue
		}
		target := net.JoinHostPort(p.Host, itoa(p.Port))
		s.mu.Lock()
		s.targets = append(s.targets, target)
		s.mu.Unlock()
		out, err := net.Dial("tcp", target)
		if err != nil {
			nc.Reject(ssh.ConnectionFailed, err.Error())
			continue
		}
		ch, creqs, _ := nc.Accept()
		go ssh.DiscardRequests(creqs)
		go func() { io.Copy(ch, out); ch.Close() }()
		go func() { io.Copy(out, ch); out.Close() }()
	}
}

func itoa(n uint32) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for ; n > 0; n /= 10 {
		b = append([]byte{byte('0' + n%10)}, b...)
	}
	return string(b)
}

func echoServer(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { io.Copy(c, c); c.Close() }()
		}
	}()
	return l.Addr().String()
}

func tunCfg(addr, user, pass string) map[string]string {
	host, port, _ := net.SplitHostPort(addr)
	return map[string]string{"TUNHOST": host, "TUNPORT": port, "TUNUSER": user, "TUNPASSWORD": pass}
}

func TestTunnelForwardsTraffic(t *testing.T) {
	srv := startTestSSHServer(t, "u", "p")
	echo := echoServer(t)
	tun, err := NewTunnel(tunCfg(srv.addr, "u", "p"))
	if err != nil || tun == nil {
		t.Fatal(err)
	}
	defer tun.Close()
	local, err := tun.Local(echo)
	if err != nil {
		t.Fatal(err)
	}
	c, err := net.Dial("tcp", local)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.Write([]byte("ping"))
	buf := make([]byte, 4)
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("эхо через туннель: %q, %v", buf, err)
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if len(srv.targets) != 1 || srv.targets[0] != echo {
		t.Errorf("SSH-сервер получил запросы на %v, ожидался %s", srv.targets, echo)
	}
}

func TestTunnelWrongPassword(t *testing.T) {
	srv := startTestSSHServer(t, "u", "p")
	tun, _ := NewTunnel(tunCfg(srv.addr, "u", "wrong"))
	defer tun.Close()
	_, err := tun.Local("127.0.0.1:1")
	var sce *SourceCheckError
	if !errors.As(err, &sce) || !strings.Contains(err.Error(), "SSH-туннель") {
		t.Fatalf("ожидалась SourceCheckError, получено: %v", err)
	}
}

func TestTunnelHostKeyPinning(t *testing.T) {
	srv := startTestSSHServer(t, "u", "p")
	echo := echoServer(t)

	cfg := tunCfg(srv.addr, "u", "p")
	cfg["TUNHOSTKEY"] = srv.fingerprint
	tun, _ := NewTunnel(cfg)
	if _, err := tun.Local(echo); err != nil {
		t.Errorf("верный отпечаток отвергнут: %v", err)
	}
	tun.Close()

	cfg["TUNHOSTKEY"] = strings.TrimPrefix(srv.fingerprint, "SHA256:") // без префикса тоже допустим
	tun, _ = NewTunnel(cfg)
	if _, err := tun.Local(echo); err != nil {
		t.Errorf("отпечаток без префикса отвергнут: %v", err)
	}
	tun.Close()

	cfg["TUNHOSTKEY"] = "SHA256:AAAA"
	tun, _ = NewTunnel(cfg)
	defer tun.Close()
	if _, err := tun.Local(echo); err == nil || !strings.Contains(err.Error(), "TUNHOSTKEY") {
		t.Errorf("неверный отпечаток должен приводить к ошибке, получено: %v", err)
	}
}

func TestNewTunnelConfig(t *testing.T) {
	if tun, err := NewTunnel(map[string]string{}); tun != nil || err != nil {
		t.Errorf("без TUNHOST туннель не нужен: %v %v", tun, err)
	}
	if tun, err := NewTunnel(map[string]string{"TUNHOST": "h", "TUNUSER": "u"}); tun != nil || err == nil || !strings.Contains(err.Error(), "TUNPASSWORD") {
		t.Errorf("неполная настройка: %v %v", tun, err)
	}
	tun, err := NewTunnel(map[string]string{"TUNHOST": "h", "TUNUSER": "u", "TUNPASSWORD": "p"})
	if err != nil || tun.addr != "h:22" {
		t.Errorf("порт по умолчанию 22: %v %v", tun, err)
	}
}
