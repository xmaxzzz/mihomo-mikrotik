package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// NaiveManager держит процессы naive. Каждый процесс naive — сетевой стек Chromium (~20-30 МБ),
// поэтому при NaiveMax > 0 одновременно запущены только NaiveMax серверов (пул):
//   - закреплённый вручную (Pin, «Использовать»/u N) — всегда;
//   - остальные места — лучшие по последней проверке задержки;
//   - прочие в резерве: процесса нет, раз в ProbeEvery каждый коротко поднимается на служебном
//     порту и проверяется (по одному), результат виден в панели и учитывается при ротации;
//   - активные проверяются раз в ActiveEvery через их порт; упавший заменяется лучшим из резерва.
//
// NaiveMax <= 0 — прежнее поведение: запущены все naive-серверы.
type NaiveManager struct {
	bin  string
	uid  int
	dns  string // если задан — адрес сервера резолвится через него (защита от fake-ip петли)
	log  *slog.Logger
	mu   sync.Mutex
	proc map[string]*naiveProc

	max         int
	probeEvery  time.Duration
	activeEvery time.Duration
	probePort   int
	testURL     string
	timeout     time.Duration

	want   map[string]Server // включённые naive-серверы по ID
	order  []string          // порядок списка (для равных задержек)
	pinned string
	probes map[string]Probe

	probeM   sync.Mutex // одна проверка резерва за раз
	kick     chan struct{}
	onActive func(Server) // сервер поднят пулом — пусть mihomo перепроверит его
}

// Probe — результат последней проверки сервера (мс, 0 — нет связи).
type Probe struct {
	Delay int       `json:"delay"`
	Err   string    `json:"error,omitempty"`
	At    time.Time `json:"at"`
}

type naiveProc struct {
	key      string
	port     int
	cancel   context.CancelFunc
	done     chan struct{}
	logs     *ring
	mu       sync.Mutex
	state    string
	restarts int
	started  time.Time
}

type NaiveStatus struct {
	State    string `json:"state"`
	Restarts int    `json:"restarts"`
	Uptime   int64  `json:"uptime_sec"`
	Role     string `json:"role,omitempty"` // active | pinned | standby
	Probe    *Probe `json:"probe,omitempty"`
}

type NaivePool struct {
	Max         int
	ProbeEvery  time.Duration
	ActiveEvery time.Duration
	ProbePort   int
	TestURL     string
	Timeout     time.Duration
}

func NewNaiveManager(bin string, uid int, dns string, l *slog.Logger, pool NaivePool) *NaiveManager {
	if pool.ProbeEvery <= 0 {
		pool.ProbeEvery = 10 * time.Minute
	}
	if pool.ActiveEvery <= 0 {
		pool.ActiveEvery = time.Minute
	}
	if pool.Timeout <= 0 {
		pool.Timeout = 8 * time.Second
	}
	if pool.TestURL == "" {
		pool.TestURL = "https://www.gstatic.com/generate_204"
	}
	return &NaiveManager{bin: bin, uid: uid, dns: dns, log: l, proc: map[string]*naiveProc{},
		max: pool.Max, probeEvery: pool.ProbeEvery, activeEvery: pool.ActiveEvery, probePort: pool.ProbePort,
		testURL: pool.TestURL, timeout: pool.Timeout,
		want: map[string]Server{}, probes: map[string]Probe{}, kick: make(chan struct{}, 1)}
}

func (n *NaiveManager) Available() bool {
	st, err := os.Stat(n.bin)
	return err == nil && st.Mode()&0o111 != 0
}

// Pooled — включён ли пул (иначе запущены все naive-серверы).
func (n *NaiveManager) Pooled() bool { return n.max > 0 }

// SetOnActive — колбэк после запуска сервера пулом (вызывается в отдельной горутине, порт уже открыт).
func (n *NaiveManager) SetOnActive(f func(Server)) {
	n.mu.Lock()
	n.onActive = f
	n.mu.Unlock()
}

