// ManRocket ingest under Runed Poodle telemetry.
//
// Runed Poodle hosts multiple games on this process. ManRocket is
// game-scoped at POST /v1/manrocket/events, /v1/manrocket/crash, and
// /v1/manrocket/bugreport. Cynthion keeps POST /v1/events, /v1/crash, and
// /v1/bugreport (unchanged in this change; a later migration may rename them).
// The public host stays api.cynthiongame.com.
//
// The routes are served by the game-keyed ingest in game_ingest.go
// (game_id "manrocket"), which is also reachable at /v1/games/manrocket/*.
// This file keeps the legacy table schema.
//
// Request shapes match Cynthion ingest. Storage is ManRocket-only:
// manrocket_events, manrocket_crashes, manrocket_bugreports, and
// data/manrocket_bugreports/. These handlers do not write the Cynthion
// events, crashes, or bugreports tables, or data/bugreports/.
//
// Auth: X-API-Key against MANROCKET_INGEST_API_KEY. Missing, short (<24),
// or mismatched keys return 401. INGEST_API_KEY is not accepted here.
// If the env var is unset the process still starts; only these three
// routes refuse traffic, so Cynthion ingest keeps working.
package main

const manrocketIngestSchema = `
CREATE TABLE IF NOT EXISTS manrocket_events (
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
CREATE INDEX IF NOT EXISTS idx_mr_events_install ON manrocket_events(install_id);
CREATE INDEX IF NOT EXISTS idx_mr_events_received ON manrocket_events(received_at);
CREATE INDEX IF NOT EXISTS idx_mr_events_type ON manrocket_events(event_type);
CREATE INDEX IF NOT EXISTS idx_mr_events_steam ON manrocket_events(steam_id);

CREATE TABLE IF NOT EXISTS manrocket_crashes (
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
CREATE INDEX IF NOT EXISTS idx_mr_crashes_install ON manrocket_crashes(install_id);
CREATE INDEX IF NOT EXISTS idx_mr_crashes_received ON manrocket_crashes(received_at);

CREATE TABLE IF NOT EXISTS manrocket_bugreports (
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
CREATE INDEX IF NOT EXISTS idx_mr_bugreports_install ON manrocket_bugreports(install_id);
CREATE INDEX IF NOT EXISTS idx_mr_bugreports_received ON manrocket_bugreports(received_at);
`

func (s *Store) ensureManRocketIngestSchema() error {
	_, err := s.db.Exec(manrocketIngestSchema)
	return err
}
