package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/ryakel/skulid/internal/calendar"
	"github.com/ryakel/skulid/internal/db"
	"github.com/ryakel/skulid/internal/db/dbtest"
	gcal "google.golang.org/api/calendar/v3"
)

// Only used against the disposable, unencrypted loopback dbtest instance.
// Drop one server-confirmed COMMIT response before pgx can consume it.
type ackLossConn struct {
	net.Conn
	armed       *atomic.Bool
	afterCommit func()
	tail        []byte
}

func (c *ackLossConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if n > 0 && c.armed.Load() {
		marker := []byte("C\x00\x00\x00\x0bCOMMIT\x00")
		buf := append(c.tail, b[:n]...)
		if bytes.Contains(buf, marker) && c.armed.CompareAndSwap(true, false) {
			c.Conn.Close()
			c.afterCommit()
			return 0, io.ErrUnexpectedEOF
		}
		c.tail = buf[max(0, len(buf)-len(marker)+1):]
	}
	return n, err
}

type singleCalendarWrite struct {
	calendar.API
	calls     atomic.Int32
	armed     atomic.Bool
	abortOnly bool
}

func (c *singleCalendarWrite) InsertEvent(_ context.Context, id string, event *gcal.Event) (*gcal.Event, error) {
	if c.calls.Add(1) != 1 || id != "fixture" || event.Summary != "once" {
		return nil, fmt.Errorf("unexpected calendar dispatch")
	}
	c.armed.Store(!c.abortOnly)
	return &gcal.Event{Id: "fixture-ack"}, nil
}

func TestLostCommitAcknowledgement(t *testing.T) {
	// Each subtest has a new isolated database and only one conversation.
	cases := map[string]string{
		"exact": "",
		"newerID": `INSERT INTO ai_message(conversation_id,role,content_jsonb,created_at)
        SELECT conversation_id,'user','[]','2000-01-01' FROM ai_message ORDER BY id DESC LIMIT 1`,
		"newerTime":        `UPDATE ai_message SET created_at=now()+interval '1 day' WHERE role='assistant'`,
		"differentID":      `UPDATE ai_message SET id=id+10 WHERE id=(SELECT max(id) FROM ai_message)`,
		"changedContent":   `UPDATE ai_message SET content_jsonb='[]' WHERE id=(SELECT max(id) FROM ai_message)`,
		"differentRole":    `UPDATE ai_message SET role='assistant' WHERE id=(SELECT max(id) FROM ai_message)`,
		"differentState":   `UPDATE ai_conversation SET state='idle'`,
		"differentOutcome": `UPDATE ai_pending_action SET result_jsonb='{"content":"unrelated","is_error":false}'`,
	}
	for name, sql := range cases {
		t.Run(name, func(t *testing.T) { checkLostAck(t, sql, false) })
	}
}

func TestFinalizeCommitRollback(t *testing.T) {
	checkLostAck(t, "", true)
}

