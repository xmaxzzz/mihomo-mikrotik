// mihomo-web — веб-управление серверами для образа mihomo-mikrotik.
//
//	mihomo-web render  — сгенерировать servers.txt из servers.json (вызывается entrypoint до старта mihomo)
//	mihomo-web serve   — веб-панель + супервизор naive + монитор трафика
//	mihomo-web menu    — то же управление в консоли (через unix-сокет панели)
package main

import (
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed static
var staticFS embed.FS

var version = "dev"

type Config struct {
	WorkDir          string
	DataDir          string
	Listen           string
	User             string
	Password         string
	MihomoAPI        string
	Secret           string
	Provider         string
	TestURL          string
	NaiveBin         string
	NaiveUID         int
	NaiveBase        int
	NaiveDNS         string
	NaiveMax         int           // пул naive: сколько процессов держать запущенными (0 = все)
	NaiveProbeEvery  time.Duration // проверка резервных naive (по одному)
	NaiveActiveEvery time.Duration // проверка запущенных naive через их порт
	NaiveProbePort   int           // служебный порт для проверки резерва
	GroupSel         string
	GroupMan         string
	TimeoutMs        int

	Socket      string        // unix-сокет для консоли (без пароля, только root)
	MonInterval time.Duration // опрос соединений; 0 = монитор выключен
	StatusEvery time.Duration // сводка в журнал (RouterOS); 0 = выкл
	LogConns    bool          // каждое новое соединение в журнал
	StreamLevel string        // уровень журнала mihomo для веба/консоли
	SubEvery    time.Duration // обновление подписок, если подписка не задала свой интервал
	MixedPort   string        // mixed-порт mihomo: запасной путь скачивания подписки
}

func env(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

// envDur: длительность Go (10m, 90s) или число секунд.
func envDur(k string, def time.Duration) time.Duration {
	v := env(k, "")
	if v == "" {
		return def
	}
	if d, err := time.ParseDuration(v); err == nil && d > 0 {
		return d
	}
	if n, err := strconv.Atoi(v); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	return def
}

func envInt(k string, def int) int {
	if v, err := strconv.Atoi(env(k, "")); err == nil {
		return v
	}
	return def
}

func loadConfig() Config {
	wd := env("WORKDIR", "/etc/mihomo")
	return Config{
		WorkDir:          wd,
		DataDir:          env("WEB_DATA_DIR", filepath.Join(wd, "web")),
		Listen:           env("WEB_LISTEN", "0.0.0.0") + ":" + env("WEB_PORT", "8080"),
		User:             env("WEB_USER", "admin"),
		Password:         env("WEB_PASSWORD", os.Getenv("UI_SECRET")),
		MihomoAPI:        "http://127.0.0.1:" + env("UI_PORT", "9090"),
		Secret:           os.Getenv("UI_SECRET"),
		Provider:         env("WEB_PROVIDER", "WEB"),
		TestURL:          env("HEALTH_CHECK_URL", "https://www.gstatic.com/generate_204"),
		NaiveBin:         env("NAIVE_BIN", "/usr/bin/naive"),
		NaiveUID:         envInt("NAIVE_UID", 2080),
		NaiveBase:        envInt("NAIVE_BASE_PORT", 20800),
		NaiveDNS:         env("NAIVE_DNS", ""),
		NaiveMax:         envInt("NAIVE_MAX", 2),
		NaiveProbeEvery:  envDur("NAIVE_PROBE_INTERVAL", 10*time.Minute),
		NaiveActiveEvery: envDur("NAIVE_ACTIVE_CHECK", time.Minute),
		NaiveProbePort:   envInt("NAIVE_PROBE_PORT", envInt("NAIVE_BASE_PORT", 20800)-1),
		GroupSel:         env("WEB_GROUP_SELECTOR", "SELECTOR"),
		GroupMan:         env("WEB_GROUP_MANUAL", "MANUAL"),
		TimeoutMs:        envInt("HEALTH_CHECK_TIMEOUT", 5000),

		Socket:      env("WEB_SOCKET", "/run/mihomo-web.sock"),
		MonInterval: time.Duration(envInt("WEB_MONITOR_INTERVAL", 5)) * time.Second,
		StatusEvery: time.Duration(envInt("WEB_LOG_STATUS", 300)) * time.Second,
		LogConns:    envBool("WEB_LOG_CONNECTIONS", false),
		StreamLevel: env("WEB_LOG_STREAM_LEVEL", "info"),
		SubEvery:    time.Duration(envInt("WEB_SUB_INTERVAL", 12)) * time.Hour,
		MixedPort:   env("MIXED_PORT", "1080"),
	}
}

func envBool(k string, def bool) bool {
	switch strings.ToLower(env(k, "")) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	return def
}

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})).With("app", "mihomo-web")
	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	cfg := loadConfig()
	if strings.HasPrefix(cmd, "-") && cmd != "-v" && cmd != "--version" { // vpn --utf8 → меню с флагом
		os.Exit(runCLI(cfg, "menu", os.Args[1:]))
	}
	if isCLI(cmd) {
		os.Exit(runCLI(cfg, cmd, os.Args[2:]))
	}
	store, err := NewStore(cfg.DataDir, cfg.NaiveBase)
	if err != nil {
		logger.Error("store init failed", "err", err)
		os.Exit(1)
	}
	switch cmd {
	case "render":
		if err := store.Render(); err != nil {
			logger.Error("render failed", "err", err)
			os.Exit(1)
		}
		logger.Info("servers.txt rendered", "servers", len(store.List()))
	case "serve":
		os.Exit(serve(cfg, store, logger))
	case "version", "-v", "--version":
		fmt.Println(version)
	default:
		fmt.Fprintf(os.Stderr, "usage: %s [serve|render|version|menu|status|list|use|mode|test|conns|logs]\n", os.Args[0])
		os.Exit(2)
	}
}

