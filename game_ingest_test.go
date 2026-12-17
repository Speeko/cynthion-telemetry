package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testUnifiedGameKey = "unified-test-game-ingest-key"

// testUnifiedGame is a game on the unified tables, the shape a new game gets.
var testUnifiedGame = &gameSpec{
	id:     "testgame",
	key:    func(Config) string { return testUnifiedGameKey },
	kinds:  allIngestKinds,
	tables: unifiedGameTables,
}

func newGameTestServer(t *testing.T) (*server, string) {
	t.Helper()
	s, ts := newIngestTestServer(t, testManRocketKey)
	s.cfg.LaunchLaser1APIKey = testLaunchLaser1Key
	s.gameBugRoot = filepath.Join(t.TempDir(), "game_bugreports")
	s.games[testUnifiedGame.id] = testUnifiedGame
	return s, ts.URL
}

func countWhere(t *testing.T, s *server, table, gameID string) int {
	t.Helper()
	switch table {
	case "game_events", "game_crashes", "game_bugreports":
	default:
		t.Fatalf("refusing to count unknown table %q", table)
	}
	var n int
	if err := s.store.db.QueryRow("SELECT COUNT(1) FROM "+table+" WHERE game_id = ?", gameID).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

func TestGameRouteSharesLegacyStorage(t *testing.T) {
	s, url := newGameTestServer(t)
	if st, raw := postJSON(t, url+"/v1/games/manrocket/events", testManRocketKey, sampleBatch(2)); st != http.StatusOK {
		t.Fatalf("game route status=%d body=%s", st, raw)
	}
	if st, raw := postJSON(t, url+"/v1/manrocket/events", testManRocketKey, sampleBatch(3)); st != http.StatusOK {
		t.Fatalf("legacy route status=%d body=%s", st, raw)
	}
	if st, raw := postJSON(t, url+"/v1/games/launchlaser1/crash", testLaunchLaser1Key, Crash{InstallID: "ll1", ErrorSummary: "boom"}); st != http.StatusOK {
		t.Fatalf("ll1 crash status=%d body=%s", st, raw)
	}
	if got := countTable(t, s, "manrocket_events"); got != 5 {
		t.Fatalf("manrocket_events=%d want 5", got)
	}
	if got := ll1Count(t, s, "launchlaser1_crashes"); got != 1 {
		t.Fatalf("launchlaser1_crashes=%d want 1", got)
	}
	if got := countTable(t, s, "events"); got != 0 {
		t.Fatalf("cynthion events=%d want 0", got)
	}
	if got := countWhere(t, s, "game_events", "manrocket"); got != 0 {
		t.Fatalf("legacy-storage game wrote unified rows: %d", got)
	}
}

func TestGameRouteKeyOpensOnlyItsGame(t *testing.T) {
	_, url := newGameTestServer(t)
	cases := []struct {
		game, key string
		want      int
	}{
		{"manrocket", testManRocketKey, http.StatusOK},
		{"manrocket", testLaunchLaser1Key, http.StatusUnauthorized},
		{"manrocket", testCynthionKey, http.StatusUnauthorized},
		{"launchlaser1", testManRocketKey, http.StatusUnauthorized},
		{"cynthion", testManRocketKey, http.StatusUnauthorized},
		{"cynthion", testCynthionKey, http.StatusOK},
		{"testgame", testCynthionKey, http.StatusUnauthorized},
		{"testgame", testUnifiedGameKey, http.StatusOK},
		{"manrocket", testUnifiedGameKey, http.StatusUnauthorized},
		{"manrocket", "", http.StatusUnauthorized},
	}
	for _, c := range cases {
		if st, raw := postJSON(t, url+"/v1/games/"+c.game+"/events", c.key, sampleBatch(1)); st != c.want {
			t.Errorf("%s with %q: status=%d want %d body=%s", c.game, c.key, st, c.want, raw)
		}
	}
}

func TestGameRouteUnknownGameOrKind404(t *testing.T) {
	_, url := newGameTestServer(t)
	for _, path := range []string{
		"/v1/games/nosuchgame/events",
		"/v1/games/ManRocket/events",
		"/v1/games/manrocket/leaderboard",
		"/v1/games/launchlaser1/bugreport",
		"/v1/games/manrocket/events/extra",
	} {
		if st, raw := postJSON(t, url+path, testManRocketKey, sampleBatch(1)); st != http.StatusNotFound {
			t.Errorf("%s: status=%d want 404 body=%s", path, st, raw)
		}
	}
	req, _ := http.NewRequest(http.MethodGet, url+"/v1/games/manrocket/events", nil)
	req.Header.Set("X-API-Key", testManRocketKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET status=%d want 405", resp.StatusCode)
	}
}

func TestGameRouteHardensCynthionButLegacyRouteStaysLax(t *testing.T) {
	s, url := newGameTestServer(t)
	bad := batchOf("Session Start")
	if st, raw := postJSON(t, url+"/v1/games/cynthion/events", testCynthionKey, bad); st != http.StatusBadRequest {
		t.Fatalf("game route accepted bad event_type: status=%d body=%s", st, raw)
	}
	if st, raw := postJSON(t, url+"/v1/events", testCynthionKey, bad); st != http.StatusOK {
		t.Fatalf("legacy Cynthion route changed behaviour: status=%d body=%s", st, raw)
	}
	if st, raw := postJSON(t, url+"/v1/games/cynthion/events", testCynthionKey, sampleBatch(2)); st != http.StatusOK {
		t.Fatalf("good batch status=%d body=%s", st, raw)
	}
	if got := countTable(t, s, "events"); got != 3 {
		t.Fatalf("events=%d want 3", got)
	}
}

func TestGameRouteDailyCapsAreScopedByGame(t *testing.T) {
	s, url := newGameTestServer(t)
	b := sampleBatch(1)
	if !s.daily().take(time.Now(), "manrocket", "events", b.InstallID, "other-ip", ingestDailyCaps["events"].install) {
		t.Fatal("prefill refused")
	}
	if st, raw := postJSON(t, url+"/v1/games/manrocket/events", testManRocketKey, b); st != http.StatusTooManyRequests {
		t.Fatalf("game route status=%d want 429 body=%s", st, raw)
	}
	if st, raw := postJSON(t, url+"/v1/manrocket/events", testManRocketKey, b); st != http.StatusTooManyRequests {
		t.Fatalf("legacy route shares the cap: status=%d want 429 body=%s", st, raw)
	}
	if st, raw := postJSON(t, url+"/v1/games/launchlaser1/events", testLaunchLaser1Key, b); st != http.StatusOK {
		t.Fatalf("other game status=%d want 200 body=%s", st, raw)
	}
}

func TestUnifiedGameStoresByGameID(t *testing.T) {
	s, url := newGameTestServer(t)
	if st, raw := postJSON(t, url+"/v1/games/testgame/events", testUnifiedGameKey, sampleBatch(3)); st != http.StatusOK {
		t.Fatalf("events status=%d body=%s", st, raw)
	}
	if st, raw := postJSON(t, url+"/v1/games/testgame/crash", testUnifiedGameKey, Crash{InstallID: "tg", ErrorSummary: "boom"}); st != http.StatusOK {
		t.Fatalf("crash status=%d body=%s", st, raw)
	}
	st, raw := postMultipart(t, url+"/v1/games/testgame/bugreport", testUnifiedGameKey,
		map[string]string{"install_id": "tg-install-123", "category": "ui"}, "zipbytes")
	if st != http.StatusOK {
		t.Fatalf("bugreport status=%d body=%s", st, raw)
	}
	var resp struct {
		Archive string `json:"archive"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil || resp.Archive == "" {
		t.Fatalf("resp=%s err=%v", raw, err)
	}
	if countWhere(t, s, "game_events", "testgame") != 3 || countWhere(t, s, "game_crashes", "testgame") != 1 || countWhere(t, s, "game_bugreports", "testgame") != 1 {
		t.Fatal("unified rows missing")
	}
	for _, legacy := range []string{"events", "crashes", "bugreports", "manrocket_events", "manrocket_crashes", "manrocket_bugreports"} {
		if n := countTable(t, s, legacy); n != 0 {
			t.Fatalf("%s=%d want 0", legacy, n)
		}
	}
	var path string
	if err := s.store.db.QueryRow(`SELECT archive_path FROM game_bugreports WHERE game_id = 'testgame'`).Scan(&path); err != nil {
		t.Fatal(err)
	}
	if path != "game_bugreports/testgame/"+resp.Archive {
		t.Fatalf("archive_path=%q", path)
	}
	saved, err := os.ReadFile(filepath.Join(s.gameBugRoot, "testgame", resp.Archive))
	if err != nil || string(saved) != "zipbytes" {
		t.Fatalf("saved=%q err=%v", saved, err)
	}
}

func TestGameRouteCORSPreflight(t *testing.T) {
	_, url := newGameTestServer(t)
	resp := preflight(t, url+"/v1/games/testgame/events", "https://html-classic.itch.zone")
	if resp.StatusCode != http.StatusNoContent || resp.Header.Get("Access-Control-Allow-Origin") != "https://html-classic.itch.zone" {
		t.Fatalf("status=%d acao=%q", resp.StatusCode, resp.Header.Get("Access-Control-Allow-Origin"))
	}
}

func TestBackfillLegacyIngestIsIdempotent(t *testing.T) {
	s, url := newGameTestServer(t)
	ctx := context.Background()
	if _, err := s.store.insertGameEvents(ctx, gameManRocket, sampleBatch(3), 1000); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.insertGameCrash(ctx, gameManRocket, Crash{InstallID: "mr", ErrorSummary: "boom"}, 1000); err != nil {
		t.Fatal(err)
	}
	if st, raw := postMultipart(t, url+"/v1/manrocket/bugreport", testManRocketKey, map[string]string{"install_id": "mr-install"}, "z"); st != http.StatusOK {
		t.Fatalf("bugreport status=%d body=%s", st, raw)
	}
	n, err := s.store.backfillLegacyIngest(ctx, gameManRocket)
	if err != nil {
		t.Fatal(err)
	}
	if n["game_events"] != 3 || n["game_crashes"] != 1 || n["game_bugreports"] != 1 {
		t.Fatalf("first backfill=%v", n)
	}
	if _, err := s.store.insertGameEvents(ctx, gameManRocket, sampleBatch(1), 2000); err != nil {
		t.Fatal(err)
	}
	n, err = s.store.backfillLegacyIngest(ctx, gameManRocket)
	if err != nil {
		t.Fatal(err)
	}
	if n["game_events"] != 1 || n["game_crashes"] != 0 || n["game_bugreports"] != 0 {
		t.Fatalf("rerun should copy only the new row: %v", n)
	}
	if countWhere(t, s, "game_events", "manrocket") != 4 {
		t.Fatal("unified manrocket events != 4")
	}
	var mismatched int
	if err := s.store.db.QueryRow(`SELECT COUNT(1) FROM game_events g JOIN manrocket_events m ON m.id = g.legacy_id WHERE g.game_id = 'manrocket' AND (g.event_type != m.event_type OR g.payload != m.payload OR g.received_at != m.received_at)`).Scan(&mismatched); err != nil || mismatched != 0 {
		t.Fatalf("mismatched=%d err=%v", mismatched, err)
	}
	var path, name string
	if err := s.store.db.QueryRow(`SELECT archive_path, archive_name FROM game_bugreports WHERE game_id = 'manrocket'`).Scan(&path, &name); err != nil {
		t.Fatal(err)
	}
	if path != "manrocket_bugreports/"+name {
		t.Fatalf("archive_path=%q", path)
	}
	if _, err := s.store.backfillLegacyIngest(ctx, testUnifiedGame); err == nil {
		t.Fatal("backfill of a unified game should fail")
	}
}

func TestBackfillLaunchLaser1HasNoBugReports(t *testing.T) {
	s, _ := newGameTestServer(t)
	ctx := context.Background()
	if _, err := s.store.insertGameEvents(ctx, gameLaunchLaser1, sampleBatch(2), 1000); err != nil {
		t.Fatal(err)
	}
	n, err := s.store.backfillLegacyIngest(ctx, gameLaunchLaser1)
	if err != nil {
		t.Fatal(err)
	}
	if n["game_events"] != 2 || len(n) != 2 {
		t.Fatalf("backfill=%v", n)
	}
}

func TestRetentionPurgesUnifiedLaunchLaser1RowsOnly(t *testing.T) {
	s, _ := newGameTestServer(t)
	ctx := context.Background()
	now := time.Date(2026, 10, 23, 4, 0, 0, 0, time.UTC)
	old := launchLaser1RetentionCutoff(now) - 1
	ll1Unified := &gameSpec{id: "launchlaser1", kinds: allIngestKinds, tables: unifiedGameTables}
	for _, g := range []*gameSpec{ll1Unified, testUnifiedGame} {
		if _, err := s.store.insertGameEvents(ctx, g, sampleBatch(2), old); err != nil {
			t.Fatal(err)
		}
		if _, err := s.store.insertGameCrash(ctx, g, Crash{InstallID: "i"}, old); err != nil {
			t.Fatal(err)
		}
	}
	n, err := s.store.purgeLaunchLaser1Old(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	if n["game_events"] != 2 || n["game_crashes"] != 1 {
		t.Fatalf("deleted=%v", n)
	}
	if countWhere(t, s, "game_events", "testgame") != 2 || countWhere(t, s, "game_crashes", "testgame") != 1 {
		t.Fatal("purge touched another game's rows")
	}
}

func TestRunBackfillCommand(t *testing.T) {
	db := filepath.Join(t.TempDir(), "events.db")
	var out bytes.Buffer
	if err := runBackfill(context.Background(), db, "nosuchgame", &out); err == nil {
		t.Fatal("unknown game should fail")
	}
	if err := runBackfill(context.Background(), db, "manrocket", &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "backfill manrocket: game_events +0 rows") {
		t.Fatalf("output=%q", out.String())
	}
}
