package main

// Game-keyed ingest. Every game can post to
//
//	POST /v1/games/{game_id}/events     JSON, same shape as /v1/events
//	POST /v1/games/{game_id}/crash      JSON, same shape as /v1/crash
//	POST /v1/games/{game_id}/bugreport  multipart, same fields as /v1/bugreport
//
// gameRegistry is the closed list of games: each entry names its ingest key,
// the kinds it accepts, and the tables its rows land in. A key only opens its
// own game. Unknown games and kinds a game does not accept return 404.
//
// Games that predate this route keep their per-game tables (legacy storage),
// so /v1/manrocket/*, /v1/launchlaser1/* and /v1/games/{same game}/* write the
// same rows. New games, and old games after backfillLegacyIngest and a
// registry flip, use game_events / game_crashes / game_bugreports.
//
// Every route here applies the hardened ingest rules (ingest_hardening.go),
// including for Cynthion. The unprefixed Cynthion routes keep their original,
// unvalidated behaviour until the Cynthion client moves over.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

type ingestKind string

const (
	kindEvents    ingestKind = "events"
	kindCrash     ingestKind = "crash"
	kindBugReport ingestKind = "bugreport"
)

// gameTables names where one game's rows go. Unified tables carry game_id;
// legacy tables are per game and have no game_id column.
type gameTables struct {
	unified    bool
	events     string
	crashes    string
	bugreports string
	// bugDir is the archive directory name under the data dir. It is recorded
	// in game_bugreports.archive_path when legacy rows are backfilled.
	bugDir string
}

var unifiedGameTables = gameTables{
	unified:    true,
	events:     "game_events",
	crashes:    "game_crashes",
	bugreports: "game_bugreports",
	bugDir:     "game_bugreports",
}

type gameSpec struct {
	id     string
	key    func(Config) string // comma-separated key list, see parseIngestKeys
	kinds  map[ingestKind]bool
	tables gameTables
}

var allIngestKinds = map[ingestKind]bool{kindEvents: true, kindCrash: true, kindBugReport: true}

var (
	gameCynthion = &gameSpec{
		id:    "cynthion",
		key:   func(c Config) string { return c.APIKey },
		kinds: allIngestKinds,
		tables: gameTables{
			events: "events", crashes: "crashes", bugreports: "bugreports", bugDir: "bugreports",
		},
	}
	gameManRocket = &gameSpec{
		id:    "manrocket",
		key:   func(c Config) string { return c.ManRocketAPIKey },
		kinds: allIngestKinds,
		tables: gameTables{
			events: "manrocket_events", crashes: "manrocket_crashes", bugreports: "manrocket_bugreports", bugDir: "manrocket_bugreports",
		},
	}
	// launchlaser1, not launchlaser: Launch Laser 2 owns "launchlaser" on the leaderboard.
	gameLaunchLaser1 = &gameSpec{
		id:    "launchlaser1",
		key:   func(c Config) string { return c.LaunchLaser1APIKey },
		kinds: map[ingestKind]bool{kindEvents: true, kindCrash: true},
		tables: gameTables{
			events: "launchlaser1_events", crashes: "launchlaser1_crashes",
		},
	}
)

func defaultGameRegistry() map[string]*gameSpec {
	reg := map[string]*gameSpec{}
	for _, g := range []*gameSpec{gameCynthion, gameManRocket, gameLaunchLaser1} {
		reg[g.id] = g
	}
	return reg
}

var gameIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

const gameIngestSchema = `
CREATE TABLE IF NOT EXISTS game_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    game_id TEXT NOT NULL,
    legacy_id INTEGER,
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
CREATE UNIQUE INDEX IF NOT EXISTS idx_game_events_legacy ON game_events(game_id, legacy_id);
CREATE INDEX IF NOT EXISTS idx_game_events_received ON game_events(game_id, received_at);
CREATE INDEX IF NOT EXISTS idx_game_events_type ON game_events(game_id, event_type, received_at);
CREATE INDEX IF NOT EXISTS idx_game_events_install ON game_events(game_id, install_id);
CREATE INDEX IF NOT EXISTS idx_game_events_steam ON game_events(game_id, steam_id);

CREATE TABLE IF NOT EXISTS game_crashes (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    game_id TEXT NOT NULL,
    legacy_id INTEGER,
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
CREATE UNIQUE INDEX IF NOT EXISTS idx_game_crashes_legacy ON game_crashes(game_id, legacy_id);
CREATE INDEX IF NOT EXISTS idx_game_crashes_received ON game_crashes(game_id, received_at);
CREATE INDEX IF NOT EXISTS idx_game_crashes_install ON game_crashes(game_id, install_id);

CREATE TABLE IF NOT EXISTS game_bugreports (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    game_id TEXT NOT NULL,
    legacy_id INTEGER,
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
    archive_path TEXT,
    archive_size INTEGER
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_game_bugreports_legacy ON game_bugreports(game_id, legacy_id);
CREATE INDEX IF NOT EXISTS idx_game_bugreports_received ON game_bugreports(game_id, received_at);
CREATE INDEX IF NOT EXISTS idx_game_bugreports_install ON game_bugreports(game_id, install_id);
`