func checkLostAck(t *testing.T, mutation string, abortOnly bool) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	clean := dbtest.New(t)
	cfg := clean.Config()
	if cfg.ConnConfig.TLSConfig != nil || (cfg.ConnConfig.Host != "localhost" && cfg.ConnConfig.Host != "127.0.0.1" && cfg.ConnConfig.Host != "::1") {
		t.Skip("fault injection requires a disposable plaintext loopback database")
	}
	fake := &singleCalendarWrite{abortOnly: abortOnly}
	afterCommit := func() {
		if mutation != "" {
			tag, err := clean.Exec(ctx, mutation)
			if err != nil || tag.RowsAffected() != 1 {
				t.Errorf("fixture update: %v %v", tag, err)
			}
		}
	}
	dial := cfg.ConnConfig.DialFunc
	cfg.ConnConfig.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &ackLossConn{Conn: conn, armed: &fake.armed, afterCommit: afterCommit}, nil
	}
	loss, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer loss.Close()
	build := func(pool *pgxpool.Pool) (*Agent, *fakeContinuation) {
		a, mock := freshAgent(pool)
		a.accounts = db.NewAccountRepo(pool)
		a.calendars = db.NewCalendarRepo(pool)
		a.audit = db.NewAuditRepo(pool)
		a.clientFor = func(context.Context, int64) (calendar.API, error) { return fake, nil }
		return a, mock
	}
	a, first := build(loss)
	owner, err := a.accounts.Upsert(ctx, "owner", "owner@example.invalid", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	cal, err := a.calendars.Upsert(ctx, owner, "fixture", "Test", "UTC", "")
	if err != nil {
		t.Fatal(err)
	}
	conv, err := a.conversations.Create(ctx, "once")
	if err != nil {
		t.Fatal(err)
	}
	_, err = a.messages.Insert(ctx, &db.AIMessage{ConversationID: conv, Role: db.RoleUser, Content: json.RawMessage(`[{"type":"text","text":"create one test event"}]`)})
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
	err = a.pending.StageTurn(ctx, conv, msg, []db.AIPendingAction{{ToolUseID: "one", ToolName: "create_event", ToolInput: input, Status: db.PendingStatusPending}})
	if err != nil {
		t.Fatal(err)
	}
	actions, err := a.pending.ListForMessage(ctx, msg)
	if err != nil || len(actions) != 1 {
		t.Fatalf("stage: %d %v", len(actions), err)
	}
	id := actions[0].ID
	if abortOnly {
		// Sequence advances survive rollback, so the second attempt succeeds.
		_, err := clean.Exec(ctx, `CREATE SEQUENCE attempts;
            CREATE FUNCTION fail_once() RETURNS trigger LANGUAGE plpgsql AS $$
            BEGIN
               IF nextval('attempts')=1 THEN
                 RAISE EXCEPTION 'abort at commit' USING ERRCODE='40001';
               END IF;
               RETURN NEW;
            END $$;
            CREATE CONSTRAINT TRIGGER abort_once AFTER UPDATE ON ai_pending_action
            DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (NEW.result_jsonb IS NOT NULL)
            EXECUTE FUNCTION fail_once()`)
		if err != nil {
			t.Fatal(err)
		}
	}
	err = a.ResolvePendingAction(ctx, id, true)
	if abortOnly {
		var attempts int
		if e := clean.QueryRow(ctx, `SELECT last_value FROM attempts`).Scan(&attempts); e != nil || attempts != 2 {
			t.Fatalf("persistence attempts=%d, query=%v, finalize=%v", attempts, e, err)
		}
	}
	if fake.armed.Load() {
		t.Fatal("commit response never dropped")
	}
	if mutation != "" {
		if err == nil || first.count.Load() != 0 || fake.calls.Load() != 1 {
			t.Fatalf("ambiguous commit continued: %v", err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	loss.Reset()
	after, second := build(clean)
	for _, apply := range []bool{true, false} {
		err := after.ResolvePendingAction(ctx, id, apply)
		if err == nil || !strings.Contains(err.Error(), "already resolved") {
			t.Fatalf("replay %v", err)
		}
	}
	row, err := after.pending.Get(ctx, id)
	if err != nil || row == nil || row.Status != db.PendingStatusApplied || !strings.Contains(string(row.Result), "fixture-ack") {
		t.Fatal("lost durable result")
	}
	audit, err := after.audit.Recent(ctx, 3)
	if err != nil || len(audit) != 1 || audit[0].TargetEventID != "fixture-ack" {
		t.Fatal("audit")
	}
	left, err := after.pending.ListPendingByConversation(ctx, conv)
	if err != nil || len(left) != 0 {
		t.Fatal("pending actions")
	}
	history, err := after.messages.ListByConversation(ctx, conv)
	if err != nil || len(history) != 4 || history[3].Role != db.RoleAssistant || history[2].Role != db.RoleUser || !strings.Contains(string(history[2].Content), "fixture-ack") {
		t.Fatal("combined message missing or duplicated")
	}
	current, err := after.conversations.Get(ctx, conv)
	if err != nil || current == nil {
		t.Fatal("state")
	}
	t.Logf("after fresh client: state=%s writes=%d audits=%d pending=%d messages=%d turns=%d", current.State, fake.calls.Load(), len(audit), len(left), len(history), first.count.Load()+second.count.Load())
	if fake.calls.Load() != 1 || first.count.Load() != 1 || second.count.Load() != 0 {
		t.Fatal("unexpected external dispatch")
	}
	if current.State != db.ConvStateIdle {
		t.Fatalf("Reply unavailable: state %s", current.State)
	}
}