type App struct {
	cfg    Config
	store  *Store
	mh     *Mihomo
	naive  *NaiveManager
	mon    *Monitor
	log    *slog.Logger
	applyM sync.Mutex
	subM   sync.Mutex // одно обновление подписок за раз
}

func serve(cfg Config, store *Store, logger *slog.Logger) int {
	app := &App{
		cfg:   cfg,
		store: store,
		mh:    NewMihomo(cfg.MihomoAPI, cfg.Secret, cfg.Provider, cfg.TestURL),
		naive: NewNaiveManager(cfg.NaiveBin, cfg.NaiveUID, cfg.NaiveDNS, logger, NaivePool{
			Max: cfg.NaiveMax, ProbeEvery: cfg.NaiveProbeEvery, ActiveEvery: cfg.NaiveActiveEvery,
			ProbePort: cfg.NaiveProbePort, TestURL: cfg.TestURL, Timeout: time.Duration(cfg.TimeoutMs+3000) * time.Millisecond,
		}),
		log: logger,
	}
	// сервер поднят пулом naive — mihomo сразу перепроверяет его, чтобы AUTO/FALLBACK увидели живым
	app.naive.SetOnActive(func(s Server) {
		for _, pn := range ProxyNames(&s) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Duration(cfg.TimeoutMs+3000)*time.Millisecond)
			_, _ = app.mh.Delay(ctx, pn, cfg.TimeoutMs)
			cancel()
		}
	})
	// Порт занимаем первым: второй экземпляр (ручной `mihomo-web serve`) должен упасть сразу,
	// не трогая naive и unix-сокет работающей панели.
	tcpLn, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		logger.Error("http server", "err", err)
		return 1
	}
	app.mon = NewMonitor(app.mh, logger, cfg.MonInterval, cfg.StatusEvery, cfg.LogConns, cfg.GroupSel, cfg.StreamLevel)
	monCtx, monStop := context.WithCancel(context.Background())
	defer monStop()
	go app.mon.Run(monCtx)
	if err := store.Render(); err != nil {
		logger.Error("render failed", "err", err)
	}
	app.naive.Sync(store.Expanded())
	go app.naive.Run(monCtx)
	go app.subLoop(monCtx)

	if cfg.Password == "" {
		logger.Warn("WEB_PASSWORD и UI_SECRET не заданы — панель открыта без пароля")
	}

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           app.routes(false),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      90 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		logger.Info("listening", "addr", cfg.Listen, "version", version, "naive", app.naive.Available(), "naive_max", cfg.NaiveMax)
		errCh <- srv.Serve(tcpLn)
	}()
	// консоль: unix-сокет, доступ только у root внутри контейнера — без пароля
	var sockSrv *http.Server
	if cfg.Socket != "" && cfg.Socket != "off" {
		if ln, err := listenUnix(cfg.Socket); err != nil {
			logger.Warn("console socket disabled", "path", cfg.Socket, "err", err)
		} else {
			sockSrv = &http.Server{Handler: app.routes(true), ReadHeaderTimeout: 10 * time.Second}
			go func() { _ = sockSrv.Serve(ln) }()
		}
	}
	// первичная синхронизация с mihomo, когда тот поднимется
	go func() {
		for i := 0; i < 60; i++ {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_, err := app.mh.Version(ctx)
			cancel()
			if err == nil {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				if err := app.mh.ReloadProvider(ctx); err != nil {
					logger.Warn("initial provider reload", "err", err)
				}
				cancel()
				app.restorePin()
				return
			}
			time.Sleep(2 * time.Second)
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	select {
	case s := <-sig:
		logger.Info("shutdown", "signal", s.String())
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("http server", "err", err)
			app.naive.StopAll()
			return 1
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
	if sockSrv != nil {
		_ = sockSrv.Shutdown(ctx)
		_ = os.Remove(cfg.Socket)
	}
	app.naive.StopAll()
	return 0
}

func (a *App) routes(local bool) http.Handler {
	mux := http.NewServeMux()
	sub, _ := fs.Sub(staticFS, "static")
	mux.Handle("GET /", http.FileServer(http.FS(sub)))
	mux.HandleFunc("GET /api/state", a.hState)
	mux.HandleFunc("POST /api/servers", a.hAdd)
	mux.HandleFunc("PUT /api/servers/{id}", a.hUpdate)
	mux.HandleFunc("DELETE /api/servers/{id}", a.hDelete)
	mux.HandleFunc("POST /api/servers/{id}/test", a.hTest)
	mux.HandleFunc("POST /api/servers/{id}/use", a.hUse)
	mux.HandleFunc("POST /api/servers/{id}/refresh", a.hRefresh)
	mux.HandleFunc("GET /api/servers/{id}/log", a.hLog)
	mux.HandleFunc("POST /api/test-all", a.hTestAll)
	mux.HandleFunc("POST /api/mode", a.hMode)
	mux.HandleFunc("POST /api/reorder", a.hReorder)
	mux.HandleFunc("GET /api/export", a.hExport)
	mux.HandleFunc("POST /api/import", a.hImport)
	mux.HandleFunc("GET /api/activity", a.hActivity)
	mux.HandleFunc("GET /api/connections", a.hConnections)
	mux.HandleFunc("GET /api/logs", a.hLogs)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })
	return a.middleware(mux, local)
}

