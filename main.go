// Runed Poodle telemetry: one ingest process hosting multiple games.
//
// Cynthion stays on POST /v1/events, POST /v1/crash, POST /v1/bugreport
// (INGEST_API_KEY, tables events/crashes/bugreports). Those paths are not
// renamed here; that is a later migration.
// ManRocket is game-scoped on POST /v1/manrocket/events, /v1/manrocket/crash,
// and /v1/manrocket/bugreport (MANROCKET_INGEST_API_KEY, manrocket_* tables).
// See manrocket_ingest.go. Public ManRocket community routes are separate.
// Every game, Cynthion included, can also use the game-keyed routes
// POST /v1/games/{game_id}/{events,crash,bugreport}; see game_ingest.go.
// Launch Laser 1 is game-scoped on POST /v1/launchlaser1/events and
// /v1/launchlaser1/crash (LAUNCHLASER1_INGEST_API_KEY, launchlaser1_* tables).
// See launchlaser1_ingest.go.
// Plus a /health probe.
// SQLite storage (modernc.org/sqlite — pure Go, no CGO).
// Auth: X-API-Key header.
// Rate limit: per-IP token bucket via golang.org/x/time/rate.
//
// The binary, Docker image, and public host are still cynthion-telemetry /
// api.cynthiongame.com.
//
// Designed for the cynthion-au droplet:
//   - Listens on :8090 inside Docker, port mapped to 127.0.0.1:8090 on host
//   - Caddy (in /srv/asteroids-mmo/) reverse-proxies api.cynthiongame.com -> host.docker.internal:8090
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

	"golang.org/x/time/rate"
	_ "modernc.org/sqlite"
)

const (
	maxBodyBytes       = 4 << 20 // 4 MB — boot logs run a few KB but allow headroom
	maxEventsPerBatch  = 200
	maxBugReportBytes  = 32 << 20 // 32 MB — bug report zip (report.json + logs + screenshot + save snapshot)
	bugReportMemBuffer = 8 << 20  // keep up to 8 MB in memory while parsing, spill the rest to temp files
)

type Config struct {
	Listen             string
	APIKey             string
	ManRocketAPIKey    string
	LaunchLaser1APIKey string
	DBPath             string
}

