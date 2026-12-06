package main

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

// Поддельный naive: тестовый бинарь перезапускает сам себя с FAKE_NAIVE=1.
// --listen=socks://127.0.0.1:PORT, --proxy=https://u:p@HOST:443.
// HOST с "bad" — сразу выходит; с "slowNN" — отвечает через NN*10 мс; иначе сразу.
// Отвечает на любой CONNECT успехом и на любой HTTP-запрос "204 No Content".
func TestMain(m *testing.M) {
	if os.Getenv("FAKE_NAIVE") == "1" {
		fakeNaive()
		return
	}
	os.Exit(m.Run())
}

func fakeNaive() {
	var listen, proxy string
	for _, a := range os.Args[1:] {
		if v, ok := strings.CutPrefix(a, "--listen="); ok {
			listen = v
		}
		if v, ok := strings.CutPrefix(a, "--proxy="); ok {
			proxy = v
		}
	}
	pu, _ := url.Parse(proxy)
	host := pu.Hostname()
	if strings.Contains(host, "bad") {
		os.Exit(3)
	}
	var delay time.Duration
	if i := strings.Index(host, "slow"); i >= 0 {
		n := 0
		for _, ch := range host[i+4:] {
			if ch < '0' || ch > '9' {
				break
			}
			n = n*10 + int(ch-'0')
		}
		delay = time.Duration(n) * 10 * time.Millisecond
	}
	lu, _ := url.Parse(listen)
	ln, err := net.Listen("tcp", lu.Host)
	if err != nil {
		os.Exit(4)
	}
	for {
		c, err := ln.Accept()
		if err != nil {
			os.Exit(0)
		}
		go func(c net.Conn) {
			defer c.Close()
			b := make([]byte, 300)
			if _, err := io.ReadFull(c, b[:3]); err != nil {
				return
			}
			_, _ = c.Write([]byte{5, 0})
			if _, err := io.ReadFull(c, b[:5]); err != nil {
				return
			}
			if _, err := io.ReadFull(c, b[:int(b[4])+2]); err != nil {
				return
			}
			_, _ = c.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
			r := bufio.NewReader(c)
			for {
				l, err := r.ReadString('\n')
				if err != nil || l == "\r\n" {
					break
				}
			}
			time.Sleep(delay)
			_, _ = io.WriteString(c, "HTTP/1.1 204 No Content\r\nConnection: close\r\n\r\n")
		}(c)
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func newTestPool(t *testing.T, max int) *NaiveManager {
	t.Helper()
	t.Setenv("FAKE_NAIVE", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	n := NewNaiveManager(exe, 0, "", slog.New(slog.NewTextHandler(io.Discard, nil)), NaivePool{
		Max: max, ProbeEvery: time.Hour, ActiveEvery: time.Hour, ProbePort: freePort(t),
		TestURL: "http://test.local/generate_204", Timeout: 3 * time.Second,
	})
	t.Cleanup(n.StopAll)
	return n
}

func naiveSrv(t *testing.T, id, host string) Server {
	return Server{ID: id, Name: id, Type: "naive", Enabled: true, LocalPort: freePort(t),
		URI: "naive+https://u:p@" + host + ":443#" + id}
}

func running(n *NaiveManager) map[string]bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := map[string]bool{}
	for id := range n.proc {
		out[id] = true
	}
	return out
}

func TestSocksDelay(t *testing.T) {
	n := newTestPool(t, 1)
	s := naiveSrv(t, "a", "fast.example")
	n.Sync([]Server{s})
	if !waitPort(s.LocalPort, 5*time.Second) {
		t.Fatal("fake naive did not open port")
	}
	d, err := socksDelay(context.Background(), s.LocalPort, "http://test.local/generate_204", 3*time.Second)
	if err != nil || d <= 0 {
		t.Fatalf("socksDelay = %d, %v", d, err)
	}
	if _, err := socksDelay(context.Background(), freePort(t), "http://test.local/", time.Second); err == nil {
		t.Fatal("expected error on closed port")
	}
}

func TestPoolLimitsRunningProcesses(t *testing.T) {
	n := newTestPool(t, 2)
	list := []Server{naiveSrv(t, "a", "a.example"), naiveSrv(t, "b", "b.example"), naiveSrv(t, "c", "c.example"), naiveSrv(t, "d", "d.example")}
	n.Sync(list)
	r := running(n)
	if len(r) != 2 || !r["a"] || !r["b"] {
		t.Fatalf("running = %v, want a,b", r)
	}
	for _, id := range []string{"c", "d"} {
		st, ok := n.Status(id)
		if !ok || st.Role != "standby" {
			t.Fatalf("%s status = %+v, want standby", id, st)
		}
	}
}

func TestPoolProbeAndRotation(t *testing.T) {
	n := newTestPool(t, 2)
	// a, b медленные и запущены первыми; c быстрый в резерве; d недоступен
	list := []Server{naiveSrv(t, "a", "slow30.example"), naiveSrv(t, "b", "slow40.example"),
		naiveSrv(t, "c", "fast.example"), naiveSrv(t, "d", "bad.example")}
	n.Sync(list)
	for _, s := range list[:2] {
		if !waitPort(s.LocalPort, 5*time.Second) {
			t.Fatal("fake naive did not open port")
		}
	}
	n.probeAll(context.Background())
	r := running(n)
	if !r["c"] || r["d"] || len(r) != 2 {
		t.Fatalf("after probe running = %v, want c + one of a/b, without d", r)
	}
	st, _ := n.Status("d")
	if st.Role != "standby" || st.Probe == nil || st.Probe.Err == "" {
		t.Fatalf("d status = %+v, want standby with probe error", st)
	}
	st, _ = n.Status("c")
	if st.Probe == nil || st.Probe.Delay <= 0 {
		t.Fatalf("c probe = %+v, want delay", st.Probe)
	}
}

func TestPoolPinAndUnpin(t *testing.T) {
	n := newTestPool(t, 2)
	list := []Server{naiveSrv(t, "a", "a.example"), naiveSrv(t, "b", "b.example"), naiveSrv(t, "c", "c.example")}
	n.Sync(list)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := n.Pin(ctx, "c"); err != nil {
		t.Fatal(err)
	}
	r := running(n)
	if !r["c"] || len(r) != 2 {
		t.Fatalf("after pin running = %v, want c + one more", r)
	}
	if st, _ := n.Status("c"); st.Role != "pinned" {
		t.Fatalf("c role = %q, want pinned", st.Role)
	}
	n.Unpin()
	if st, _ := n.Status("c"); st.Role == "pinned" {
		t.Fatal("c still pinned after Unpin")
	}
	if err := n.Pin(ctx, "nope"); err == nil {
		t.Fatal("pin of unknown server must fail")
	}
}

func TestPoolDisabledRunsAll(t *testing.T) {
	n := newTestPool(t, 0)
	list := []Server{naiveSrv(t, "a", "a.example"), naiveSrv(t, "b", "b.example"), naiveSrv(t, "c", "c.example")}
	n.Sync(list)
	if r := running(n); len(r) != 3 {
		t.Fatalf("NAIVE_MAX=0: running = %v, want all 3", r)
	}
}

func TestProbeNowStandby(t *testing.T) {
	n := newTestPool(t, 1)
	list := []Server{naiveSrv(t, "a", "a.example"), naiveSrv(t, "b", "fast.example")}
	n.Sync(list)
	pr, err := n.ProbeNow(context.Background(), "b")
	if err != nil || pr.Delay <= 0 || pr.Err != "" {
		t.Fatalf("ProbeNow(b) = %+v, %v", pr, err)
	}
	if running(n)["b"] {
		t.Fatal("standby probe must not leave b running")
	}
}