func (a *App) middleware(next http.Handler, local bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if !local && r.URL.Path != "/healthz" && a.cfg.Password != "" {
			u, p, ok := r.BasicAuth()
			if !ok ||
				subtle.ConstantTimeCompare([]byte(u), []byte(a.cfg.User)) != 1 ||
				subtle.ConstantTimeCompare([]byte(p), []byte(a.cfg.Password)) != 1 {
				w.Header().Set("WWW-Authenticate", `Basic realm="mihomo-web", charset="UTF-8"`)
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		// защита от CSRF: изменяющие запросы только из нашего JS
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get("X-Mihomo-Web") != "1" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
		if strings.HasPrefix(r.URL.Path, "/api/") && r.Method != http.MethodGet {
			remote := r.RemoteAddr
			if local {
				remote = "console"
			}
			a.log.Info("api", "method", r.Method, "path", r.URL.Path, "remote", remote, "dur", time.Since(start).Round(time.Millisecond))
		}
	})
}

// apply: servers.json -> servers.txt -> naive -> reload провайдера в mihomo.
func (a *App) apply(ctx context.Context) string {
	a.applyM.Lock()
	defer a.applyM.Unlock()
	list := a.store.Expanded()
	a.naive.Sync(list)
	if hasNaive(list) {
		time.Sleep(700 * time.Millisecond) // дать naive открыть порт до health-check
	}
	if err := a.mh.ReloadProvider(ctx); err != nil {
		a.log.Warn("provider reload failed", "err", err)
		return err.Error()
	}
	// после reload у прокси пустая история задержек — обновляем в фоне,
	// заодно url-test/fallback пересчитают выбор
	go func() {
		hctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		if err := a.mh.HealthCheckAll(hctx); err != nil {
			a.log.Debug("background healthcheck", "err", err)
		}
	}()
	return ""
}