func (s *Store) ensureGameIngestSchema() error {
	_, err := s.db.Exec(gameIngestSchema)
	return err
}

const (
	eventColumns     = "received_at, client_ts, install_id, session_id, app_version, os, gpu, steam_id, persona_name, country, language, event_type, payload"
	crashColumns     = "received_at, install_id, session_id, app_version, os, gpu, error_summary, boot_log, player_log, payload"
	bugReportColumns = "received_at, install_id, session_id, app_version, os, gpu, category, severity, description, expected_behavior, archive_name, archive_size"
)

// insertSQL builds an INSERT for one of the registry's table names (never
// client input). Unified tables get game_id as the first column.
func insertSQL(table string, unified bool, columns string, extra ...string) string {
	cols := columns
	if unified {
		cols = "game_id, " + cols
	}
	for _, c := range extra {
		cols += ", " + c
	}
	n := strings.Count(cols, ",") + 1
	return "INSERT INTO " + table + " (" + cols + ") VALUES (" + strings.TrimSuffix(strings.Repeat("?, ", n), ", ") + ")"
}

func (s *Store) insertGameEvents(ctx context.Context, g *gameSpec, b EventsBatch, receivedAt int64) (int, error) {
	if len(b.Events) == 0 {
		return 0, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, insertSQL(g.tables.events, g.tables.unified, eventColumns))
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
		args := []any{receivedAt, e.ClientTS, b.InstallID, b.SessionID, b.AppVersion, b.OS, b.GPU,
			b.SteamID, b.PersonaName, b.Country, b.Language, e.EventType, payload}
		if g.tables.unified {
			args = append([]any{g.id}, args...)
		}
		if _, err := stmt.ExecContext(ctx, args...); err != nil {
			return n, err
		}
		n++
	}
	return n, tx.Commit()
}

