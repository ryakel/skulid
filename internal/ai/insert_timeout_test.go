package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/ryakel/skulid/internal/calendar"
	"github.com/ryakel/skulid/internal/calendar/calfake"
	"github.com/ryakel/skulid/internal/db"
	"github.com/ryakel/skulid/internal/db/dbtest"
	gcal "google.golang.org/api/calendar/v3"
	"google.golang.org/api/googleapi"
)

type calendarLostReply struct {
	*calfake.Client
	mode string
}

func (c *calendarLostReply) InsertEvent(ctx context.Context, id string, event *gcal.Event) (*gcal.Event, error) {
	if c.mode == "denied" {
		return nil, &googleapi.Error{Code: 403, Message: "access denied"}
	}
	if _, err := c.Client.InsertEvent(ctx, id, event); err != nil {
		return nil, err
	}
	switch c.mode {
	case "dropped":
		return nil, io.ErrUnexpectedEOF
	case "cancelled":
		return nil, context.Canceled
	case "server":
		return nil, &googleapi.Error{Code: 502, Message: "private synthetic error"}
	case "missing":
		return nil, nil
	case "empty":
		return &gcal.Event{}, nil
	}
	return nil, fmt.Errorf("private synthetic timeout: %w", context.DeadlineExceeded)
}

// A model may propose the same insert under a new tool ID after an error.
// A fresh confirmation card could then duplicate an already saved event.
type replacementTurn struct {
	input json.RawMessage
	turns int
}

func (r *replacementTurn) RoundTrip(*http.Request) (*http.Response, error) {
	r.turns++
	payload, err := json.Marshal(Response{Content: []ContentBlock{{Type: "tool_use", ID: "replacement", Name: "create_event", Input: r.input}}})
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(payload)))}, nil
}

func TestCalendarInsertLostReply(t *testing.T) {
	for _, mode := range []string{"timeout", "sibling", "dropped", "cancelled", "server", "missing", "empty", "denied", "beforeDispatch"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			pool := dbtest.New(t)
			_, cal := dbtest.SeedCalendar(t, pool, "owner@example.invalid", "fixture")
			provider := &calendarLostReply{calfake.New(), mode}
			provider.Seed("fixture")
			input := json.RawMessage(fmt.Sprintf(`{"calendar_id":%d,"summary":"once","start":"2026-01-01T12:00:00Z","end":"2026-01-01T13:00:00Z"}`, cal))
			model := &replacementTurn{input: input}
			build := func() *Agent {
				a, _ := freshAgent(pool)
				a.accounts = db.NewAccountRepo(pool)
				a.calendars = db.NewCalendarRepo(pool)
				a.audit = db.NewAuditRepo(pool)
				a.clientFor = func(context.Context, int64) (calendar.API, error) {
					if mode == "beforeDispatch" {
						return nil, context.DeadlineExceeded
					}
					return provider, nil
				}
				a.client.hc.Transport = model
				return a
			}
			a := build()
			conv, err := a.conversations.Create(ctx, "timeout")
			if err != nil {
				t.Fatal(err)
			}
			tools := []ContentBlock{{Type: "tool_use", ID: "one", Name: "create_event", Input: input}}
			if mode == "sibling" {
				tools = append(tools, ContentBlock{Type: "tool_use", ID: "two", Name: "delete_event", Input: json.RawMessage(`{}`)})
			}
			var staged []db.AIPendingAction
			for _, tool := range tools {
				staged = append(staged, db.AIPendingAction{ToolUseID: tool.ID, ToolName: tool.Name, ToolInput: tool.Input, Status: db.PendingStatusPending})
			}
			content, err := json.Marshal(tools)
			if err != nil {
				t.Fatal(err)
			}
			msg, err := a.messages.Insert(ctx, &db.AIMessage{ConversationID: conv, Role: db.RoleAssistant, Content: content})
			if err != nil {
				t.Fatal(err)
			}
			if err := a.pending.StageTurn(ctx, conv, msg, staged); err != nil {
				t.Fatal(err)
			}
			rows, err := a.pending.ListForMessage(ctx, msg)
			if err != nil || len(rows) != len(staged) {
				t.Fatalf("staging: %v", err)
			}
			id := rows[0].ID
			result := a.ResolvePendingAction(ctx, id, true)
			pool.Reset()
			fresh := build()
			if mode == "sibling" {
				if err := fresh.ResolvePendingAction(ctx, rows[1].ID, false); err != nil {
					t.Fatal(err)
				}
			}
			open, err := fresh.pending.ListPendingByConversation(ctx, conv)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("writes=%d turns=%d pending=%d", len(provider.Calls()), model.turns, len(open))
			if mode == "denied" || mode == "beforeDispatch" {
				if result != nil || len(provider.Calls()) != 0 || model.turns != 1 {
					t.Fatal("definitive refusal treated as uncertain")
				}
				return
			}
			if result == nil || !strings.Contains(result.Error(), "reconcile") || !strings.Contains(result.Error(), "Do not repeat") || strings.Contains(result.Error(), "private") {
				t.Fatalf("missing safe warning: %v", result)
			}
			for _, apply := range []bool{true, false} {
				if err := fresh.ResolvePendingAction(ctx, id, apply); err == nil || !strings.Contains(err.Error(), "already claimed") {
					t.Fatalf("replay: %v", err)
				}
			}
			action, err := fresh.pending.Get(ctx, id)
			if err != nil || action == nil || action.Status != db.PendingStatusApplied || action.Result != nil {
				t.Fatal("ambiguous outcome incorrectly finalized")
			}
			state, err := fresh.conversations.Get(ctx, conv)
			if err != nil || state == nil || state.State != db.ConvStateAwaitingConfirmation {
				t.Fatal("conversation released")
			}
			history, err := fresh.messages.ListByConversation(ctx, conv)
			if err != nil || len(history) != 1 || len(open) != 0 || model.turns != 0 {
				t.Fatal("replacement action or continuation")
			}
			if len(provider.Calls()) != 1 || len(provider.Events("fixture")) != 1 {
				t.Fatal("unexpected external write count")
			}
		})
	}
}