// Sync запоминает список серверов и приводит запущенные процессы к нужному набору.
func (n *NaiveManager) Sync(servers []Server) {
	n.mu.Lock()
	n.want = map[string]Server{}
	n.order = n.order[:0]
	for _, s := range servers {
		if s.Type == "naive" && s.Enabled && s.LocalPort > 0 {
			n.want[s.ID] = s
			n.order = append(n.order, s.ID)
		}
	}
	for id := range n.probes {
		if _, ok := n.want[id]; !ok {
			delete(n.probes, id)
		}
	}
	if _, ok := n.want[n.pinned]; !ok {
		n.pinned = ""
	}
	started := n.reconcileLocked()
	cb := n.onActive
	n.mu.Unlock()
	n.notify(cb, started)
}

// Rebalance — пересчитать активный набор по последним проверкам.
func (n *NaiveManager) Rebalance() {
	n.mu.Lock()
	started := n.reconcileLocked()
	cb := n.onActive
	n.mu.Unlock()
	n.notify(cb, started)
}

func (n *NaiveManager) notify(cb func(Server), started []Server) {
	if cb == nil {
		return
	}
	for _, s := range started {
		s := s
		go func() {
			if waitPort(s.LocalPort, 10*time.Second) {
				cb(s)
			}
		}()
	}
}

// desiredLocked — ID серверов, которые должны быть запущены.
func (n *NaiveManager) desiredLocked() map[string]bool {
	out := map[string]bool{}
	if n.max <= 0 {
		for id := range n.want {
			out[id] = true
		}
		return out
	}
	slots := n.max
	if n.pinned != "" {
		out[n.pinned] = true
		slots--
	}
	idx := map[string]int{}
	cand := []string{}
	for i, id := range n.order {
		idx[id] = i
		if id != n.pinned {
			cand = append(cand, id)
		}
	}
	score := func(id string) int {
		p, ok := n.probes[id]
		switch {
		case !ok:
			return 1_000_000 // не проверялся — после проверенных живых, порядок списка
		case p.Err != "" || p.Delay <= 0:
			return 2_000_000 // недоступен — в конец
		}
		d := p.Delay
		if _, running := n.proc[id]; running {
			d = d * 7 / 10 // гистерезис: не дёргать рабочий процесс из-за мелкой разницы
		}
		return d
	}
	sort.SliceStable(cand, func(i, j int) bool {
		si, sj := score(cand[i]), score(cand[j])
		if si != sj {
			return si < sj
		}
		return idx[cand[i]] < idx[cand[j]]
	})
	for _, id := range cand {
		if slots <= 0 {
			break
		}
		out[id] = true
		slots--
	}
	return out
}

// reconcileLocked останавливает лишние процессы и запускает недостающие. Возвращает запущенные.
func (n *NaiveManager) reconcileLocked() []Server {
	desired := n.desiredLocked()
	for id, p := range n.proc {
		s, ok := n.want[id]
		if !ok || !desired[id] || p.key != naiveKey(s) {
			p.cancel()
			<-p.done
			delete(n.proc, id)
			if ok && !desired[id] {
				n.log.Info("naive в резерв", "server", s.Name)
			}
		}
	}
	if !n.Available() {
		if len(n.want) > 0 {
			n.log.Warn("naive-серверы есть, но бинарь naive отсутствует в образе", "bin", n.bin)
		}
		return nil
	}
	var started []Server
	for _, id := range n.order {
		if !desired[id] {
			continue
		}
		if _, ok := n.proc[id]; ok {
			continue
		}
		s := n.want[id]
		n.proc[id] = n.start(s)
		started = append(started, s)
	}
	return started
}