func (s *Store) insertGameCrash(ctx context.Context, g *gameSpec, c Crash, receivedAt int64) (int64, error) {
	payload := string(c.Payload)
	if payload == "" {
		payload = "{}"
	}
	args := []any{receivedAt, c.InstallID, c.SessionID, c.AppVersion, c.OS, c.GPU,
		c.ErrorSummary, c.BootLog, c.PlayerLog, payload}
	if g.tables.unified {
		args = append([]any{g.id}, args...)
	}
	res, err := s.db.ExecContext(ctx, insertSQL(g.tables.crashes, g.tables.unified, crashColumns), args...)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) insertGameBugReport(ctx context.Context, g *gameSpec, b BugReport, receivedAt int64) (int64, error) {
	args := []any{receivedAt, b.InstallID, b.SessionID, b.AppVersion, b.OS, b.GPU,
		b.Category, b.Severity, b.Description, b.ExpectedBehavior, b.ArchiveName, b.ArchiveSize}
	q := insertSQL(g.tables.bugreports, false, bugReportColumns)
	if g.tables.unified {
		args = append([]any{g.id}, args...)
		args = append(args, gameArchivePath(g.tables.bugDir, g.id, b.ArchiveName))
		q = insertSQL(g.tables.bugreports, true, bugReportColumns, "archive_path")
	}
	res, err := s.db.ExecContext(ctx, q, args...)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// bugReportDirFor is where a game's archives are written. Unified games get
// one subdirectory each under gameBugRoot.
func (s *server) bugReportDirFor(g *gameSpec) string {
	switch {
	case g.tables.unified:
		return filepath.Join(s.gameBugRoot, g.id)
	case g == gameCynthion:
		return s.bugReportDir
	case g == gameManRocket:
		return s.manrocketBugDir
	}
	return ""
}

// gameIngestRoute serves /v1/games/{game_id}/{kind}.
func (s *server) gameIngestRoute(w http.ResponseWriter, r *http.Request) {
	s.serveGameIngest(w, r, r.PathValue("game_id"), ingestKind(r.PathValue("kind")))
}

// gameIngest serves a fixed game and kind; the legacy game-scoped routes use it.
func (s *server) gameIngest(gameID string, kind ingestKind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { s.serveGameIngest(w, r, gameID, kind) }
}

func (s *server) serveGameIngest(w http.ResponseWriter, r *http.Request, gameID string, kind ingestKind) {
	g := s.games[gameID]
	if !gameIDRe.MatchString(gameID) || g == nil || !g.kinds[kind] {
		http.NotFound(w, r)
		return
	}
	// Auth before the method check matches the old per-game wrappers.
	if !ingestKeyMatches(g.key(s.cfg), r.Header.Get("X-API-Key")) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	switch kind {
	case kindEvents:
		s.ingestGameEvents(w, r, g)
	case kindCrash:
		s.ingestGameCrash(w, r, g)
	case kindBugReport:
		s.ingestGameBugReport(w, r, g)
	}
}

func (s *server) ingestGameEvents(w http.ResponseWriter, r *http.Request, g *gameSpec) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	var b EventsBatch
	if !decodeJSON(w, r, &b) {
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
	if err := validateEvents(b.Events); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !s.allowDaily(w, r, g.id, "events", b.InstallID, len(b.Events)) {
		return
	}
	n, err := s.store.insertGameEvents(r.Context(), g, b, time.Now().UnixMilli())
	if err != nil {
		log.Printf("insert %s events failed: %v", g.id, err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "received": n})
}

func (s *server) ingestGameCrash(w http.ResponseWriter, r *http.Request, g *gameSpec) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	var c Crash
	if !decodeJSON(w, r, &c) {
		return
	}
	if c.InstallID == "" {
		http.Error(w, "install_id required", http.StatusBadRequest)
		return
	}
	if !s.allowDaily(w, r, g.id, "crashes", c.InstallID, 1) {
		return
	}
	id, err := s.store.insertGameCrash(r.Context(), g, c, time.Now().UnixMilli())
	if err != nil {
		log.Printf("insert %s crash failed: %v", g.id, err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id})
}

// ingestGameBugReport takes multipart metadata plus an "archive" zip. The zip
// goes to bugReportDirFor(g) under a server-generated name.
func (s *server) ingestGameBugReport(w http.ResponseWriter, r *http.Request, g *gameSpec) {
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
	if !s.allowDaily(w, r, g.id, "bugreports", installID, 1) {
		return
	}
	file, _, err := r.FormFile("archive")
	if err != nil {
		http.Error(w, "archive file required", http.StatusBadRequest)
		return
	}
	defer file.Close()

	dir := s.bugReportDirFor(g)
	if dir == "" {
		log.Printf("%s bugreport: no archive directory configured", g.id)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		log.Printf("%s bugreport mkdir failed: %v", g.id, err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	receivedAt := time.Now().UnixMilli()
	short := installID
	if len(short) > 8 {
		short = short[:8]
	}
	archiveName := fmt.Sprintf("%d_%s.zip", receivedAt, sanitizeName(short))
	dstPath := filepath.Join(dir, archiveName)

	out, err := os.Create(dstPath)
	if err != nil {
		log.Printf("%s bugreport create file failed: %v", g.id, err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	size, err := io.Copy(out, file)
	closeErr := out.Close()
	if err != nil || closeErr != nil {
		os.Remove(dstPath)
		log.Printf("%s bugreport write failed: copy=%v close=%v", g.id, err, closeErr)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	id, err := s.store.insertGameBugReport(r.Context(), g, BugReport{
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
		log.Printf("insert %s bugreport failed: %v", g.id, err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id, "archive": archiveName})
}

// decodeJSON writes a 400 and returns false when the body is not valid JSON.
func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		http.Error(w, "bad json: "+err.Error(), http.StatusBadRequest)
		return false
	}
	return true
}

// gameArchivePath is a bug-report zip's path relative to the data directory.
func gameArchivePath(parts ...string) string {
	return filepath.ToSlash(filepath.Join(parts...))
}