func loadConfig() Config {
	c := Config{
		Listen:             envOr("LISTEN_ADDR", ":8090"),
		APIKey:             os.Getenv("INGEST_API_KEY"),
		ManRocketAPIKey:    os.Getenv("MANROCKET_INGEST_API_KEY"),
		LaunchLaser1APIKey: os.Getenv("LAUNCHLASER1_INGEST_API_KEY"),
		DBPath:             envOr("DB_PATH", "/data/events.db"),
	}
	if c.APIKey == "" {
		log.Fatal("INGEST_API_KEY env var is required")
	}
	if len(c.APIKey) < 24 {
		log.Fatal("INGEST_API_KEY must be at least 24 characters")
	}
	// ManRocket ingest is optional at boot so a deploy without the new key
	// cannot take down Cynthion. Those routes return 401 until it is set.
	if len(parseIngestKeys(c.ManRocketAPIKey)) == 0 {
		log.Print("MANROCKET_INGEST_API_KEY unset or shorter than 24 characters; POST /v1/manrocket/events, /v1/manrocket/crash, and /v1/manrocket/bugreport will return 401")
	} else {
		log.Printf("manrocket ingest auth enabled (MANROCKET_INGEST_API_KEY, %d key(s))", len(parseIngestKeys(c.ManRocketAPIKey)))
	}
	if len(parseIngestKeys(c.LaunchLaser1APIKey)) == 0 {
		log.Print("LAUNCHLASER1_INGEST_API_KEY unset or shorter than 24 characters; POST /v1/launchlaser1/events and /v1/launchlaser1/crash will return 401")
	} else {
		log.Printf("launchlaser1 ingest auth enabled (LAUNCHLASER1_INGEST_API_KEY, %d key(s))", len(parseIngestKeys(c.LaunchLaser1APIKey)))
	}
	return c
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// ------------- store -------------

const schema = `
CREATE TABLE IF NOT EXISTS events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    received_at INTEGER NOT NULL,
    client_ts INTEGER,
    install_id TEXT NOT NULL,
    session_id TEXT,
    app_version TEXT,
    os TEXT,
    gpu TEXT,
    steam_id TEXT,
    persona_name TEXT,
    country TEXT,
    language TEXT,
    event_type TEXT NOT NULL,
    payload TEXT
);
CREATE INDEX IF NOT EXISTS idx_events_install ON events(install_id);
CREATE INDEX IF NOT EXISTS idx_events_received ON events(received_at);
CREATE INDEX IF NOT EXISTS idx_events_type ON events(event_type);

CREATE TABLE IF NOT EXISTS crashes (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    received_at INTEGER NOT NULL,
    install_id TEXT NOT NULL,
    session_id TEXT,
    app_version TEXT,
    os TEXT,
    gpu TEXT,
    error_summary TEXT,
    boot_log TEXT,
    player_log TEXT,
    payload TEXT
);
CREATE INDEX IF NOT EXISTS idx_crashes_install ON crashes(install_id);
CREATE INDEX IF NOT EXISTS idx_crashes_received ON crashes(received_at);

CREATE TABLE IF NOT EXISTS bugreports (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    received_at INTEGER NOT NULL,
    install_id TEXT NOT NULL,
    session_id TEXT,
    app_version TEXT,
    os TEXT,
    gpu TEXT,
    category TEXT,
    severity TEXT,
    description TEXT,
    expected_behavior TEXT,
    archive_name TEXT,
    archive_size INTEGER
);
CREATE INDEX IF NOT EXISTS idx_bugreports_install ON bugreports(install_id);
CREATE INDEX IF NOT EXISTS idx_bugreports_received ON bugreports(received_at);

CREATE TABLE IF NOT EXISTS leaderboard (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    received_at INTEGER NOT NULL,
    game TEXT NOT NULL,
    mode TEXT NOT NULL,
    level INTEGER NOT NULL DEFAULT 0,
    time_ms INTEGER NOT NULL,
    name TEXT NOT NULL,
    install_id TEXT NOT NULL,
    app_version TEXT
);
CREATE INDEX IF NOT EXISTS idx_lb_game_mode_time ON leaderboard(game, mode, time_ms);
CREATE INDEX IF NOT EXISTS idx_lb_game_mode_level_time ON leaderboard(game, mode, level, time_ms);
CREATE TABLE IF NOT EXISTS manrocket_levels (
	id TEXT PRIMARY KEY,
	received_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	title TEXT NOT NULL,
	author TEXT NOT NULL,
	install_id TEXT NOT NULL,
	votes INTEGER NOT NULL DEFAULT 0,
	play_count INTEGER NOT NULL DEFAULT 0,
	completion_count INTEGER NOT NULL DEFAULT 0,
	loves INTEGER NOT NULL DEFAULT 0,
	hates INTEGER NOT NULL DEFAULT 0,
	starter INTEGER NOT NULL DEFAULT 0,
	payload TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS manrocket_level_votes (
	level_id TEXT NOT NULL,
	install_id TEXT NOT NULL,
	value INTEGER NOT NULL,
	PRIMARY KEY (level_id, install_id)
);
CREATE INDEX IF NOT EXISTS idx_mr_levels_votes ON manrocket_levels(votes DESC, received_at DESC);
CREATE INDEX IF NOT EXISTS idx_mr_levels_new ON manrocket_levels(received_at DESC);

`

type Store struct{ db *sql.DB }

func openStore(path string) (*Store, error) {
	dsn := path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open: %w", err)
	}
	if _, err := db.Exec(schema); err != nil {
		return nil, fmt.Errorf("schema: %w", err)
	}
	// Idempotent migrations: CREATE TABLE IF NOT EXISTS won't add columns to a
	// pre-existing events table. Add identity columns; ignore "duplicate column"
	// on DBs that already have them.
	for _, col := range []string{"steam_id", "persona_name", "country", "language"} {
		if _, err := db.Exec("ALTER TABLE events ADD COLUMN " + col + " TEXT"); err != nil &&
			!strings.Contains(err.Error(), "duplicate column") {
			return nil, fmt.Errorf("migrate %s: %w", col, err)
		}
	}
	// Index on steam_id created here, AFTER the column exists (the schema block above
	// runs before the migration, so it can't reference steam_id on a pre-existing DB).
	if _, err := db.Exec("CREATE INDEX IF NOT EXISTS idx_events_steam ON events(steam_id)"); err != nil {
		return nil, fmt.Errorf("index steam_id: %w", err)
	}
	st := &Store{db: db}
	if err := st.ensureLeaderboardCourseColumn(); err != nil {
		return nil, fmt.Errorf("leaderboard course column: %w", err)
	}
	if err := st.ensureLeaderboardScoreColumn(); err != nil {
		return nil, fmt.Errorf("leaderboard score column: %w", err)
	}
	if err := st.ensureWhiteboardSchema(); err != nil {
		return nil, fmt.Errorf("whiteboard schema: %w", err)
	}
	if err := st.ensurePhrasesSchema(); err != nil {
		return nil, fmt.Errorf("phrases schema: %w", err)
	}
	if err := st.ensureNamesSchema(); err != nil {
		return nil, fmt.Errorf("names schema: %w", err)
	}
	if err := st.ensureFeedbackSchema(); err != nil {
		return nil, fmt.Errorf("feedback schema: %w", err)
	}
	if err := st.ensureManRocketIngestSchema(); err != nil {
		return nil, fmt.Errorf("manrocket ingest schema: %w", err)
	}
	if err := st.ensureLaunchLaser1IngestSchema(); err != nil {
		return nil, fmt.Errorf("launchlaser1 ingest schema: %w", err)
	}
	if err := st.ensureGameIngestSchema(); err != nil {
		return nil, fmt.Errorf("game ingest schema: %w", err)
	}
	if err := st.ensureManRocketLevelPlaySchema(); err != nil {
		return nil, fmt.Errorf("manrocket level play schema: %w", err)
	}
	if err := st.ensureManRocketLevelLoveHateSchema(); err != nil {
		return nil, fmt.Errorf("manrocket level love/hate schema: %w", err)
	}
	if err := st.ensureManRocketLevelStarterSchema(); err != nil {
		return nil, fmt.Errorf("manrocket level starter schema: %w", err)
	}
	if err := st.ensureManRocketSocialSchema(); err != nil {
		return nil, fmt.Errorf("manrocket social schema: %w", err)
	}
	return st, nil
}