// restorePin: после перезапуска контейнера mihomo помнит ручной выбор (store-selected).
// Если в MANUAL выбран naive-сервер, а пул поднял другие — закрепляем выбранный, иначе трафик уйдёт в закрытый порт.
func (a *App) restorePin() {
	if !a.naive.Pooled() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	sel, err := a.mh.Group(ctx, a.cfg.GroupSel)
	if err != nil || sel.Now != a.cfg.GroupMan {
		return
	}
	man, err := a.mh.Group(ctx, a.cfg.GroupMan)
	if err != nil || man.Now == "" {
		return
	}
	for _, s := range a.store.Expanded() {
		if s.Type != "naive" || !s.Enabled {
			continue
		}
		for _, pn := range ProxyNames(&s) {
			if pn == man.Now {
				if err := a.naive.Pin(ctx, s.ID); err != nil {
					a.log.Warn("naive: не удалось закрепить выбранный вручную сервер", "server", s.Name, "err", err)
				} else {
					a.log.Info("naive: выбранный вручную сервер закреплён", "server", s.Name)
				}
				return
			}
		}
	}
}

func hasNaive(l []Server) bool {
	for _, s := range l {
		if s.Type == "naive" && s.Enabled {
			return true
		}
	}
	return false
}

type serverView struct {
	Server
	Host    string       `json:"host"`
	Port    string       `json:"port"`
	Proxies []string     `json:"proxies"`
	Loaded  bool         `json:"loaded"`
	Alive   bool         `json:"alive"`
	Delay   int          `json:"delay"`
	Active  bool         `json:"active"`
	Naive   *NaiveStatus `json:"naive,omitempty"`
	Standby bool         `json:"standby,omitempty"` // naive в резерве пула: процесса нет, Delay — из последней проверки
	Count   int          `json:"count,omitempty"`   // подписка: сколько серверов
}

