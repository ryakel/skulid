package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/ryakel/skulid/internal/calendar"
	"github.com/ryakel/skulid/internal/calendar/calfake"
	"github.com/ryakel/skulid/internal/db"
	"github.com/ryakel/skulid/internal/db/dbtest"
	gcal "google.golang.org/api/calendar/v3"
)

// Unwind the worker at one of two write boundaries. Only the fake calendar
// and PostgreSQL survive into the new agent. No application recovery hooks.
type crashPoint struct {
	*calfake.Client
	afterAudit bool
}

func (p *crashPoint) InsertEvent(ctx context.Context, id string, event *gcal.Event) (*gcal.Event, error) {
	saved, err := p.Client.InsertEvent(ctx, id, event)
	if err == nil && !p.afterAudit {
		panic(p)
	}
	return saved, err
}

type auditStatement struct{}

func (p *crashPoint) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "INSERT INTO audit_log") {
		return context.WithValue(ctx, auditStatement{}, true)
	}
	return ctx
}
func (p *crashPoint) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	if p.afterAudit && ctx.Value(auditStatement{}) == true && data.Err == nil {
		panic(p)
	}
}

func TestCrashAfterCalendarInsert(t *testing.T) {
	for _, phase := range []string{"beforeAudit", "afterAudit"} {
		t.Run(phase, func(t *testing.T) {
			ctx := t.Context()
			clean := dbtest.New(t)
			_, cal := dbtest.SeedCalendar(t, clean, "owner@example.invalid", "fixture")
			provider := calfake.New()
			provider.Seed("fixture")
			point := &crashPoint{provider, phase == "afterAudit"}
			cfg := clean.Config()
			cfg.ConnConfig.Tracer = point
			pool, err := pgxpool.NewWithConfig(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer pool.Close()
			build := func(pool *pgxpool.Pool, api calendar.API) (*Agent, *fakeContinuation) {
				a, m := freshAgent(pool)
				a.accounts = db.NewAccountRepo(pool)
				a.calendars = db.NewCalendarRepo(pool)
				a.audit = db.NewAuditRepo(pool)
				a.clientFor = func(context.Context, int64) (calendar.API, error) { return api, nil }
				return a, m
			}
			a, first := build(pool, point)
			conv, err := a.conversations.Create(ctx, "crash")
			if err != nil {
				t.Fatal(err)
			}
			input := json.RawMessage(fmt.Sprintf(`{"calendar_id":%d,"summary":"once","start":"2026-01-01T12:00:00Z","end":"2026-01-01T13:00:00Z"}`, cal))
			content, err := json.Marshal([]ContentBlock{{Type: "tool_use", ID: "one", Name: "create_event", Input: input}})
			if err != nil {
				t.Fatal(err)
			}
			msg, err := a.messages.Insert(ctx, &db.AIMessage{ConversationID: conv, Role: db.RoleAssistant, Content: content})
			if err != nil {
				t.Fatal(err)
			}
			if err := a.pending.StageTurn(ctx, conv, msg, []db.AIPendingAction{{ToolUseID: "one", ToolName: "create_event", ToolInput: input, Status: db.PendingStatusPending}}); err != nil {
				t.Fatal(err)
			}
			actions, err := a.pending.ListForMessage(ctx, msg)
			if err != nil || len(actions) != 1 {
				t.Fatalf("stage: %v", err)
			}
			id := actions[0].ID
			func() {
				defer func() {
					if r := recover(); r != point {
						t.Fatalf("expected worker interruption, got %v", r)
					}
				}()
				_ = a.ResolvePendingAction(ctx, id, true)
			}()
			pool.Close()
			fresh, second := build(clean, provider)
			original, err := fresh.pending.Get(ctx, id)
			if err != nil || original == nil || original.Status != db.PendingStatusApplied || original.ResolvedAt == nil || original.Result != nil {
				t.Fatalf("claim missing or finalized: %v", err)
			}
			for _, apply := range []bool{true, false} {
				if err := fresh.ResolvePendingAction(ctx, id, apply); err == nil || !strings.Contains(err.Error(), "already claimed") || !strings.Contains(err.Error(), "reconcile") {
					t.Fatalf("restart: %v", err)
				}
			}
			current, err := fresh.pending.Get(ctx, id)
			if err != nil || !reflect.DeepEqual(original, current) {
				t.Fatal("claim changed")
			}
			state, err := fresh.conversations.Get(ctx, conv)
			if err != nil || state == nil || state.State != db.ConvStateAwaitingConfirmation {
				t.Fatal("conversation released")
			}
			history, err := fresh.messages.ListByConversation(ctx, conv)
			if err != nil || len(history) != 1 || history[0].ID != msg || first.count.Load() != 0 || second.count.Load() != 0 {
				t.Fatal("turn replayed")
			}
			writes := provider.Calls()
			if len(writes) != 1 || writes[0].CalendarID != "fixture" || writes[0].Op != "insert" || writes[0].EventID == "" {
				t.Fatal("unexpected write count or destination")
			}
			ev, err := provider.GetEvent(ctx, "fixture", writes[0].EventID)
			if err != nil || ev == nil || ev.Summary != "once" || ev.Start.DateTime != "2026-01-01T12:00:00Z" || ev.End.DateTime != "2026-01-01T13:00:00Z" || ev.ExtendedProperties.Private[PropAISession] != fmt.Sprint(conv) || ev.ExtendedProperties.Private[calendar.PropManaged] != "1" {
				t.Fatal("provider outcome not verified")
			}
			rows, err := fresh.audit.Recent(ctx, 3)
			if err != nil || (!point.afterAudit && len(rows) != 0) || (point.afterAudit && (len(rows) != 1 || rows[0].TargetEventID != ev.Id || rows[0].Kind != "ai" || rows[0].Action != "create")) {
				t.Fatal("unexpected audit")
			}
			t.Logf("provider writes=%d audit rows=%d claim=%s SQL NULL result, state=%s, no replay", len(writes), len(rows), original.Status, state.State)
		})
	}
}
