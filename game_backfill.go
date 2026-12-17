package main

// Moving a legacy-storage game onto the unified game_* tables:
//
//  1. Back up events.db, then run "cynthion-telemetry backfill <game_id>".
//     It copies every legacy row into game_* with game_id and legacy_id set.
//     (game_id, legacy_id) is unique, so a rerun only copies new rows.
//  2. Switch the game's registry entry to unifiedGameTables and deploy.
//  3. Run the backfill once more to pick up rows written between 1 and 2.
//
// Legacy tables are left in place, read-only from then on. Old bug-report zips
// stay in their legacy directory; archive_path records where each one is.

import (
	"context"
	"fmt"
	"io"
	"sort"
)

// backfillLegacyIngest returns rows copied per unified table.
func (s *Store) backfillLegacyIngest(ctx context.Context, g *gameSpec) (map[string]int64, error) {
	if g.tables.unified {
		return nil, fmt.Errorf("%s already uses unified storage", g.id)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	type copyStep struct{ dst, src, cols, extraDst, extraSrc string }
	steps := []copyStep{
		{dst: "game_events", src: g.tables.events, cols: eventColumns},
		{dst: "game_crashes", src: g.tables.crashes, cols: crashColumns},
	}
	if g.tables.bugreports != "" {
		steps = append(steps, copyStep{
			dst: "game_bugreports", src: g.tables.bugreports, cols: bugReportColumns,
			extraDst: ", archive_path", extraSrc: ", ? || '/' || archive_name",
		})
	}
	out := map[string]int64{}
	for _, st := range steps {
		if st.src == "" {
			continue
		}
		q := "INSERT OR IGNORE INTO " + st.dst + " (game_id, legacy_id, " + st.cols + st.extraDst + ") " +
			"SELECT ?, id, " + st.cols + st.extraSrc + " FROM " + st.src + " ORDER BY id"
		args := []any{g.id}
		if st.extraSrc != "" {
			args = append(args, g.tables.bugDir)
		}
		res, err := tx.ExecContext(ctx, q, args...)
		if err != nil {
			return nil, fmt.Errorf("backfill %s from %s: %w", st.dst, st.src, err)
		}
		n, _ := res.RowsAffected()
		out[st.dst] = n
	}
	return out, tx.Commit()
}

// runBackfill is the "backfill <game_id>" subcommand.
func runBackfill(ctx context.Context, dbPath, gameID string, w io.Writer) error {
	g := defaultGameRegistry()[gameID]
	if g == nil {
		return fmt.Errorf("unknown game_id %q", gameID)
	}
	store, err := openStore(dbPath)
	if err != nil {
		return err
	}
	defer store.Close()
	n, err := store.backfillLegacyIngest(ctx, g)
	if err != nil {
		return err
	}
	tables := make([]string, 0, len(n))
	for t := range n {
		tables = append(tables, t)
	}
	sort.Strings(tables)
	for _, t := range tables {
		fmt.Fprintf(w, "backfill %s: %s +%d rows\n", gameID, t, n[t])
	}
	return nil
}