// Pin закрепляет сервер (ручной выбор): запускает его, если он в резерве, и ждёт открытия порта.
func (n *NaiveManager) Pin(ctx context.Context, id string) error {
	n.mu.Lock()
	s, ok := n.want[id]
	if !ok {
		n.mu.Unlock()
		return E("naive-сервер не найден или выключен", "naive server not found or disabled")
	}
	n.pinned = id
	started := n.reconcileLocked()
	cb := n.onActive
	n.mu.Unlock()
	n.notify(cb, started)
	if !n.Available() {
		return E("naive отсутствует в образе", "naive binary is missing in the image")
	}
	deadline := time.Now().Add(12 * time.Second)
	for time.Now().Before(deadline) {
		if waitPort(s.LocalPort, 300*time.Millisecond) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
	return E("naive не открыл порт за 12 с — см. журнал сервера", "naive did not open its port in 12 s - see the server log")
}

// Unpin снимает закрепление (режим не MANUAL): место отдаётся лучшему по проверке.
func (n *NaiveManager) Unpin() {
	n.mu.Lock()
	if n.pinned == "" {
		n.mu.Unlock()
		return
	}
	n.pinned = ""
	n.mu.Unlock()
	n.Rebalance()
}

// Kick — внеочередная полная проверка резерва (кнопка «Проверить всё»).
func (n *NaiveManager) Kick() {
	select {
	case n.kick <- struct{}{}:
	default:
	}
}

// Run — фоновые проверки пула. Без пула ничего не делает.
func (n *NaiveManager) Run(ctx context.Context) {
	if n.max <= 0 {
		return
	}
	select { // дать mihomo и процессам подняться
	case <-ctx.Done():
		return
	case <-time.After(20 * time.Second):
	}
	n.probeAll(ctx)
	full := time.NewTicker(n.probeEvery)
	active := time.NewTicker(n.activeEvery)
	defer full.Stop()
	defer active.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-full.C:
			n.probeAll(ctx)
		case <-n.kick:
			n.probeAll(ctx)
		case <-active.C:
			if n.checkActive(ctx) {
				n.Rebalance()
			}
		}
	}
}

// checkActive проверяет запущенные серверы через их порт. true — какой-то упал (нужна ротация).
func (n *NaiveManager) checkActive(ctx context.Context) bool {
	n.mu.Lock()
	type item struct {
		id   string
		port int
	}
	var list []item
	for id, p := range n.proc {
		if p.getState() == "running" {
			list = append(list, item{id, p.port})
		}
	}
	n.mu.Unlock()
	failed := false
	for _, it := range list {
		d, err := socksDelay(ctx, it.port, n.testURL, n.timeout)
		pr := Probe{Delay: d, At: time.Now()}
		if err != nil {
			pr.Delay, pr.Err = 0, err.Error()
		}
		n.mu.Lock()
		prev, had := n.probes[it.id]
		n.probes[it.id] = pr
		pinned := it.id == n.pinned
		n.mu.Unlock()
		if pr.Err != "" && !pinned && (!had || prev.Err == "") {
			failed = true
		}
	}
	return failed
}

// probeAll проверяет все серверы: активные — через их порт, резерв — по одному на служебном порту.
func (n *NaiveManager) probeAll(ctx context.Context) {
	n.checkActive(ctx)
	n.mu.Lock()
	var standby []string
	for _, id := range n.order {
		if _, running := n.proc[id]; !running {
			standby = append(standby, id)
		}
	}
	n.mu.Unlock()
	for _, id := range standby {
		if ctx.Err() != nil {
			return
		}
		_, _ = n.probeStandby(ctx, id)
	}
	n.Rebalance()
}

// ProbeNow — проверить сервер сейчас (кнопка «Проверить» / c N).
func (n *NaiveManager) ProbeNow(ctx context.Context, id string) (Probe, error) {
	n.mu.Lock()
	p, running := n.proc[id]
	_, known := n.want[id]
	n.mu.Unlock()
	if !known {
		return Probe{}, E("naive-сервер не найден или выключен", "naive server not found or disabled")
	}
	if running && p.getState() == "running" {
		d, err := socksDelay(ctx, p.port, n.testURL, n.timeout)
		pr := Probe{Delay: d, At: time.Now()}
		if err != nil {
			pr.Delay, pr.Err = 0, err.Error()
		}
		n.mu.Lock()
		n.probes[id] = pr
		n.mu.Unlock()
		return pr, nil
	}
	return n.probeStandby(ctx, id)
}