func (a *App) hState(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	out := map[string]any{"version": version, "naive_available": a.naive.Available(), "naive_max": a.cfg.NaiveMax, "placeholder": EmptyPlaceholder}

	mver, merr := a.mh.Version(ctx)
	out["mihomo"] = map[string]any{"ok": merr == nil, "version": mver, "error": errStr(merr)}

	var loaded map[string]ProxyInfo
	var mode, manual, autoNow string
	if merr == nil {
		loaded, _ = a.mh.ProviderProxies(ctx)
		if g, err := a.mh.Group(ctx, a.cfg.GroupSel); err == nil {
			mode = g.Now
		}
		if g, err := a.mh.Group(ctx, a.cfg.GroupMan); err == nil {
			manual = g.Now
		}
		if mode != "" && mode != a.cfg.GroupMan && mode != "DIRECT" {
			if g, err := a.mh.Group(ctx, mode); err == nil {
				autoNow = g.Now
			}
		}
	}
	out["mode"], out["manual"], out["current"] = mode, manual, autoNow

	current := autoNow
	if mode == a.cfg.GroupMan {
		current = manual
	}
	views := []serverView{}
	for _, s := range a.store.Expanded() {
		v := serverView{Server: s, Proxies: ProxyNames(&s), Delay: -1}
		v.URI = "" // ссылки с секретами отдаём только в редактировании/экспорте
		if s.Type == "sub" {
			v.Host, v.Proxies = subHost(s.URI), nil
			if s.Sub != nil {
				si := *s.Sub
				v.Count, si.Items = len(si.Items), nil // ссылки серверов подписки не отдаём
				v.Sub = &si
			}
			views = append(views, v)
			continue
		}
		if p, err := ParseURI(s.URI); err == nil {
			v.Host, v.Port = p.Host, p.Port
		}
		for _, pn := range v.Proxies {
			if pi, ok := loaded[pn]; ok {
				v.Loaded = true
				v.Alive = v.Alive || pi.Alive
				if d := pi.LastDelay(); d > 0 && (v.Delay <= 0 || d < v.Delay) {
					v.Delay = d
				} else if v.Delay < 0 {
					v.Delay = d
				}
			}
			if pn == current {
				v.Active = true
			}
		}
		if s.Type == "naive" {
			if st, ok := a.naive.Status(s.ID); ok {
				v.Naive = &st
				if st.Role == "standby" {
					v.Standby, v.Delay = true, -1
					if st.Probe != nil {
						v.Delay = st.Probe.Delay
					}
				}
			}
		}
		views = append(views, v)
	}
	out["servers"] = views
	writeJSON(w, http.StatusOK, out)
}