func (s *Store) Close() error { return s.db.Close() }

type Event struct {
	ClientTS  int64           `json:"client_ts"`
	EventType string          `json:"event_type"`
	Payload   json.RawMessage `json:"payload,omitempty"`
}

type EventsBatch struct {
	InstallID   string  `json:"install_id"`
	SessionID   string  `json:"session_id"`
	AppVersion  string  `json:"app_version"`
	OS          string  `json:"os"`
	GPU         string  `json:"gpu"`
	SteamID     string  `json:"steam_id"`
	PersonaName string  `json:"persona_name"`
	Country     string  `json:"country"`
	Language    string  `json:"language"`
	Events      []Event `json:"events"`
}

type Crash struct {
	InstallID    string          `json:"install_id"`
	SessionID    string          `json:"session_id"`
	AppVersion   string          `json:"app_version"`
	OS           string          `json:"os"`
	GPU          string          `json:"gpu"`
	ErrorSummary string          `json:"error_summary"`
	BootLog      string          `json:"boot_log,omitempty"`
	PlayerLog    string          `json:"player_log,omitempty"`
	Payload      json.RawMessage `json:"payload,omitempty"`
}

type BugReport struct {
	InstallID        string
	SessionID        string
	AppVersion       string
	OS               string
	GPU              string
	Category         string
	Severity         string
	Description      string
	ExpectedBehavior string
	ArchiveName      string
	ArchiveSize      int64
}

