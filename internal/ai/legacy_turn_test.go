package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/ryakel/skulid/internal/calendar"
	"github.com/ryakel/skulid/internal/calendar/calfake"
	"github.com/ryakel/skulid/internal/db"
	"github.com/ryakel/skulid/internal/db/dbtest"
)

// Legacy writers persisted each sibling separately. A crash could leave an
// apparently complete set of rows with one or more tool calls missing.
func TestLegacyTurnCoverage(t *testing.T) {
	const read = `{"type":"tool_use","id":"read","name":"list_events","input":{}}`
	for _, tc := range []struct {
		name, prefix string
		prior        []string
		complete     bool
	}{
		{"mixedReadFirst", read, []string{"read"}, true},
		{"missingRead", read, nil, false},
		{"missingWrite", `{"type":"tool_use","id":"second","name":"create_event"}`, nil, false},
		{"wrongID", read, []string{"other"}, false},
		{"extraRow", read, []string{"read", "extra"}, false},
		{"duplicateRow", read, []string{"read", "read"}, false},
		{"duplicateBlock", read + "," + read, []string{"read"}, false},
		{"wrongField", `{"type":"tool_use","ID":"read"}`, []string{"read"}, false},
		{"blankID", `{"type":"tool_use","id":" "}`, nil, false},
		{"malformedID", `{"type":"tool_use","id":1}`, nil, false},
		{"missingType", `{"id":"read"}`, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			pool := dbtest.New(t)
			_, cal := dbtest.SeedCalendar(t, pool, "owner@example.invalid", "fixture")
			a, turns := freshAgent(pool)
			a.accounts = db.NewAccountRepo(pool)
			a.calendars = db.NewCalendarRepo(pool)
			a.audit = db.NewAuditRepo(pool)
			provider := calfake.New()
			provider.Seed("fixture")
			a.clientFor = func(context.Context, int64) (calendar.API, error) { return provider, nil }
			conv, err := a.conversations.Create(ctx, "legacy")
			if err != nil {
				t.Fatal(err)
			}
			input := json.RawMessage(fmt.Sprintf(`{"calendar_id":%d,"summary":"once","start":"2026-01-01T12:00:00Z","end":"2026-01-01T13:00:00Z"}`, cal))
			content := json.RawMessage(fmt.Sprintf(`[{"type":"text","text":"test"},%s,{"type":"tool_use","id":"write","name":"create_event","input":%s}]`, tc.prefix, input))
			msg, err := a.messages.Insert(ctx, &db.AIMessage{ConversationID: conv, Role: db.RoleAssistant, Content: content})
			if err != nil {
				t.Fatal(err)
			}
			id, err := a.pending.Insert(ctx, &db.AIPendingAction{ConversationID: conv, MessageID: msg, ToolUseID: "write", ToolName: "create_event", ToolInput: input})
			if err != nil {
				t.Fatal(err)
			}
			for _, prior := range tc.prior {
				_, err := a.pending.InsertResolved(ctx, &db.AIPendingAction{ConversationID: conv, MessageID: msg, ToolUseID: prior, ToolName: "_auto_executed"}, db.PendingStatusApplied, json.RawMessage(`{"content":"read","is_error":false}`))
				if err != nil {
					t.Fatal(err)
				}
			}
			initial := db.ConvStateAwaitingConfirmation
			if tc.name == "missingRead" || tc.name == "missingWrite" {
				// Legacy workers changed thinking to awaiting_confirmation
				// only after all of the individual inserts succeeded.
				initial = db.ConvStateThinking
			}
			if err := a.conversations.SetState(ctx, conv, initial); err != nil {
				t.Fatal(err)
			}
			if err := a.SendUserMessage(ctx, conv, "before"); err == nil {
				t.Fatal("continued before resolution")
			}
			result := a.ResolvePendingAction(ctx, id, true)
			pool.Reset()
			fresh, mock := freshAgent(pool)
			if !tc.complete {
				if err := fresh.SendUserMessage(ctx, conv, "after"); err == nil {
					t.Fatal("continued incomplete turn after restart")
				}
			}
			row, err := fresh.pending.Get(ctx, id)
			if err != nil || row == nil || row.Status != db.PendingStatusApplied {
				t.Fatal("missing claim")
			}
			outcome, failed, valid := db.DecodeToolResult(row.Result)
			writes := provider.Calls()
			if len(writes) != 1 || !valid || failed || !strings.Contains(outcome, writes[0].EventID) {
				t.Fatal("confirmed write lost")
			}
			for _, apply := range []bool{true, false} {
				if err := fresh.ResolvePendingAction(ctx, id, apply); err == nil || !strings.Contains(err.Error(), "already resolved") {
					t.Fatalf("replay: %v", err)
				}
			}
			rows, err := fresh.pending.ListForMessage(ctx, msg)
			if err != nil || len(rows) != len(tc.prior)+1 || mock.count.Load() != 0 {
				t.Fatal("legacy rows rewritten or replayed")
			}
			history, err := fresh.messages.ListByConversation(ctx, conv)
			if err != nil {
				t.Fatal(err)
			}
			state, err := fresh.conversations.Get(ctx, conv)
			if err != nil || state == nil {
				t.Fatal("missing conversation")
			}
			if tc.complete {
				var blocks []ContentBlock
				if result != nil || len(history) != 3 || turns.count.Load() != 1 || state.State != db.ConvStateIdle ||
					json.Unmarshal(history[1].Content, &blocks) != nil || len(blocks) != 2 || blocks[0].ToolUseID != "write" || blocks[1].ToolUseID != "read" {
					t.Fatalf("complete turn blocked: %v", result)
				}
			} else if result == nil || !strings.Contains(result.Error(), "reconcile") || len(history) != 1 || turns.count.Load() != 0 || state.State != initial {
				t.Fatalf("incomplete turn: err=%v messages=%d turns=%d", result, len(history), turns.count.Load())
			}
		})
	}
}

func TestStageTurnRejectsMissingTool(t *testing.T) {
	pool := dbtest.New(t)
	ctx := t.Context()
	a, _ := freshAgent(pool)
	conv, err := a.conversations.Create(ctx, "stage")
	if err != nil {
		t.Fatal(err)
	}
	msg, err := a.messages.Insert(ctx, &db.AIMessage{ConversationID: conv, Role: db.RoleAssistant, Content: json.RawMessage(`[{"type":"tool_use","id":"read"},{"type":"tool_use","id":"write"}]`)})
	if err != nil {
		t.Fatal(err)
	}
	write := db.AIPendingAction{ToolUseID: "write", ToolName: "synthetic", Status: db.PendingStatusPending}
	if err := a.pending.StageTurn(ctx, conv, msg, []db.AIPendingAction{write}); err == nil {
		t.Fatal("published incomplete set")
	}
	if rows, err := a.pending.ListForMessage(ctx, msg); err != nil || len(rows) != 0 {
		t.Fatal("partial staging")
	}
	read := db.AIPendingAction{ToolUseID: "read", ToolName: "_auto_executed", Status: db.PendingStatusApplied, Result: json.RawMessage(`{"content":"ok","is_error":false}`)}
	if err := a.pending.StageTurn(ctx, conv, msg, []db.AIPendingAction{write, read}); err != nil {
		t.Fatal(err)
	}
}