func (a *App) hAdd(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Text string `json:"text"`
		Name string `json:"name"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	var added []Server
	var errs, subs []string
	en := wantEN(r)
	lines := strings.Split(strings.ReplaceAll(req.Text, "\r", ""), "\n")
	nonEmpty := 0
	for _, ln := range lines {
		ln = strings.TrimSpace(ln)
		if ln == "" || strings.HasPrefix(ln, "#") || strings.HasPrefix(ln, "//") {
			continue
		}
		nonEmpty++
		name := ""
		if nonEmpty == 1 {
			name = req.Name
		}
		s, err := a.store.Add(ln, name)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %s", short(ln), errText(err, en)))
			continue
		}
		added = append(added, s)
		if s.Type == "sub" {
			if n, err := a.refreshSub(r.Context(), s.ID); err != nil {
				errs = append(errs, fmt.Sprintf("%s: %s (%s)", s.Name, errText(err, en),
					tr(r, "подписка добавлена, обновите её позже", "subscription added, refresh it later")))
			} else {
				subs = append(subs, fmt.Sprintf("%s: %d", s.Name, n))
			}
		}
	}
	if nonEmpty == 0 {
		writeErr(w, http.StatusBadRequest, tr(r, "вставьте хотя бы одну ссылку", "paste at least one link"))
		return
	}
	warn := ""
	if len(added) > 0 {
		warn = a.apply(r.Context())
	}
	code := http.StatusOK
	if len(added) == 0 {
		code = http.StatusBadRequest
	}
	writeJSON(w, code, map[string]any{"added": len(added), "errors": errs, "warning": warn, "subs": subs})
}

func (a *App) hUpdate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var p Patch
	if !readJSON(w, r, &p) {
		return
	}
	if p.URI != nil && strings.TrimSpace(*p.URI) == "" {
		p.URI = nil // пустое поле = ссылку не менять
	}
	before, _ := a.store.Get(id)
	s, err := a.store.Update(id, p)
	if err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, errNotFound) {
			code = http.StatusNotFound
		}
		writeErr(w, code, errText(err, wantEN(r)))
		return
	}
	out := map[string]any{"server": s.ID}
	if s.Type == "sub" && s.Enabled && (s.URI != before.URI || !before.Enabled) {
		if _, err := a.refreshSub(r.Context(), s.ID); err != nil {
			out["error"] = errText(err, wantEN(r))
		}
	}
	out["warning"] = a.apply(r.Context())
	writeJSON(w, http.StatusOK, out)
}

func (a *App) hDelete(w http.ResponseWriter, r *http.Request) {
	if err := a.store.Delete(r.PathValue("id")); err != nil {
		writeErr(w, http.StatusNotFound, errText(err, wantEN(r)))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"warning": a.apply(r.Context())})
}

func (a *App) hTest(w http.ResponseWriter, r *http.Request) {
	s, ok := a.store.Get(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, errText(errNotFound, wantEN(r)))
		return
	}
	if s.Type == "naive" && s.Enabled {
		if st, ok := a.naive.Status(s.ID); ok && st.Role == "standby" {
			// в резерве процесса нет — mihomo проверить не может, проверяем сами на служебном порту
			ctx, cancel := context.WithTimeout(r.Context(), time.Duration(a.cfg.TimeoutMs+20000)*time.Millisecond)
			defer cancel()
			pr, err := a.naive.ProbeNow(ctx, s.ID)
			if err != nil {
				writeErr(w, http.StatusBadGateway, errText(err, wantEN(r)))
				return
			}
			out := map[string]any{"delay": pr.Delay, "standby": true}
			if pr.Err != "" {
				out["error"] = pr.Err
			}
			writeJSON(w, http.StatusOK, out)
			return
		}
	}
	res := map[string]int{}
	best := 0
	for _, pn := range a.proxyNamesFor(s) {
		ctx, cancel := context.WithTimeout(r.Context(), time.Duration(a.cfg.TimeoutMs+3000)*time.Millisecond)
		d, err := a.mh.Delay(ctx, pn, a.cfg.TimeoutMs)
		cancel()
		if err != nil {
			d = 0
		}
		res[pn] = d
		if d > 0 && (best == 0 || d < best) {
			best = d
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"delay": best, "detail": res})
}

func (a *App) hTestAll(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	a.naive.Kick() // резервные naive проверяются в фоне по одному
	if err := a.mh.HealthCheckAll(ctx); err != nil {
		writeErr(w, http.StatusBadGateway, errText(err, wantEN(r)))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *App) hUse(w http.ResponseWriter, r *http.Request) {
	s, ok := a.store.Get(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, errText(errNotFound, wantEN(r)))
		return
	}
	if s.Type == "sub" {
		writeErr(w, http.StatusBadRequest, tr(r, "это подписка — выберите сервер из неё", "this is a subscription - pick one of its servers"))
		return
	}
	if !s.Enabled {
		writeErr(w, http.StatusBadRequest, tr(r, "сервер выключен — сначала включите его", "server is disabled - enable it first"))
		return
	}
	names := ProxyNames(&s)
	if len(names) == 0 {
		writeErr(w, http.StatusBadRequest, tr(r, "у сервера нет прокси", "server has no proxies"))
		return
	}
	name := names[0]
	if q := r.URL.Query().Get("proxy"); q != "" {
		for _, n := range names {
			if n == q {
				name = q
			}
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	if s.Type == "naive" {
		// из резерва пула — запустить и закрепить; место отдаётся за счёт худшего активного
		if err := a.naive.Pin(ctx, s.ID); err != nil {
			writeErr(w, http.StatusBadGateway, errText(err, wantEN(r)))
			return
		}
		dctx, dcancel := context.WithTimeout(ctx, time.Duration(a.cfg.TimeoutMs+3000)*time.Millisecond)
		_, _ = a.mh.Delay(dctx, name, a.cfg.TimeoutMs)
		dcancel()
	}
	if err := a.mh.Select(ctx, a.cfg.GroupMan, name); err != nil {
		writeErr(w, http.StatusBadGateway, errText(err, wantEN(r)))
		return
	}
	if err := a.mh.Select(ctx, a.cfg.GroupSel, a.cfg.GroupMan); err != nil {
		// свой конфиг (env CONFIG) без MANUAL в SELECTOR: пробуем поставить сервер прямо в SELECTOR
		if err2 := a.mh.Select(ctx, a.cfg.GroupSel, name); err2 != nil {
			writeErr(w, http.StatusBadGateway, tr(r,
				"в группе "+a.cfg.GroupSel+" нет "+a.cfg.GroupMan+" и самого сервера — свой конфиг (env CONFIG)? Уберите CONFIG или добавьте "+a.cfg.GroupMan+" в "+a.cfg.GroupSel+": "+err.Error(),
				"group "+a.cfg.GroupSel+" contains neither "+a.cfg.GroupMan+" nor the server - custom config (env CONFIG)? Remove CONFIG or add "+a.cfg.GroupMan+" to "+a.cfg.GroupSel+": "+err.Error()))
			return
		}
	}
	_ = a.mh.CloseConnections(ctx)
	a.mon.Event("info", "выбран вручную: "+name, "selected manually: "+name)
	go a.mon.pollVia(context.Background())
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "proxy": name})
}

var allowedModes = map[string]bool{"AUTO": true, "FALLBACK": true, "MANUAL": true, "LOADBALANCE": true, "DIRECT": true}

func (a *App) hMode(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Mode string `json:"mode"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	if !allowedModes[req.Mode] {
		writeErr(w, http.StatusBadRequest, tr(r, "неизвестный режим", "unknown mode"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	if err := a.mh.Select(ctx, a.cfg.GroupSel, req.Mode); err != nil {
		writeErr(w, http.StatusBadGateway, errText(err, wantEN(r)))
		return
	}
	if req.Mode != a.cfg.GroupMan {
		a.naive.Unpin() // ручной выбор снят — место закреплённого naive отдаётся лучшему
	}
	_ = a.mh.CloseConnections(ctx)
	a.mon.Event("info", "режим: "+req.Mode, "mode: "+req.Mode)
	go a.mon.pollVia(context.Background())
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *App) hReorder(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs []string `json:"ids"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	for i, id := range req.IDs {
		o := i
		if _, err := a.store.Update(id, Patch{Order: &o}); err != nil && !errors.Is(err, errNotFound) && !errors.Is(err, errChild) {
			writeErr(w, http.StatusInternalServerError, errText(err, wantEN(r)))
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"warning": a.apply(r.Context())})
}

func (a *App) hLog(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"lines": a.naive.Logs(r.PathValue("id"))})
}

func (a *App) hExport(w http.ResponseWriter, r *http.Request) {
	if id := r.URL.Query().Get("id"); id != "" {
		s, ok := a.store.Get(id)
		if !ok {
			writeErr(w, http.StatusNotFound, errText(errNotFound, wantEN(r)))
			return
		}
		writeJSON(w, http.StatusOK, s)
		return
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="mihomo-servers-%s.json"`, time.Now().Format("20060102-1504")))
	writeJSON(w, http.StatusOK, map[string]any{"version": 1, "servers": a.store.List()})
}

func (a *App) hImport(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Servers []Server `json:"servers"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	if len(req.Servers) == 0 {
		writeErr(w, http.StatusBadRequest, tr(r, "в файле нет серверов", "no servers in the file"))
		return
	}
	n, errs, err := a.store.Replace(req.Servers)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, errText(err, wantEN(r)))
		return
	}
	go a.refreshDue(context.Background(), true) // подписки из бэкапа — обновить
	writeJSON(w, http.StatusOK, map[string]any{"imported": n, "errors": errs, "warning": a.apply(r.Context())})
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(io.LimitReader(r.Body, 2<<20))
	if err := dec.Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, tr(r, "неверный JSON: ", "bad JSON: ")+err.Error())
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func errStr(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func short(s string) string {
	if i := strings.Index(s, "://"); i > 0 && len(s) > i+3+12 {
		return s[:i+3+12] + "…"
	}
	return s
}

func (a *App) hActivity(w http.ResponseWriter, r *http.Request) {
	n, _ := strconv.Atoi(r.URL.Query().Get("recent"))
	if n <= 0 {
		n = 30
	}
	writeJSON(w, http.StatusOK, a.mon.Activity(n))
}

func (a *App) hConnections(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"connections": a.mon.Connections()})
}

func (a *App) hLogs(w http.ResponseWriter, r *http.Request) {
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > logMax {
		limit = 200
	}
	writeJSON(w, http.StatusOK, map[string]any{"lines": a.mon.Logs(after, limit, r.URL.Query().Get("q")), "level": a.cfg.StreamLevel})
}

func listenUnix(path string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	_ = os.Remove(path) // остался от прошлого запуска
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}

// proxyNamesFor — имена прокси в mihomo; у подписки — всех её серверов.
func (a *App) proxyNamesFor(s Server) []string {
	if s.Type != "sub" {
		return ProxyNames(&s)
	}
	var out []string
	for _, sv := range a.store.Expanded() {
		if sv.Parent == s.ID {
			out = append(out, ProxyNames(&sv)...)
		}
	}
	return out
}

// refreshSub скачивает подписку и сохраняет её серверы. Возвращает число серверов.
// apply (naive + reload mihomo) — на вызывающем.
func (a *App) refreshSub(ctx context.Context, id string) (int, error) {
	sv, ok := a.store.Get(id)
	if !ok || sv.Type != "sub" {
		return 0, errNotFound
	}
	a.subM.Lock()
	defer a.subM.Unlock()
	fctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	res, ferr := FetchSub(fctx, sv.URI, "http://127.0.0.1:"+a.cfg.MixedPort, "mihomo-web/"+version)
	changed, err := a.store.SetSubResult(id, res, ferr)
	if err != nil {
		return 0, err
	}
	if ferr != nil {
		a.log.Warn(rosLine("subscription refresh failed: "+sv.Name), "err", errText(ferr, true))
		a.mon.Event("bad", "подписка «"+sv.Name+"»: "+errText(ferr, false), "subscription "+sv.Name+": "+errText(ferr, true))
		return 0, ferr
	}
	n := len(res.Items)
	a.log.Info(rosLine(fmt.Sprintf("subscription %s: %d servers, changed=%v, skipped=%s", sv.Name, n, changed, skippedText(res.Skipped))))
	if changed {
		a.mon.Event("info", fmt.Sprintf("подписка «%s» обновлена: %d серверов", sv.Name, n),
			fmt.Sprintf("subscription %s updated: %d servers", sv.Name, n))
	}
	return n, nil
}

// refreshDue обновляет подписки, которым пора (force — все включённые), и применяет изменения.
func (a *App) refreshDue(ctx context.Context, force bool) {
	now := time.Now()
	did := false
	for _, sv := range a.store.List() {
		if sv.Type != "sub" || !sv.Enabled {
			continue
		}
		if !force && !subDue(sv, now, a.cfg.SubEvery, 30*time.Minute) {
			continue
		}
		if _, err := a.refreshSub(ctx, sv.ID); err == nil {
			did = true
		}
	}
	if did {
		a.apply(ctx)
	}
}

// subLoop — фоновое обновление подписок.
func (a *App) subLoop(ctx context.Context) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(30 * time.Second): // дать mihomo подняться
	}
	t := time.NewTicker(10 * time.Minute)
	defer t.Stop()
	for {
		a.refreshDue(ctx, false)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (a *App) hRefresh(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sv, ok := a.store.Get(id)
	if !ok || sv.Type != "sub" {
		writeErr(w, http.StatusNotFound, tr(r, "подписка не найдена", "subscription not found"))
		return
	}
	n, err := a.refreshSub(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusBadGateway, errText(err, wantEN(r)))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"count": n, "warning": a.apply(r.Context())})
}
