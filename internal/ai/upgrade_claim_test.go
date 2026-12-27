package ai

import (
	"database/sql"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/pressly/goose/v3"
	"github.com/ryakel/skulid/internal/db"
	"github.com/ryakel/skulid/internal/db/dbtest"
)

func TestClaimProtocolUpgrade(t *testing.T) {
	for _, kind := range []string{"idle", "thinking", "terminal", "claimed", "jsonNull", "malformed"} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			pool := dbtest.New(t)
			pool.Close()
			dsn := dbtest.ReplaceDBName(dbtest.BaseDSN(t), dbtest.DBName(t))
			sqlDB, err := sql.Open("pgx", dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer sqlDB.Close()
			sqlDB.SetMaxOpenConns(1)
			down := func() error { return goose.DownToContext(ctx, sqlDB, ".", 16) }
			up := func() error { return goose.UpContext(ctx, sqlDB, ".") }
			if err := down(); err != nil {
				t.Fatal(err)
			}
			exec := func(query string) {
				t.Helper()
				if _, err := sqlDB.ExecContext(ctx, query); err != nil {
					t.Fatal(err)
				}
			}
			state := "idle"
			if kind == "thinking" {
				state = "thinking"
			}
			if _, err := sqlDB.ExecContext(ctx, "INSERT INTO ai_conversation(state) VALUES ($1),('idle')", state); err != nil {
				t.Fatal(err)
			}
			exec(`INSERT INTO ai_message(conversation_id,role,content_jsonb) VALUES
                (1,'assistant','[{"type":"tool_use","id":"old"}]'),
                (2,'assistant','[{"type":"tool_use","id":"new"}]');
                INSERT INTO ai_pending_action(conversation_id,message_id,tool_use_id,tool_name,tool_input_jsonb,status,result_jsonb,resolved_at)
                VALUES (1,1,'done','create_event','{}','applied','{"content":"saved","is_error":false}',NOW()),
                       (1,1,'no','create_event','{}','rejected','{"content":"no","is_error":true}',NOW());
                INSERT INTO audit_log(kind,target_event_id,action,message) VALUES ('ai','fixture','create','saved')`)
			const oldInsert = `INSERT INTO ai_pending_action(conversation_id,message_id,tool_use_id,tool_name,tool_input_jsonb,status)
                VALUES (1,1,'old','create_event','{"summary":"one"}','pending')`
			if kind != "terminal" {
				exec(oldInsert)
				if kind == "jsonNull" {
					exec(`UPDATE ai_pending_action SET status='applied',resolved_at=NOW(),result_jsonb='null' WHERE id=3`)
				}
				if kind == "malformed" {
					exec(`UPDATE ai_pending_action SET status='applied',resolved_at=NOW(),result_jsonb='{"content":"partial"}' WHERE id=3`)
				}
				if kind == "claimed" {
					exec("UPDATE ai_pending_action SET status='applied',resolved_at=NOW() WHERE id=3")
				}
			}
			snapshot := func() string {
				t.Helper()
				var s string
				err := sqlDB.QueryRowContext(ctx, `SELECT jsonb_build_array(
                    (SELECT jsonb_agg(to_jsonb(a)||jsonb_build_object('status',CASE WHEN status='legacy_pending' THEN 'pending' ELSE status END) ORDER BY id)
                        FROM ai_pending_action a WHERE conversation_id=1),
                    (SELECT jsonb_agg(to_jsonb(m) ORDER BY id) FROM ai_message m),
                    (SELECT jsonb_agg(to_jsonb(e)) FROM audit_log e),
                    (SELECT jsonb_agg(to_jsonb(c)-'upgrade_hold' ORDER BY id) FROM ai_conversation c)
                    )::text`).Scan(&s)
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			before := snapshot()
			// Even idle sessions can belong to workers outside a transaction.
			other, err := db.Connect(ctx, dsn)
			if err != nil {
				t.Fatal(err)
			}
			err = up()
			other.Close()
			if err == nil || !strings.Contains(err.Error(), "stop and drain") {
				t.Fatalf("overlap: %v", err)
			}
			if err := up(); err != nil {
				t.Fatal(err)
			}
			if snapshot() != before {
				t.Fatal("migration lost evidence")
			}
			if _, err := sqlDB.ExecContext(ctx, oldInsert); err == nil {
				t.Fatal("legacy stage succeeded")
			}
			if kind == "terminal" {
				connected, err := db.Connect(ctx, dsn)
				if err != nil {
					t.Fatal(err)
				}
				err = down()
				connected.Close()
				if err == nil || !strings.Contains(err.Error(), "stop and drain") {
					t.Fatalf("downgrade overlap: %v", err)
				}
				if err := down(); err != nil {
					t.Fatal(err)
				}
				if snapshot() != before {
					t.Fatal("downgrade changed terminal records")
				}
				if err := up(); err != nil {
					t.Fatal(err)
				}
				if snapshot() != before {
					t.Fatal("re-upgrade lost data")
				}
				return
			}
			if err := down(); err == nil || !strings.Contains(err.Error(), "cannot downgrade") {
				t.Fatalf("unsafe downgrade: %v", err)
			}
			active, err := db.Connect(ctx, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer active.Close()
			a, model := freshAgent(active)
			if err := a.SendUserMessage(ctx, 1, "continue"); err == nil {
				t.Fatal("legacy conversation released")
			}
			if rows, err := a.pending.ListPendingByConversation(ctx, 1); err != nil || len(rows) != 0 {
				t.Fatal("legacy card exposed")
			}
			legacy, err := a.pending.Get(ctx, 3)
			if err != nil || legacy == nil || legacy.Status == "pending" {
				t.Fatal("old Get would dispatch")
			}
			for _, apply := range []bool{true, false} {
				if err := a.ResolvePendingAction(ctx, 3, apply); err == nil || !strings.Contains(err.Error(), "reconcile") {
					t.Fatalf("held action: %v", err)
				}
			}
			if ok, err := a.pending.Claim(ctx, 3, db.PendingStatusApplied); ok || err != nil {
				t.Fatalf("reclaimed: %v", err)
			}
			if ok, err := a.pending.Finalize(ctx, legacy, db.PendingStatusApplied, json.RawMessage(`{"content":"new","is_error":false}`), combinedResults); ok || err == nil {
				t.Fatal("legacy result replaced")
			}
			if err := a.pending.StageTurn(ctx, 2, 2, []db.AIPendingAction{{ToolUseID: "new", ToolName: "synthetic", Status: db.PendingStatusPending}}); err != nil {
				t.Fatal(err)
			}
			rows, err := a.pending.ListPendingByConversation(ctx, 2)
			if err != nil || len(rows) != 1 || rows[0].Status == "pending" {
				t.Fatal("unsafe new card")
			}
			for _, id := range []int64{1, 2, 3, rows[0].ID} {
				// Pre-upgrade Resolve used this unconditional update after dispatch.
				if _, err := sqlDB.ExecContext(ctx, `UPDATE ai_pending_action SET status=$2,result_jsonb=$3,resolved_at=NOW() WHERE id=$1`, id, "applied", `{"content":"late","is_error":false}`); err == nil {
					t.Fatal("stale writer overwrote result")
				}
			}
			if ok, err := a.pending.Claim(ctx, rows[0].ID, db.PendingStatusApplied); !ok || err != nil {
				t.Fatalf("new claim: %v", err)
			}
			after, err := a.pending.Get(ctx, 3)
			if err != nil || !reflect.DeepEqual(legacy, after) || model.count.Load() != 0 {
				t.Fatal("replayed old work")
			}
			var same bool
			if err := sqlDB.QueryRowContext(ctx, `SELECT state=$1 AND upgrade_hold FROM ai_conversation WHERE id=1`, state).Scan(&same); err != nil || !same {
				t.Fatal("hold lost")
			}
		})
	}
}
