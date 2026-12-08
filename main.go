package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	qrcode "github.com/skip2/go-qrcode"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	_ "modernc.org/sqlite"
)

type Config struct {
	DBPath        string
	SchedulesFile string
	StateFile     string
	Timezone      string
	ListenAddr    string
	APIToken      string
	SendWindow    time.Duration
}

type App struct {
	cfg       Config
	baseDir   string
	loc       *time.Location
	container *sqlstore.Container
	client    *whatsmeow.Client
	state     *State

	schedMu   sync.RWMutex
	schedules []Schedule

	qrMu   sync.RWMutex
	qrPNG  []byte
	qrCode string

	started time.Time
}

type scheduleInfo struct {
	At         string `json:"at"`
	Timezone   string `json:"timezone"`
	Recipients int    `json:"recipients"`
	Media      string `json:"media,omitempty"`
	Preview    string `json:"preview"`
}

func main() {
	log.SetFlags(log.LstdFlags)
	cfg := loadConfig()

	loc, err := time.LoadLocation(cfg.Timezone)
	if err != nil {
		log.Fatalf("timezone invalido %q: %v", cfg.Timezone, err)
	}

	if err := os.MkdirAll(filepath.Dir(cfg.DBPath), 0o755); err != nil {
		log.Fatalf("criar pasta do banco: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(cfg.StateFile), 0o755); err != nil {
		log.Fatalf("criar pasta do estado: %v", err)
	}

	state, err := LoadState(cfg.StateFile)
	if err != nil {
		log.Fatalf("carregar estado: %v", err)
	}

	app := &App{
		cfg:     cfg,
		baseDir: filepath.Dir(cfg.SchedulesFile),
		loc:     loc,
		state:   state,
		started: time.Now(),
	}
	if err := app.loadSchedules(); err != nil {
		log.Fatalf("carregar mensagens: %v", err)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	container, err := sqlstore.New(ctx, "sqlite", "file:"+cfg.DBPath+"?_foreign_keys=on&_pragma=busy_timeout(5000)", waLog.Stdout("WA-DB", "ERROR", false))
	if err != nil {
		log.Fatalf("abrir banco whatsmeow: %v", err)
	}
	app.container = container

	device, err := container.GetFirstDevice(ctx)
	if err != nil {
		log.Fatalf("carregar dispositivo: %v", err)
	}

	app.client = whatsmeow.NewClient(device, waLog.Stdout("WA", "INFO", false))
	app.client.AddEventHandler(app.eventHandler)

	srv := app.startHTTP()

	go app.runScheduler(ctx)

	if app.client.Store.ID == nil {
		log.Printf("[wa] Nenhuma sessao encontrada. Abra http://%s/qr para escanear o QR.", publicAddr(cfg.ListenAddr))
		go app.pairLoop(ctx)
	} else {
		log.Printf("[wa] Sessao encontrada: %s. Conectando...", app.client.Store.ID)
		go app.connectLoop(ctx)
	}

	<-ctx.Done()
	log.Printf("[app] Encerrando...")
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	_ = srv.Shutdown(shutdownCtx)
	app.client.Disconnect()
	_ = app.container.Close()
}

func loadConfig() Config {
	wd, _ := os.Getwd()
	return Config{
		DBPath:        env("WA_DB", filepath.Join(wd, "data", "whatsmeow.db")),
		SchedulesFile: env("SCHEDULES_FILE", filepath.Join(wd, "messages.txt")),
		StateFile:     env("STATE_FILE", filepath.Join(wd, "data", "state.json")),
		Timezone:      envFirst("WA_TIMEZONE", "TZ", "America/Sao_Paulo"),
		ListenAddr:    env("LISTEN_ADDR", "0.0.0.0:8093"),
		APIToken:      os.Getenv("API_TOKEN"),
		SendWindow:    envDuration("SEND_WINDOW", 10*time.Minute),
	}
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envFirst(keys ...string) string {
	for _, key := range keys {
		if v := os.Getenv(key); v != "" {
			return v
		}
	}
	return ""
}

func envDuration(key string, fallback time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return fallback
}

func (a *App) loadSchedules() error {
	schedules, err := LoadSchedules(a.cfg.SchedulesFile, a.cfg.Timezone)
	if err != nil {
		return err
	}
	a.schedMu.Lock()
	a.schedules = schedules
	a.schedMu.Unlock()

	total := 0
	for _, s := range schedules {
		total += len(s.Recipients)
	}
	log.Printf("[scheduler] %d horarios carregados (%d envios/dia) de %s", len(schedules), total, a.cfg.SchedulesFile)
	return nil
}

func (a *App) snapshotSchedules() []Schedule {
	a.schedMu.RLock()
	defer a.schedMu.RUnlock()
	return append([]Schedule(nil), a.schedules...)
}

func (a *App) resolveMedia(media string) string {
	if media == "" || filepath.IsAbs(media) {
		return media
	}
	return filepath.Join(a.baseDir, media)
}

func (a *App) scheduleInfos() []scheduleInfo {
	schedules := a.snapshotSchedules()
	out := make([]scheduleInfo, 0, len(schedules))
	for _, s := range schedules {
		preview := strings.ReplaceAll(s.Text, "\n", " ")
		if len(preview) > 120 {
			preview = preview[:120] + "..."
		}
		out = append(out, scheduleInfo{
			At:         s.At(),
			Timezone:   s.TZ,
			Recipients: len(s.Recipients),
			Media:      s.Media,
			Preview:    preview,
		})
	}
	return out
}

func (a *App) pairLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		if a.client.Store.ID != nil {
			break
		}

		qrChan, err := a.client.GetQRChannel(ctx)
		if err != nil {
			log.Printf("[wa] nao foi possivel abrir canal de QR: %v", err)
			if !sleep(ctx, 5*time.Second) {
				return
			}
			continue
		}
		if err := a.client.Connect(); err != nil {
			log.Printf("[wa] falha ao conectar para pareamento: %v", err)
			_ = sleep(ctx, 5*time.Second)
			continue
		}

		success := false
		for item := range qrChan {
			switch item.Event {
			case whatsmeow.QRChannelEventCode:
				a.setQR(item.Code)
				log.Printf("[wa] QR gerado. Escaneie em http://%s/qr (validade ~%s)", publicAddr(a.cfg.ListenAddr), item.Timeout)
			case whatsmeow.QRChannelEventError:
				log.Printf("[wa] erro no pareamento: %v", item.Error)
			case whatsmeow.QRChannelSuccess.Event:
				success = true
				a.clearQR()
				log.Printf("[wa] Pareamento concluido.")
			case whatsmeow.QRChannelTimeout.Event:
				a.clearQR()
				log.Printf("[wa] QR expirou; gerando um novo...")
			default:
				log.Printf("[wa] evento de QR: %s", item.Event)
			}
		}

		if success {
			break
		}
		if !sleep(ctx, 2*time.Second) {
			return
		}
	}

	if !sleep(ctx, 2*time.Second) {
		return
	}
	a.connectLoop(ctx)
}

func (a *App) connectLoop(ctx context.Context) {
	for {
		if a.client.IsConnected() {
			return
		}
		if err := a.client.Connect(); err != nil {
			log.Printf("[wa] falha ao conectar: %v", err)
			if !sleep(ctx, 15*time.Second) {
				return
			}
			continue
		}
		return
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

func (a *App) setQR(code string) {
	png, err := qrcode.Encode(code, qrcode.Medium, 512)
	if err != nil {
		log.Printf("[wa] falha ao gerar imagem do QR: %v", err)
		return
	}
	a.qrMu.Lock()
	a.qrCode = code
	a.qrPNG = png
	a.qrMu.Unlock()
}

func (a *App) clearQR() {
	a.qrMu.Lock()
	a.qrCode = ""
	a.qrPNG = nil
	a.qrMu.Unlock()
}

func (a *App) eventHandler(evt interface{}) {
	switch v := evt.(type) {
	case *events.Connected:
		a.clearQR()
		phone := ""
		if a.client.Store.ID != nil {
			phone = a.client.Store.ID.User
		}
		log.Printf("[wa] Conectado como %s", phone)
	case *events.Disconnected:
		log.Printf("[wa] Desconectado. O whatsmeow tentara reconectar.")
	case *events.StreamReplaced:
		log.Printf("[wa] Outra conexao assumiu esta sessao.")
	case *events.PairSuccess:
		a.clearQR()
		log.Printf("[wa] Pareado com %s (LID %s)", v.ID, v.LID)
	case *events.LoggedOut:
		log.Printf("[wa] Sessao encerrada pelo WhatsApp. Apagando credenciais para gerar novo QR...")
		if a.client.Store != nil {
			_ = a.client.Store.Delete(context.Background())
		}
		go func() {
			time.Sleep(2 * time.Second)
			os.Exit(1)
		}()
	case *events.ConnectFailure:
		log.Printf("[wa] Falha de conexao (%d): %s", v.Reason, v.Message)
	}
}

func (a *App) startHTTP() *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("/status", a.handleStatus)
	mux.HandleFunc("/qr", a.handleQR)
	mux.HandleFunc("/schedules", a.handleSchedules)
	mux.HandleFunc("/groups", a.handleGroups)
	mux.HandleFunc("/contacts", a.handleContacts)
	mux.HandleFunc("/reload", a.handleReload)
	mux.HandleFunc("/send", a.handleSend)

	srv := &http.Server{
		Addr:              a.cfg.ListenAddr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		log.Printf("[api] ouvindo em http://%s", a.cfg.ListenAddr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Printf("[api] erro: %v", err)
		}
	}()
	return srv
}

func (a *App) handleStatus(w http.ResponseWriter, r *http.Request) {
	type response struct {
		Paired      bool           `json:"paired"`
		Connected   bool           `json:"connected"`
		Phone       string         `json:"phone,omitempty"`
		LID         string         `json:"lid,omitempty"`
		PushName    string         `json:"push_name,omitempty"`
		Timezone    string         `json:"timezone"`
		Now         string         `json:"now"`
		Uptime      string         `json:"uptime"`
		QRAvailable bool           `json:"qr_available"`
		Schedules   []scheduleInfo `json:"schedules"`
	}

	phone := ""
	lid := ""
	pushName := ""
	if a.client.Store.ID != nil {
		phone = a.client.Store.ID.String()
	}
	if !a.client.Store.LID.IsEmpty() {
		lid = a.client.Store.LID.String()
	}
	pushName = a.client.Store.PushName

	a.qrMu.RLock()
	hasQR := len(a.qrPNG) > 0
	a.qrMu.RUnlock()

	writeJSON(w, http.StatusOK, response{
		Paired:      a.client.Store.ID != nil,
		Connected:   a.client.IsConnected(),
		Phone:       phone,
		LID:         lid,
		PushName:    pushName,
		Timezone:    a.cfg.Timezone,
		Now:         time.Now().In(a.loc).Format(time.RFC3339),
		Uptime:      time.Since(a.started).Round(time.Second).String(),
		QRAvailable: hasQR,
		Schedules:   a.scheduleInfos(),
	})
}

func (a *App) handleQR(w http.ResponseWriter, r *http.Request) {
	a.qrMu.RLock()
	png := append([]byte(nil), a.qrPNG...)
	a.qrMu.RUnlock()
	if len(png) == 0 {
		http.Error(w, "QR indisponivel: sessao ja pareada ou aguardando novo QR.", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(png)
}

func (a *App) handleSchedules(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, a.scheduleInfos())
}

func (a *App) handleGroups(w http.ResponseWriter, r *http.Request) {
	if !a.client.IsConnected() {
		http.Error(w, "WhatsApp desconectado", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	groups, err := a.client.GetJoinedGroups(ctx)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	type group struct {
		JID  string `json:"jid"`
		Name string `json:"name"`
	}
	out := make([]group, 0, len(groups))
	for _, g := range groups {
		out = append(out, group{JID: g.JID.String(), Name: g.GroupName.Name})
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *App) handleContacts(w http.ResponseWriter, r *http.Request) {
	if !a.client.IsConnected() {
		http.Error(w, "WhatsApp desconectado", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// Get all contacts from the store
	contacts, err := a.client.Store.Contacts.GetAllContacts(ctx)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	type contact struct {
		JID          string `json:"jid"`
		Name         string `json:"name,omitempty"`
		FirstName    string `json:"first_name,omitempty"`
		PushName     string `json:"push_name,omitempty"`
		BusinessName string `json:"business_name,omitempty"`
	}
	out := make([]contact, 0, len(contacts))
	for jid, c := range contacts {
		name := c.FullName
		if name == "" {
			name = c.PushName
		}
		if name == "" {
			name = c.FirstName
		}
		out = append(out, contact{
			JID:          jid.String(),
			Name:         name,
			FirstName:    c.FirstName,
			PushName:     c.PushName,
			BusinessName: c.BusinessName,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *App) handleReload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "use POST", http.StatusMethodNotAllowed)
		return
	}
	if !a.authorized(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if err := a.loadSchedules(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "schedules": a.scheduleInfos()})
}

func (a *App) handleSend(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "use POST", http.StatusMethodNotAllowed)
		return
	}
	if a.cfg.APIToken == "" {
		http.Error(w, "API_TOKEN nao configurado; /send desabilitado", http.StatusForbidden)
		return
	}
	if !a.authorized(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !a.client.IsConnected() {
		http.Error(w, "WhatsApp desconectado", http.StatusServiceUnavailable)
		return
	}

	var req struct {
		To    []string `json:"to"`
		Text  string   `json:"text"`
		Media string   `json:"media"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "json invalido: "+err.Error(), http.StatusBadRequest)
		return
	}
	if len(req.To) == 0 {
		http.Error(w, "informe ao menos um destinatario em to", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.Text) == "" && strings.TrimSpace(req.Media) == "" {
		http.Error(w, "informe text ou media", http.StatusBadRequest)
		return
	}

	type result struct {
		JID string `json:"jid"`
		OK  bool   `json:"ok"`
		Err string `json:"error,omitempty"`
	}
	results := make([]result, 0, len(req.To))
	for i, to := range req.To {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
		err := sendMessage(ctx, a.client, to, req.Text, a.resolveMedia(req.Media))
		cancel()
		if err != nil {
			results = append(results, result{JID: to, OK: false, Err: err.Error()})
		} else {
			results = append(results, result{JID: to, OK: true})
		}
		if i < len(req.To)-1 {
			select {
			case <-r.Context().Done():
				writeJSON(w, http.StatusOK, map[string]any{"results": results})
				return
			case <-time.After(1500 * time.Millisecond):
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}

func (a *App) authorized(r *http.Request) bool {
	if a.cfg.APIToken == "" {
		return true
	}
	expected := "Bearer " + a.cfg.APIToken
	got := r.Header.Get("Authorization")
	return subtle.ConstantTimeCompare([]byte(got), []byte(expected)) == 1
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func publicAddr(listenAddr string) string {
	_, port, err := net.SplitHostPort(listenAddr)
	if err != nil {
		port = "8093"
	}
	host := localIP()
	if host == "" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

func localIP() string {
	conn, err := net.Dial("udp", "8.8.8.8:80")
	if err != nil {
		return ""
	}
	defer conn.Close()
	if addr, ok := conn.LocalAddr().(*net.UDPAddr); ok {
		return addr.IP.String()
	}
	return ""
}