// probeStandby коротко поднимает naive резервного сервера на служебном порту и меряет задержку.
func (n *NaiveManager) probeStandby(ctx context.Context, id string) (Probe, error) {
	if !n.Available() {
		return Probe{}, E("naive отсутствует в образе", "naive binary is missing in the image")
	}
	if n.probePort <= 0 {
		return Probe{}, E("не задан порт проверки naive", "naive probe port is not set")
	}
	n.probeM.Lock()
	defer n.probeM.Unlock()
	n.mu.Lock()
	s, ok := n.want[id]
	n.mu.Unlock()
	if !ok {
		return Probe{}, E("naive-сервер не найден или выключен", "naive server not found or disabled")
	}
	pr := Probe{At: time.Now()}
	d, err := n.runProbe(ctx, s)
	if err != nil {
		pr.Err = err.Error()
	} else {
		pr.Delay = d
	}
	n.mu.Lock()
	if _, still := n.want[id]; still {
		n.probes[id] = pr
	}
	n.mu.Unlock()
	n.log.Debug("naive probe", "server", s.Name, "delay", pr.Delay, "err", pr.Err)
	return pr, nil
}

func (n *NaiveManager) runProbe(ctx context.Context, s Server) (int, error) {
	args, err := NaiveArgs(s.URI, n.probePort)
	if err != nil {
		return 0, err
	}
	pctx, cancel := context.WithTimeout(ctx, n.timeout+15*time.Second)
	defer cancel()
	args = append(args, n.resolverArgs(pctx, s.URI, newRing(10))...)
	cmd := exec.CommandContext(pctx, n.bin, args...)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 3 * time.Second
	if n.uid > 0 {
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(n.uid), Gid: uint32(n.uid)}}
	}
	out := newRing(20)
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	go out.Consume(pr)
	if err := cmd.Start(); err != nil {
		pw.Close()
		return 0, err
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); pw.Close(); close(exited) }()
	defer func() {
		cancel()
		<-exited
	}()
	ready := false
	for t := time.Now(); time.Since(t) < 10*time.Second; {
		select {
		case <-exited:
			return 0, fmt.Errorf("naive exited: %s", lastLine(out))
		default:
		}
		if waitPort(n.probePort, 300*time.Millisecond) {
			ready = true
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !ready {
		return 0, errors.New("naive did not open probe port")
	}
	return socksDelay(pctx, n.probePort, n.testURL, n.timeout)
}

func lastLine(r *ring) string {
	l := r.Lines()
	if len(l) == 0 {
		return "no output"
	}
	return l[len(l)-1]
}

// waitPort — открыт ли 127.0.0.1:port (одна попытка с таймаутом).
func waitPort(port int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 300*time.Millisecond)
		if err == nil {
			c.Close()
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// socksDelay — запрос testURL через socks5 127.0.0.1:port, мс до ответа сервера.
func socksDelay(ctx context.Context, port int, testURL string, timeout time.Duration) (int, error) {
	u, err := url.Parse(testURL)
	if err != nil || u.Hostname() == "" {
		return 0, fmt.Errorf("bad test url %q", testURL)
	}
	host := u.Hostname()
	tport := u.Port()
	if tport == "" {
		tport = "80"
		if u.Scheme == "https" {
			tport = "443"
		}
	}
	pn, _ := strconv.Atoi(tport)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	var d net.Dialer
	c, err := d.DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return 0, err
	}
	defer c.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(dl)
	}
	stop := context.AfterFunc(ctx, func() { _ = c.SetDeadline(time.Now()) })
	defer stop()
	if _, err := c.Write([]byte{5, 1, 0}); err != nil {
		return 0, err
	}
	b := make([]byte, 262)
	if _, err := io.ReadFull(c, b[:2]); err != nil {
		return 0, fmt.Errorf("socks: %w", err)
	}
	if b[0] != 5 || b[1] != 0 {
		return 0, errors.New("socks: auth rejected")
	}
	if len(host) > 255 {
		return 0, errors.New("socks: host too long")
	}
	req := []byte{5, 1, 0, 3, byte(len(host))}
	req = append(req, host...)
	req = binary.BigEndian.AppendUint16(req, uint16(pn))
	if _, err := c.Write(req); err != nil {
		return 0, err
	}
	if _, err := io.ReadFull(c, b[:4]); err != nil {
		return 0, fmt.Errorf("socks: %w", err)
	}
	if b[1] != 0 {
		return 0, fmt.Errorf("socks: connect failed (code %d)", b[1])
	}
	var skip int
	switch b[3] {
	case 1:
		skip = 4 + 2
	case 4:
		skip = 16 + 2
	case 3:
		if _, err := io.ReadFull(c, b[:1]); err != nil {
			return 0, err
		}
		skip = int(b[0]) + 2
	default:
		return 0, errors.New("socks: bad reply")
	}
	if _, err := io.ReadFull(c, b[:skip]); err != nil {
		return 0, err
	}
	var conn net.Conn = c
	if u.Scheme == "https" {
		tc := tls.Client(c, &tls.Config{ServerName: host})
		if err := tc.HandshakeContext(ctx); err != nil {
			return 0, fmt.Errorf("tls: %w", err)
		}
		conn = tc
	}
	path := u.RequestURI()
	if _, err := fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\nUser-Agent: mihomo-web\r\nConnection: close\r\n\r\n", path, host); err != nil {
		return 0, err
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return 0, fmt.Errorf("http: %w", err)
	}
	f := strings.Fields(line)
	if len(f) < 2 || !strings.HasPrefix(f[0], "HTTP/") {
		return 0, fmt.Errorf("http: bad response %q", strings.TrimSpace(line))
	}
	if code, _ := strconv.Atoi(f[1]); code < 200 || code >= 400 {
		return 0, fmt.Errorf("http status %s", f[1])
	}
	ms := int(time.Since(start).Milliseconds())
	if ms < 1 {
		ms = 1
	}
	return ms, nil
}

