package httpx

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gcal "google.golang.org/api/calendar/v3"

	"github.com/ryakel/skulid/internal/ai"
	"github.com/ryakel/skulid/internal/auth"
	"github.com/ryakel/skulid/internal/calendar"
	"github.com/ryakel/skulid/internal/config"
	"github.com/ryakel/skulid/internal/db"
	"github.com/ryakel/skulid/internal/db/dbtest"
)

// Keep the provider call in flight until the competing HTTP requests finish.
type gatedCalendar struct {
	calendar.API
	calls            atomic.Int32
	entered, release chan struct{}
}

func (c *gatedCalendar) InsertEvent(ctx context.Context, id string, event *gcal.Event) (*gcal.Event, error) {
	if c.calls.Add(1) == 1 {
		close(c.entered)
		select {
		case <-c.release:
		case <-time.After(10 * time.Second):
			return nil, fmt.Errorf("timed out waiting for competing requests")
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if id != "fixture" || event.Summary != "once" {
		return nil, fmt.Errorf("unexpected event")
	}
	return &gcal.Event{Id: "fixture-event"}, nil
}

func TestApplyWhileInFlight(t *testing.T)      { runApply(t, 0, false) }
func TestApplyAfterResultTimeout(t *testing.T) { runApply(t, 2, false) }
func TestApplyTransientTimeout(t *testing.T)   { runApply(t, 1, false) }

func TestApplyWithMalformedSibling(t *testing.T) { runApply(t, 0, true) }

func runApply(t *testing.T, failures int, malformed bool) {
	failResult := failures == 2
	t.Helper()
	pool := dbtest.New(t)
	ctx := t.Context()
	accounts, calendars := db.NewAccountRepo(pool), db.NewCalendarRepo(pool)
	accountID, err := accounts.Upsert(ctx, "owner", "owner@example.invalid", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	calendarID, err := calendars.Upsert(ctx, accountID, "fixture", "Test", "UTC", "")
	if err != nil {
		t.Fatal(err)
	}
	conversations, messages, pending := db.NewAIConversationRepo(pool), db.NewAIMessageRepo(pool), db.NewAIPendingActionRepo(pool)
	conv, err := conversations.Create(ctx, "write")
	if err != nil {
		t.Fatal(err)
	}
	msg, err := messages.Insert(ctx, &db.AIMessage{ConversationID: conv, Role: db.RoleAssistant, Content: json.RawMessage(`[{"type":"tool_use","id":"first"},{"type":"tool_use","id":"second"}]`)})
	if err != nil {
		t.Fatal(err)
	}
	// The untouched sibling prevents a model turn. Exercise real tool dispatch,
	// replacing only the calendar client.
	input := json.RawMessage(fmt.Sprintf(`{"calendar_id":%d,"summary":"once","start":"2026-01-01T12:00:00Z","end":"2026-01-01T13:00:00Z"}`, calendarID))
	err = pending.StageTurn(ctx, conv, msg, []db.AIPendingAction{
		{ToolUseID: "first", ToolName: "create_event", ToolInput: input, Status: db.PendingStatusPending},
		{ToolUseID: "second", ToolName: "create_event", ToolInput: input, Status: db.PendingStatusPending},
	})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := pending.ListForMessage(ctx, msg)
	if err != nil || len(rows) != 2 {
		t.Fatalf("staging: %d, %v", len(rows), err)
	}
	id := rows[0].ID
	if malformed {
		// A historical result without is_error cannot be combined. Do
		// not discard a newer confirmed provider effect on its account.
		if ok, err := pending.Claim(ctx, rows[1].ID, db.PendingStatusApplied); err != nil || !ok {
			t.Fatalf("claim: %v", err)
		}
		_, err := pool.Exec(ctx, `UPDATE ai_pending_action SET
            result_jsonb='{"content":"legacy"}'::jsonb WHERE id=$1`, rows[1].ID)
		if err != nil {
			t.Fatal(err)
		}
	}
	if failures > 0 {
		// Inject a statement cancellation only on finalization, after the
		// external write and local audit. The claim must survive rollback.
		// nextval survives the injected rollback, so only the first N
		// attempts fail. An extra retry after two failures would succeed.
		_, err = pool.Exec(ctx, fmt.Sprintf(`
          CREATE SEQUENCE attempts;
          CREATE FUNCTION reject_result() RETURNS TRIGGER LANGUAGE plpgsql AS $$
          BEGIN
            IF nextval('attempts') <= %d THEN
              RAISE EXCEPTION 'fixture timeout' USING ERRCODE='57014';
            END IF;
            RETURN NEW;
          END; $$;
          CREATE TRIGGER result_timeout BEFORE UPDATE OF result_jsonb ON ai_pending_action
          FOR EACH ROW EXECUTE FUNCTION reject_result();`, failures))
		if err != nil {
			t.Fatal(err)
		}
	}
	fake := &gatedCalendar{entered: make(chan struct{}), release: make(chan struct{})}
	client := func(context.Context, int64) (calendar.API, error) { return fake, nil }
	tofu := auth.NewTOFU(db.NewSettingRepo(pool))
	if err := tofu.Claim(ctx, "owner", "owner@example.invalid"); err != nil {
		t.Fatal(err)
	}
	sessions := auth.NewSessionManager([]byte("fixture only"), false)
	audit := db.NewAuditRepo(pool)
	router := func() http.Handler {
		agent := ai.NewAgent(nil, conversations, messages, pending, accounts, calendars, audit, nil, nil, nil, nil, nil, client, slog.Default())
		s := Server{Cfg: &config.Config{}, Agent: agent, Sessions: sessions, TOFU: tofu, Log: slog.Default()}
		return s.Router()
	}
	post := func(h http.Handler, subject, verb string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/assistant/%d/actions/%d/%s", conv, id, verb), nil)
		login := httptest.NewRecorder()
		sessions.Issue(login, auth.Session{GoogleSub: subject, Email: subject + "@example.invalid"})
		req.AddCookie(login.Result().Cookies()[0])
		out := httptest.NewRecorder()
		h.ServeHTTP(out, req)
		return out
	}
	h := router()
	for _, verb := range []string{"apply", "reject"} {
		if out := post(h, "other", verb); out.Code != http.StatusForbidden {
			t.Fatalf("non-owner %s: %d", verb, out.Code)
		}
	}
	if a, err := pending.Get(ctx, id); err != nil || a == nil || a.Status != db.PendingStatusPending || fake.calls.Load() != 0 {
		t.Fatal("non-owner affected action")
	}
	var release sync.Once
	unblock := func() { release.Do(func() { close(fake.release) }) }
	result := make(chan *httptest.ResponseRecorder, 1)
	var worker sync.WaitGroup
	defer func() { unblock(); worker.Wait() }()
	worker.Go(func() { result <- post(h, "owner", "apply") })
	select {
	case <-fake.entered:
	case out := <-result:
		t.Fatalf("no dispatch: %d %s", out.Code, out.Body)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for dispatch")
	}
	for _, verb := range []string{"apply", "reject"} {
		if out := post(h, "owner", verb); !strings.Contains(out.Body.String(), "already claimed") {
			t.Fatalf("competing %s: %d %s", verb, out.Code, out.Body)
		}
	}
	unblock()
	out := <-result
	want := "already resolved"
	if failResult {
		if out.Code != http.StatusInternalServerError || !strings.Contains(out.Body.String(), "Reconcile") || !strings.Contains(out.Body.String(), "unconfirmed") || strings.Contains(out.Body.String(), "fixture timeout") {
			t.Fatalf("missing failure: %d %s", out.Code, out.Body)
		}
		if _, err := pool.Exec(ctx, "DROP TRIGGER result_timeout ON ai_pending_action"); err != nil {
			t.Fatal(err)
		}
		want = "reconcile"
	} else if malformed {
		if out.Code != http.StatusInternalServerError || !strings.Contains(out.Body.String(), "result recorded") || !strings.Contains(out.Body.String(), "reconcile") {
			t.Fatalf("missing reconciliation warning: %d %s", out.Code, out.Body)
		}
	} else if out.Code != http.StatusFound {
		t.Fatalf("apply: %d %s", out.Code, out.Body)
	}
	if failures > 0 {
		var n int
		if err := pool.QueryRow(ctx, "SELECT last_value FROM attempts").Scan(&n); err != nil || n != 2 {
			t.Fatalf("finalization attempts: %d %v", n, err)
		}
	}
	pool.Reset()
	after := router()
	for _, verb := range []string{"apply", "reject"} {
		if out := post(after, "owner", verb); !strings.Contains(out.Body.String(), want) {
			t.Fatalf("replayed %s: %d %s", verb, out.Code, out.Body)
		}
	}
	if malformed {
		var unchanged bool
		err := pool.QueryRow(ctx, `SELECT result_jsonb='{"content":"legacy"}'::jsonb
            FROM ai_pending_action WHERE id=$1`, rows[1].ID).Scan(&unchanged)
		if err != nil || !unchanged {
			t.Fatalf("altered sibling: %v", err)
		}
		current, err := conversations.Get(ctx, conv)
		if err != nil || current == nil || current.State != db.ConvStateAwaitingConfirmation {
			t.Fatal("advanced conversation with invalid sibling")
		}
	}
	saved, err := pending.Get(ctx, id)
	if err != nil || saved == nil || saved.Status != db.PendingStatusApplied || (len(saved.Result) == 0) != failResult {
		t.Fatalf("claim: %+v %v", saved, err)
	}
	if !failResult && !strings.Contains(string(saved.Result), "fixture-event") {
		t.Fatal("missing durable result")
	}
	entries, err := audit.Recent(ctx, 2)
	if err != nil || len(entries) != 1 || entries[0].TargetEventID != "fixture-event" || fake.calls.Load() != 1 {
		t.Fatalf("writes: %d, audit: %+v %v", fake.calls.Load(), entries, err)
	}
	if m, err := messages.ListByConversation(ctx, conv); err != nil || len(m) != 1 {
		t.Fatalf("unexpected continuation: %d %v", len(m), err)
	}
}
