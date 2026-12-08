package main

import (
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

// Tunnel - SSH-туннель к серверу PostgreSQL (парольная аутентификация).
// Для каждого адреса БД поднимается локальный порт на 127.0.0.1, соединения с которым
// пересылаются через SSH; так у соединений остаются обычные таймауты и дедлайны.
type Tunnel struct {
	addr, user, pass, hostKey string

	mu        sync.Mutex
	client    *ssh.Client
	listeners map[string]net.Listener // адрес БД (как его видит SSH-сервер) -> локальный порт
}

// NewTunnel возвращает nil, если туннель не настроен (TUNHOST пуст).
func NewTunnel(cfg map[string]string) (*Tunnel, error) {
	host := strings.TrimSpace(cfg["TUNHOST"])
	if host == "" {
		if cfg["TUNUSER"] != "" || cfg["TUNPASSWORD"] != "" {
			logf("[ПРЕДУПРЕЖДЕНИЕ] TUNUSER/TUNPASSWORD заданы, но TUNHOST пуст: SSH-туннель не используется")
		}
		return nil, nil
	}
	var missing []string
	if cfg["TUNUSER"] == "" {
		missing = append(missing, "TUNUSER")
	}
	if cfg["TUNPASSWORD"] == "" {
		missing = append(missing, "TUNPASSWORD")
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("задан TUNHOST, но не заданы: %s", strings.Join(missing, ", "))
	}
	return &Tunnel{
		addr:      net.JoinHostPort(host, firstNonEmpty(cfg["TUNPORT"], "22")),
		user:      cfg["TUNUSER"],
		pass:      cfg["TUNPASSWORD"],
		hostKey:   strings.TrimSpace(cfg["TUNHOSTKEY"]),
		listeners: map[string]net.Listener{},
	}, nil
}

func (t *Tunnel) Describe() string { return t.user + "@" + t.addr }

func (t *Tunnel) hostKeyCallback() ssh.HostKeyCallback {
	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		fp := ssh.FingerprintSHA256(key)
		if t.hostKey != "" {
			if fp == t.hostKey || fp == "SHA256:"+strings.TrimPrefix(t.hostKey, "SHA256:") {
				return nil
			}
			return fmt.Errorf("ключ SSH-сервера %s не совпадает с TUNHOSTKEY (получен %s)", hostname, fp)
		}
		logf("[ПРЕДУПРЕЖДЕНИЕ] ключ SSH-сервера %s не проверяется (%s); для защиты от подмены задайте TUNHOSTKEY", hostname, fp)
		return nil
	}
}

// getClient возвращает рабочее SSH-подключение, при необходимости устанавливая его заново.
func (t *Tunnel) getClient() (*ssh.Client, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.client != nil {
		return t.client, nil
	}
	cc := &ssh.ClientConfig{
		User: t.user,
		Auth: []ssh.AuthMethod{
			ssh.Password(t.pass),
			ssh.KeyboardInteractive(func(_, _ string, qs []string, _ []bool) ([]string, error) {
				answers := make([]string, len(qs))
				for i := range qs {
					answers[i] = t.pass
				}
				return answers, nil
			}),
		},
		HostKeyCallback: t.hostKeyCallback(),
		Timeout:         15 * time.Second,
	}
	c, err := ssh.Dial("tcp", t.addr, cc)
	if err != nil {
		return nil, &SourceCheckError{"не удалось установить SSH-туннель " + t.Describe() + ": " + err.Error()}
	}
	logf("SSH-туннель установлен: %s", t.Describe())
	t.client = c
	go func() {
		c.Wait()
		t.mu.Lock()
		if t.client == c {
			t.client = nil
		}
		t.mu.Unlock()
	}()
	return c, nil
}

// Local возвращает локальный адрес, соединения с которым пересылаются на target через SSH.
func (t *Tunnel) Local(target string) (string, error) {
	if _, err := t.getClient(); err != nil { // сразу сообщаем об ошибке туннеля
		return "", err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if l, ok := t.listeners[target]; ok {
		return l.Addr().String(), nil
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", &SourceCheckError{"не удалось открыть локальный порт для туннеля: " + err.Error()}
	}
	t.listeners[target] = l
	go t.serve(l, target)
	return l.Addr().String(), nil
}

func (t *Tunnel) serve(l net.Listener, target string) {
	for {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		go t.forward(conn, target)
	}
}

func (t *Tunnel) forward(local net.Conn, target string) {
	defer local.Close()
	c, err := t.getClient()
	if err != nil {
		return
	}
	remote, err := c.Dial("tcp", target)
	if err != nil {
		return
	}
	defer remote.Close()
	done := make(chan struct{}, 2)
	go func() { io.Copy(remote, local); done <- struct{}{} }()
	go func() { io.Copy(local, remote); done <- struct{}{} }()
	<-done
}

func (t *Tunnel) Close() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, l := range t.listeners {
		l.Close()
	}
	if t.client != nil {
		t.client.Close()
		t.client = nil
	}
}