func naiveKey(s Server) string { return fmt.Sprintf("%d|%s", s.LocalPort, s.URI) }

func (n *NaiveManager) start(s Server) *naiveProc {
	ctx, cancel := context.WithCancel(context.Background())
	p := &naiveProc{key: naiveKey(s), port: s.LocalPort, cancel: cancel, done: make(chan struct{}), logs: newRing(300), state: "starting"}
	go func() {
		defer close(p.done)
		backoff := time.Second
		for {
			args, err := NaiveArgs(s.URI, s.LocalPort)
			if err != nil {
				p.setState("error: " + err.Error())
				p.logs.Add("config error: " + err.Error())
				<-ctx.Done()
				return
			}
			args = append(args, n.resolverArgs(ctx, s.URI, p.logs)...)
			cmd := exec.CommandContext(ctx, n.bin, args...)
			cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
			cmd.WaitDelay = 5 * time.Second
			if n.uid > 0 {
				// отдельный uid: в TUN-режиме mihomo исключает его из auto-route (exclude-uid),
				// иначе исходящий трафик naive зациклится обратно в mihomo
				cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(n.uid), Gid: uint32(n.uid)}}
			}
			pr, pw := io.Pipe()
			cmd.Stdout, cmd.Stderr = pw, pw
			go p.logs.Consume(pr)
			p.logs.Add(fmt.Sprintf("start: naive %s", redactArgs(args)))
			start := time.Now()
			if err := cmd.Start(); err != nil {
				pw.Close()
				p.setState("error: " + err.Error())
				p.logs.Add("start failed: " + err.Error())
			} else {
				p.mu.Lock()
				p.state, p.started = "running", start
				p.mu.Unlock()
				n.log.Info("naive started", "server", s.Name, "port", s.LocalPort, "pid", cmd.Process.Pid)
				err := cmd.Wait()
				pw.Close()
				if ctx.Err() != nil {
					n.log.Info("naive stopped", "server", s.Name)
					return
				}
				p.logs.Add(fmt.Sprintf("exited: %v", err))
				n.log.Warn("naive exited, restarting", "server", s.Name, "err", err)
				p.setState("restarting")
			}
			if time.Since(start) > time.Minute {
				backoff = time.Second
			}
			p.mu.Lock()
			p.restarts++
			p.mu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			if backoff < 30*time.Second {
				backoff *= 2
			}
		}
	}()
	return p
}