func (s *Store) insertEvents(ctx context.Context, b EventsBatch, receivedAt int64) (int, error) {
	if len(b.Events) == 0 {
		return 0, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO events
        (received_at, client_ts, install_id, session_id, app_version, os, gpu, steam_id, persona_name, country, language, event_type, payload)
        VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	n := 0
	for _, e := range b.Events {
		payload := string(e.Payload)
		if payload == "" {
			payload = "{}"
		}
		if _, err := stmt.ExecContext(ctx,
			receivedAt, e.ClientTS, b.InstallID, b.SessionID, b.AppVersion, b.OS, b.GPU,
			b.SteamID, b.PersonaName, b.Country, b.Language,
			e.EventType, payload); err != nil {
			return n, err
		}
		n++
	}
	return n, tx.Commit()
}

func (s *Store) insertCrash(ctx context.Context, c Crash, receivedAt int64) (int64, error) {
	payload := string(c.Payload)
	if payload == "" {
		payload = "{}"
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO crashes
        (received_at, install_id, session_id, app_version, os, gpu, error_summary, boot_log, player_log, payload)
        VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		receivedAt, c.InstallID, c.SessionID, c.AppVersion, c.OS, c.GPU,
		c.ErrorSummary, c.BootLog, c.PlayerLog, payload)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) insertBugReport(ctx context.Context, b BugReport, receivedAt int64) (int64, error) {
	res, err := s.db.ExecContext(ctx, `INSERT INTO bugreports
        (received_at, install_id, session_id, app_version, os, gpu, category, severity, description, expected_behavior, archive_name, archive_size)
        VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		receivedAt, b.InstallID, b.SessionID, b.AppVersion, b.OS, b.GPU,
		b.Category, b.Severity, b.Description, b.ExpectedBehavior, b.ArchiveName, b.ArchiveSize)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// ------------- middleware -------------

type ipLimiter struct {
	mu      sync.Mutex
	clients map[string]*rate.Limiter
	r       rate.Limit
	burst   int
}

func newIPLimiter(rps float64, burst int) *ipLimiter {
	return &ipLimiter{
		clients: make(map[string]*rate.Limiter),
		r:       rate.Limit(rps),
		burst:   burst,
	}
}

func (il *ipLimiter) get(ip string) *rate.Limiter {
	il.mu.Lock()
	defer il.mu.Unlock()
	lim, ok := il.clients[ip]
	if !ok {
		lim = rate.NewLimiter(il.r, il.burst)
		il.clients[ip] = lim
	}
	return lim
}

func clientIP(r *http.Request) string {
	// Caddy sets X-Forwarded-For; trust it because we're behind our own reverse proxy.
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		for i := 0; i < len(xff); i++ {
			if xff[i] == ',' {
				return xff[:i]
			}
		}
		return xff
	}
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	return ip
}

func (s *server) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != s.cfg.APIKey {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

func (s *server) withRateLimit(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.limiter.get(clientIP(r)).Allow() {
			http.Error(w, "rate limited", http.StatusTooManyRequests)
			return
		}
		next(w, r)
	}
}

func (s *server) withLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ww := &statusWriter{ResponseWriter: w, status: 200}
		next.ServeHTTP(ww, r)
		log.Printf("%s %s %d %s %dms ua=%q",
			clientIP(r), r.Method+" "+r.URL.Path, ww.status,
			r.UserAgent(), time.Since(start).Milliseconds(), r.UserAgent())
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(s int) { w.status = s; w.ResponseWriter.WriteHeader(s) }

// ------------- handlers -------------

type server struct {
	cfg             Config
	store           *Store
	limiter         *ipLimiter
	bugReportDir    string
	manrocketBugDir string
	gameBugRoot     string               // data/game_bugreports, one subdir per unified game
	games           map[string]*gameSpec // nil means defaultGameRegistry
	dailyOnce       sync.Once
	dailyCaps       *dailyCounter
}

func (s *server) health(w http.ResponseWriter, r *http.Request) {
	// Service id in the probe body stays "cynthion-telemetry". The product
	// name is Runed Poodle; the public hostname is still api.cynthiongame.com.
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"ok":true,"service":"cynthion-telemetry"}`))
}

