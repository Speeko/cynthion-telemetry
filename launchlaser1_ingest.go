// Launch Laser 1 ingest under Runed Poodle telemetry.
//
// Game-scoped at POST /v1/launchlaser1/events and /v1/launchlaser1/crash
// only (no bugreport, no read or admin routes). The slug is launchlaser1
// because Launch Laser 2 owns "launchlaser" on the leaderboard. Request
// shapes, validation and rate limiting match ManRocket ingest. Storage is
// launchlaser1_events and launchlaser1_crashes only.
//
// The routes are served by the game-keyed ingest in game_ingest.go
// (game_id "launchlaser1"), also reachable at /v1/games/launchlaser1/*.
// This file keeps the legacy table schema.
//
// Auth: X-API-Key against LAUNCHLASER1_INGEST_API_KEY. Missing, short
// (<24) or mismatched keys return 401. The key ships in the public client,
// so it can only insert rows through these two routes. Other games' keys
// are not accepted here, and this key opens nothing else. If the env var
// is unset the process still starts; only these routes refuse traffic.
// Served on api.cynthiongame.com and api.runedpoodle.com (same Caddy block).
package main

const launchlaser1IngestSchema = `
CREATE TABLE IF NOT EXISTS launchlaser1_events (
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
CREATE INDEX IF NOT EXISTS idx_ll1_events_install ON launchlaser1_events(install_id);
CREATE INDEX IF NOT EXISTS idx_ll1_events_received ON launchlaser1_events(received_at);
CREATE INDEX IF NOT EXISTS idx_ll1_events_type ON launchlaser1_events(event_type);

CREATE TABLE IF NOT EXISTS launchlaser1_crashes (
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
CREATE INDEX IF NOT EXISTS idx_ll1_crashes_install ON launchlaser1_crashes(install_id);
CREATE INDEX IF NOT EXISTS idx_ll1_crashes_received ON launchlaser1_crashes(received_at);
`

func (s *Store) ensureLaunchLaser1IngestSchema() error {
	_, err := s.db.Exec(launchlaser1IngestSchema)
	return err
}