// resolverArgs: при заданном NAIVE_DNS резолвим хост сервера мимо системного DNS
// и передаём в naive через --host-resolver-rules (SNI/Host остаются доменом).
func (n *NaiveManager) resolverArgs(ctx context.Context, uri string, logs *ring) []string {
	host := NaiveHost(uri)
	if n.dns == "" || host == "" || isIP(host) {
		return nil
	}
	dnsAddr := n.dns
	if _, _, err := net.SplitHostPort(dnsAddr); err != nil {
		dnsAddr = net.JoinHostPort(dnsAddr, "53")
	}
	r := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		d := net.Dialer{Timeout: 3 * time.Second}
		return d.DialContext(ctx, network, dnsAddr)
	}}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ips, err := r.LookupIPAddr(cctx, host)
	if err != nil || len(ips) == 0 {
		logs.Add(fmt.Sprintf("resolve %s via %s failed: %v (используется системный DNS)", host, dnsAddr, err))
		return nil
	}
	ip := ips[0].IP
	for _, a := range ips {
		if a.IP.To4() != nil {
			ip = a.IP
			break
		}
	}
	logs.Add(fmt.Sprintf("resolve %s -> %s via %s", host, ip, dnsAddr))
	return []string{fmt.Sprintf("--host-resolver-rules=MAP %s %s", host, ip)}
}

func (n *NaiveManager) Status(id string) (NaiveStatus, bool) {
	n.mu.Lock()
	p, ok := n.proc[id]
	_, known := n.want[id]
	pinned := id == n.pinned
	var probe *Probe
	if pr, has := n.probes[id]; has {
		pc := pr
		probe = &pc
	}
	n.mu.Unlock()
	if !ok {
		if !known {
			return NaiveStatus{}, false
		}
		return NaiveStatus{State: "standby", Role: "standby", Probe: probe}, true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	st := NaiveStatus{State: p.state, Restarts: p.restarts, Role: "active", Probe: probe}
	if pinned {
		st.Role = "pinned"
	}
	if p.state == "running" {
		st.Uptime = int64(time.Since(p.started).Seconds())
	}
	return st, true
}

func (n *NaiveManager) Logs(id string) []string {
	n.mu.Lock()
	p, ok := n.proc[id]
	n.mu.Unlock()
	if !ok {
		return nil
	}
	return p.logs.Lines()
}

func (n *NaiveManager) StopAll() {
	n.mu.Lock()
	defer n.mu.Unlock()
	for id, p := range n.proc {
		p.cancel()
		<-p.done
		delete(n.proc, id)
	}
}

func (p *naiveProc) getState() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.state
}

func (p *naiveProc) setState(s string) {
	p.mu.Lock()
	p.state = s
	p.mu.Unlock()
}

func redactArgs(args []string) string {
	out := make([]string, len(args))
	for i, a := range args {
		if strings.HasPrefix(a, "--proxy=") {
			if at := strings.LastIndexByte(a, '@'); at > 0 {
				if sc := strings.Index(a, "://"); sc > 0 && sc < at {
					a = a[:sc+3] + "***" + a[at:]
				}
			}
		}
		out[i] = a
	}
	return strings.Join(out, " ")
}

// ring — кольцевой буфер строк лога.
type ring struct {
	mu    sync.Mutex
	lines []string
	max   int
}

func newRing(max int) *ring { return &ring{max: max} }

func (r *ring) Add(s string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, time.Now().Format("15:04:05 ")+s)
	if len(r.lines) > r.max {
		r.lines = r.lines[len(r.lines)-r.max:]
	}
}

func (r *ring) Consume(rd io.Reader) {
	sc := bufio.NewScanner(rd)
	sc.Buffer(make([]byte, 64*1024), 64*1024)
	for sc.Scan() {
		r.Add(sc.Text())
	}
}

func (r *ring) Lines() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.lines))
	copy(out, r.lines)
	return out
}