func (s *server) ingestEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	var b EventsBatch
	if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
		http.Error(w, "bad json: "+err.Error(), http.StatusBadRequest)
		return
	}
	if b.InstallID == "" {
		http.Error(w, "install_id required", http.StatusBadRequest)
		return
	}
	if len(b.Events) > maxEventsPerBatch {
		http.Error(w, "too many events in batch", http.StatusBadRequest)
		return
	}
	n, err := s.store.insertEvents(r.Context(), b, time.Now().UnixMilli())
	if err != nil {
		log.Printf("insert events failed: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "received": n})
}

func (s *server) ingestCrash(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	var c Crash
	if err := json.NewDecoder(r.Body).Decode(&c); err != nil {
		http.Error(w, "bad json: "+err.Error(), http.StatusBadRequest)
		return
	}
	if c.InstallID == "" {
		http.Error(w, "install_id required", http.StatusBadRequest)
		return
	}
	id, err := s.store.insertCrash(r.Context(), c, time.Now().UnixMilli())
	if err != nil {
		log.Printf("insert crash failed: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id})
}

// ingestBugReport accepts a multipart/form-data upload: metadata text fields plus an
// "archive" file (the zipped bug report — report.json + logs + screenshot + save snapshot).
// The zip is written to disk under bugReportDir; a metadata row goes into the bugreports table.
func (s *server) ingestBugReport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBugReportBytes)
	if err := r.ParseMultipartForm(bugReportMemBuffer); err != nil {
		http.Error(w, "bad multipart form: "+err.Error(), http.StatusBadRequest)
		return
	}
	defer r.MultipartForm.RemoveAll()

	installID := r.FormValue("install_id")
	if installID == "" {
		http.Error(w, "install_id required", http.StatusBadRequest)
		return
	}

	file, header, err := r.FormFile("archive")
	if err != nil {
		http.Error(w, "archive file required", http.StatusBadRequest)
		return
	}
	defer file.Close()

	receivedAt := time.Now().UnixMilli()
	short := installID
	if len(short) > 8 {
		short = short[:8]
	}
	archiveName := fmt.Sprintf("%d_%s.zip", receivedAt, sanitizeName(short))
	dstPath := filepath.Join(s.bugReportDir, archiveName)

	out, err := os.Create(dstPath)
	if err != nil {
		log.Printf("bugreport create file failed: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	size, err := io.Copy(out, file)
	closeErr := out.Close()
	if err != nil || closeErr != nil {
		os.Remove(dstPath)
		log.Printf("bugreport write failed: copy=%v close=%v", err, closeErr)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	_ = header // header.Filename is client-supplied; we generate our own name

	id, err := s.store.insertBugReport(r.Context(), BugReport{
		InstallID:        installID,
		SessionID:        r.FormValue("session_id"),
		AppVersion:       r.FormValue("app_version"),
		OS:               r.FormValue("os"),
		GPU:              r.FormValue("gpu"),
		Category:         r.FormValue("category"),
		Severity:         r.FormValue("severity"),
		Description:      r.FormValue("description"),
		ExpectedBehavior: r.FormValue("expected_behavior"),
		ArchiveName:      archiveName,
		ArchiveSize:      size,
	}, receivedAt)
	if err != nil {
		os.Remove(dstPath)
		log.Printf("insert bugreport failed: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id, "archive": archiveName})
}

// sanitizeName strips anything that isn't a safe filename character.
func sanitizeName(s string) string {
	b := make([]rune, 0, len(s))
	for _, c := range s {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			b = append(b, c)
		}
	}
	if len(b) == 0 {
		return "unknown"
	}
	return string(b)
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

func (s *server) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", s.health)
	mux.HandleFunc("/v1/events", s.withRateLimit(s.withAuth(s.ingestEvents)))
	mux.HandleFunc("/v1/crash", s.withRateLimit(s.withAuth(s.ingestCrash)))
	mux.HandleFunc("/v1/bugreport", s.withRateLimit(s.withAuth(s.ingestBugReport)))
	if s.games == nil {
		s.games = defaultGameRegistry()
	}
	mux.HandleFunc("/v1/games/{game_id}/{kind}", withIngestCORS(s.withRateLimit(s.gameIngestRoute)))
	mux.HandleFunc("/v1/manrocket/events", withIngestCORS(s.withRateLimit(s.gameIngest("manrocket", kindEvents))))
	mux.HandleFunc("/v1/manrocket/crash", withIngestCORS(s.withRateLimit(s.gameIngest("manrocket", kindCrash))))
	mux.HandleFunc("/v1/manrocket/bugreport", withIngestCORS(s.withRateLimit(s.gameIngest("manrocket", kindBugReport))))
	mux.HandleFunc("/v1/leaderboard/", s.withCORS(s.withRateLimit(s.leaderboard)))
	mux.HandleFunc("/v1/leaderboard", s.withCORS(s.withRateLimit(s.leaderboard)))
	mux.HandleFunc("/v1/manrocket/levels/", s.withCORS(s.withRateLimit(s.manrocketLevels)))
	mux.HandleFunc("/v1/manrocket/levels", s.withCORS(s.withRateLimit(s.manrocketLevels)))
	mux.HandleFunc("/v1/manrocket/notifications/", s.withCORS(s.withRateLimit(s.manrocketNotifications)))
	mux.HandleFunc("/v1/manrocket/notifications", s.withCORS(s.withRateLimit(s.manrocketNotifications)))
	mux.HandleFunc("/v1/manrocket/whiteboards/", s.withCORS(s.withRateLimit(s.manrocketWhiteboards)))
	mux.HandleFunc("/v1/manrocket/whiteboards", s.withCORS(s.withRateLimit(s.manrocketWhiteboards)))
	mux.HandleFunc("/v1/manrocket/phrases/", s.withCORS(s.manrocketPhrases)) // rate-limits itself (wavs looser)
	mux.HandleFunc("/v1/manrocket/phrases", s.withCORS(s.manrocketPhrases))
	mux.HandleFunc("/v1/manrocket/names/", s.withCORS(s.withRateLimit(s.manrocketNames)))
	mux.HandleFunc("/v1/manrocket/feedback", s.withCORS(s.withRateLimit(s.manrocketFeedback)))
	// Launch Laser 1 keyed ingest (write-only key, events + crash only).
	mux.HandleFunc("/v1/launchlaser1/events", withIngestCORS(s.withRateLimit(s.gameIngest("launchlaser1", kindEvents))))
	mux.HandleFunc("/v1/launchlaser1/crash", withIngestCORS(s.withRateLimit(s.gameIngest("launchlaser1", kindCrash))))
	return s.withLog(mux)
}

// ------------- main -------------

func main() {
	if len(os.Args) > 1 && os.Args[1] == "backfill" {
		if len(os.Args) != 3 {
			log.Fatal("usage: cynthion-telemetry backfill <game_id>  (uses DB_PATH)")
		}
		if err := runBackfill(context.Background(), envOr("DB_PATH", "/data/events.db"), os.Args[2], os.Stdout); err != nil {
			log.Fatalf("backfill: %v", err)
		}
		return
	}
	cfg := loadConfig()
	store, err := openStore(cfg.DBPath)
	if err != nil {
		log.Fatalf("init store: %v", err)
	}
	defer store.Close()

	bugReportDir := filepath.Join(filepath.Dir(cfg.DBPath), "bugreports")
	if err := os.MkdirAll(bugReportDir, 0o755); err != nil {
		log.Fatalf("create bugreport dir: %v", err)
	}
	manrocketBugDir := filepath.Join(filepath.Dir(cfg.DBPath), "manrocket_bugreports")
	if err := os.MkdirAll(manrocketBugDir, 0o755); err != nil {
		log.Fatalf("create manrocket bugreport dir: %v", err)
	}

	s := &server{
		cfg:             cfg,
		store:           store,
		limiter:         newIPLimiter(2, 20), // 2 req/sec/IP sustained, burst 20
		bugReportDir:    bugReportDir,
		manrocketBugDir: manrocketBugDir,
		gameBugRoot:     filepath.Join(filepath.Dir(cfg.DBPath), unifiedGameTables.bugDir),
	}

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           s.handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       120 * time.Second, // headroom for multipart bug-report zip uploads (up to 32 MB)
		WriteTimeout:      120 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 16,
	}

	retentionCtx, stopRetention := context.WithCancel(context.Background())
	defer stopRetention()
	store.startLaunchLaser1Retention(retentionCtx)

	go func() {
		// Log line keeps the historical process name. The product is Runed Poodle.
		log.Printf("cynthion-telemetry listening on %s", cfg.Listen)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("listen: %v", err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop
	log.Println("shutting down")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	srv.Shutdown(ctx)
}
