package ai

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ryakel/skulid/internal/db"
	"github.com/ryakel/skulid/internal/db/dbtest"
)

type fakeContinuation struct {
	fail    bool
	count   atomic.Int32
	bounded atomic.Bool
}

func (f *fakeContinuation) RoundTrip(req *http.Request) (*http.Response, error) {
	f.count.Add(1)
	if f.fail {
		return nil, io.ErrUnexpectedEOF
	}
	if d, ok := req.Context().Deadline(); ok && time.Until(d) > 0 && time.Until(d) <= 5*time.Minute {
		f.bounded.Store(true)
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"content":[{"type":"text","text":"done"}]}`))}, nil
}

func freshAgent(pool *pgxpool.Pool) (*Agent, *fakeContinuation) {
	mock := &fakeContinuation{}
	return &Agent{
		pending:       db.NewAIPendingActionRepo(pool),
		conversations: db.NewAIConversationRepo(pool),
		messages:      db.NewAIMessageRepo(pool),
		client:        &Client{hc: &http.Client{Transport: mock}},
		log:           slog.Default(),
	}, mock
}

func stagedPair(t *testing.T, pool *pgxpool.Pool) (*Agent, *fakeContinuation, int64, []int64) {
	t.Helper()
	a, mock := freshAgent(pool)
	ctx := context.Background()
	conv, err := a.conversations.Create(ctx, "pair")
	if err != nil {
		t.Fatal(err)
	}
	msg, err := a.messages.Insert(ctx, &db.AIMessage{ConversationID: conv, Role: db.RoleAssistant, Content: json.RawMessage(`[{"type":"tool_use","id":"a"},{"type":"tool_use","id":"b"},{"type":"tool_use","id":"read"}]`)})
	if err != nil {
		t.Fatal(err)
	}
	ids := []int64{}
	for _, name := range []string{"a", "b"} {
		id, err := a.pending.Insert(ctx, &db.AIPendingAction{ConversationID: conv, MessageID: msg, ToolUseID: name, ToolName: "synthetic"})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if _, err := a.pending.InsertResolved(ctx, &db.AIPendingAction{ConversationID: conv, MessageID: msg, ToolUseID: "read", ToolName: "_auto_executed"}, db.PendingStatusApplied, json.RawMessage(`{"content":"ok","is_error":false}`)); err != nil {
		t.Fatal(err)
	}
	if err := a.conversations.SetState(ctx, conv, db.ConvStateAwaitingConfirmation); err != nil {
		t.Fatal(err)
	}
	return a, mock, conv, ids
}

func TestPendingClaimDoesNotCompleteSibling(t *testing.T) {
	a, mock, conv, ids := stagedPair(t, dbtest.New(t))
	ctx := context.Background()
	// Simulate an applied action still executing when its sibling is rejected.
	if ok, err := a.pending.Claim(ctx, ids[0], db.PendingStatusApplied); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if err := a.ResolvePendingAction(ctx, ids[1], false); err != nil {
		t.Fatal(err)
	}
	if n := mock.count.Load(); n != 0 {
		t.Fatalf("advanced %d times with an unfinished sibling", n)
	}
	rows, err := a.messages.ListByConversation(ctx, conv)
	if err != nil || len(rows) != 1 {
		t.Fatalf("unexpected messages: %d %v", len(rows), err)
	}
}

func TestConcurrentRejectionsContinueOnce(t *testing.T) {
	pool := dbtest.New(t)
	a, mock, conv, ids := stagedPair(t, pool)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// Hold result updates until both claims are visible. Merely starting two
	// goroutines together usually misses this interleaving on a cold pool.
	_, err := pool.Exec(ctx, `
 CREATE FUNCTION wait_for_claims() RETURNS TRIGGER LANGUAGE plpgsql AS $$
 BEGIN
   PERFORM pg_advisory_xact_lock_shared(6201);
   RETURN NEW;
 END; $$;
 CREATE TRIGGER result_gate BEFORE UPDATE OF result_jsonb ON ai_pending_action
 FOR EACH ROW EXECUTE FUNCTION wait_for_claims();`)
	if err != nil {
		t.Fatal(err)
	}
	barrier, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var workers sync.WaitGroup
	defer func() {
		cancel()
		_ = barrier.Rollback(context.Background())
		workers.Wait()
	}()
	if _, err := barrier.Exec(ctx, `SELECT pg_advisory_xact_lock(6201)`); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	errs := make(chan error, 2)
	for _, id := range ids {
		workers.Go(func() { <-start; errs <- a.ResolvePendingAction(ctx, id, false) })
	}
	close(start)
	for {
		var claimed int
		if err := barrier.QueryRow(ctx, `SELECT count(*) FROM ai_pending_action WHERE conversation_id=$1 AND id=ANY($2::bigint[]) AND status='rejected' AND result_jsonb IS NULL`, conv, ids).Scan(&claimed); err != nil {
			t.Fatal(err)
		}
		if claimed == 2 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if err := barrier.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	workers.Wait()
	for range ids {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	if got := mock.count.Load(); got != 1 {
		t.Fatalf("continuations: %d", got)
	}
	rows, err := a.messages.ListByConversation(ctx, conv)
	if err != nil || len(rows) != 3 || rows[1].Role != db.RoleUser {
		t.Fatalf("messages: %d %v", len(rows), err)
	}
	var blocks []ContentBlock
	if err := json.Unmarshal(rows[1].Content, &blocks); err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 3 || blocks[0].ToolUseID != "a" || blocks[1].ToolUseID != "b" || blocks[2].ToolUseID != "read" ||
		!blocks[0].IsError || !blocks[1].IsError || blocks[2].Content != "ok" {
		t.Fatalf("invalid combined results: %#v", blocks)
	}
}

func TestStageAndFinalizeRollback(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	convs := db.NewAIConversationRepo(pool)
	msgs := db.NewAIMessageRepo(pool)
	pending := db.NewAIPendingActionRepo(pool)
	conv, err := convs.Create(ctx, "rollback")
	if err != nil {
		t.Fatal(err)
	}
	msg, err := msgs.Insert(ctx, &db.AIMessage{ConversationID: conv, Role: db.RoleAssistant, Content: json.RawMessage(`[{"type":"tool_use","id":"a"},{"type":"tool_use","id":"b"}]`)})
	if err != nil {
		t.Fatal(err)
	}
	action := db.AIPendingAction{ToolUseID: "a", ToolName: "synthetic", Status: db.PendingStatusPending}
	if err := pending.StageTurn(ctx, conv, msg, []db.AIPendingAction{action, action}); err == nil {
		t.Fatal("accepted duplicate action")
	}
	if rows, err := pending.ListForMessage(ctx, msg); err != nil || len(rows) != 0 {
		t.Fatalf("partial batch visible: %d %v", len(rows), err)
	}
	read := db.AIPendingAction{ToolUseID: "b", ToolName: "_auto_executed", Status: db.PendingStatusApplied, Result: json.RawMessage(`{"content":"read","is_error":false}`)}
	if err := pending.StageTurn(ctx, conv, msg, []db.AIPendingAction{action, read}); err != nil {
		t.Fatal(err)
	}
	if err := pending.StageTurn(ctx, conv, msg, []db.AIPendingAction{action, read}); err == nil {
		t.Fatal("staged message twice")
	}
	waiting, err := pending.ListPendingByConversation(ctx, conv)
	if err != nil || len(waiting) != 1 {
		t.Fatalf("expected one claimable action: %d %v", len(waiting), err)
	}
	claimed := &waiting[0]
	if ok, err := pending.Claim(ctx, claimed.ID, db.PendingStatusApplied); !ok || err != nil {
		t.Fatalf("claim: %v %v", ok, err)
	}
	result := json.RawMessage(`{"content":"applied","is_error":false}`)
	invalid := func([]db.AIPendingAction) (json.RawMessage, error) { return json.RawMessage(`{`), nil }
	if ok, err := pending.Finalize(ctx, claimed, db.PendingStatusApplied, result, invalid); ok || err == nil {
		t.Fatal("committed invalid message")
	}
	if row, err := pending.Get(ctx, claimed.ID); err != nil || row == nil || len(row.Result) != 0 {
		t.Fatal("incomplete rollback")
	}
	if c, err := convs.Get(ctx, conv); err != nil || c.State != db.ConvStateAwaitingConfirmation {
		t.Fatal("rollback moved conversation")
	}
	if won, err := pending.Claim(ctx, claimed.ID, db.PendingStatusApplied); won || err != nil {
		t.Fatal("rolled back the original claim")
	}
	if ok, err := pending.Finalize(ctx, claimed, db.PendingStatusApplied, result, combinedResults); !ok || err != nil {
		t.Fatalf("finalize: %v %v", ok, err)
	}
	if ok, err := pending.Finalize(ctx, claimed, db.PendingStatusApplied, result, combinedResults); ok || err == nil {
		t.Fatal("finalized twice")
	}
	if ms, err := msgs.ListByConversation(ctx, conv); err != nil || len(ms) != 2 {
		t.Fatal("unexpected messages")
	}
	if c, err := convs.Get(ctx, conv); err != nil || c.State != db.ConvStateThinking {
		t.Fatal("conversation did not advance")
	}
}

func TestCancelAfterClaimStillAdvances(t *testing.T) {
	pool := dbtest.New(t)
	a, mock, conv, ids := stagedPair(t, pool)
	ctx, stop := context.WithTimeout(context.Background(), 15*time.Second)
	defer stop()
	if err := a.ResolvePendingAction(ctx, ids[0], false); err != nil {
		t.Fatal(err)
	}
	// The parent lock guarantees cancellation occurs between Claim and commit.
	barrier, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	call, cancel := context.WithCancel(ctx)
	var worker sync.WaitGroup
	defer func() {
		cancel()
		_ = barrier.Rollback(context.Background())
		worker.Wait()
	}()
	if _, err := barrier.Exec(ctx, `SELECT id FROM ai_message WHERE conversation_id=$1 AND role='assistant' FOR UPDATE`, conv); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	worker.Go(func() { done <- a.ResolvePendingAction(call, ids[1], false) })
	for {
		var claimed bool
		if err := barrier.QueryRow(ctx, `SELECT status='rejected' AND result_jsonb IS NULL FROM ai_pending_action WHERE conversation_id=$1 AND id=$2`, conv, ids[1]).Scan(&claimed); err != nil {
			t.Fatal(err)
		}
		if claimed {
			break
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := barrier.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if mock.count.Load() != 1 || !mock.bounded.Load() {
		t.Fatal("expected a single bounded continuation")
	}
	if c, err := a.conversations.Get(ctx, conv); err != nil || c == nil || c.State != db.ConvStateIdle {
		t.Fatal("did not finish continuation")
	}
}

func TestRestartHoldsUnconfirmedClaim(t *testing.T) {
	pool := dbtest.New(t)
	a, _, conv, ids := stagedPair(t, pool)
	ctx := context.Background()
	if ok, err := a.pending.Claim(ctx, ids[0], db.PendingStatusApplied); !ok || err != nil {
		t.Fatalf("claim: %v %v", ok, err)
	}
	// Simulate losing the worker after dispatch. The new agent has only DB state.
	pool.Reset()
	after, mock := freshAgent(pool)
	if err := after.ResolvePendingAction(ctx, ids[0], true); err == nil || !strings.Contains(err.Error(), "reconcile") {
		t.Fatalf("expected reconciliation hold: %v", err)
	}
	if err := after.ResolvePendingAction(ctx, ids[1], false); err != nil {
		t.Fatal(err)
	}
	if got, err := after.pending.Get(ctx, ids[0]); err != nil || got == nil || got.Status != db.PendingStatusApplied || len(got.Result) != 0 {
		t.Fatal("claim changed after restart")
	}
	if rows, err := after.messages.ListByConversation(ctx, conv); err != nil || len(rows) != 1 || mock.count.Load() != 0 {
		t.Fatal("continued uncertain turn after restart")
	}
}

func TestRestartDoesNotReplayCombinedMessage(t *testing.T) {
	pool := dbtest.New(t)
	a, _, conv, ids := stagedPair(t, pool)
	ctx := context.Background()
	if err := a.ResolvePendingAction(ctx, ids[0], false); err != nil {
		t.Fatal(err)
	}
	if ok, err := a.pending.Claim(ctx, ids[1], db.PendingStatusApplied); !ok || err != nil {
		t.Fatalf("claim: %v %v", ok, err)
	}
	action, err := a.pending.Get(ctx, ids[1])
	if err != nil || action == nil {
		t.Fatal("missing claim")
	}
	if ok, err := a.pending.Finalize(ctx, action, db.PendingStatusApplied, json.RawMessage(`{"content":"complete","is_error":false}`), combinedResults); !ok || err != nil {
		t.Fatalf("finalization: %v %v", ok, err)
	}
	pool.Reset()
	after, mock := freshAgent(pool)
	if err := after.ResolvePendingAction(ctx, ids[1], true); err == nil {
		t.Fatal("accepted replay")
	}
	if rows, err := after.messages.ListByConversation(ctx, conv); err != nil || len(rows) != 2 || rows[1].Role != db.RoleUser || mock.count.Load() != 0 {
		t.Fatal("duplicated committed reply after restart")
	}
}

func TestAdvanceFailsAfterCommit(t *testing.T) {
	pool := dbtest.New(t)
	a, mock, conv, ids := stagedPair(t, pool)
	ctx := t.Context()
	mock.fail = true
	if err := a.ResolvePendingAction(ctx, ids[0], false); err != nil {
		t.Fatal(err)
	}
	if err := a.ResolvePendingAction(ctx, ids[1], false); err == nil || !strings.Contains(err.Error(), "results recorded") {
		t.Fatalf("advance: %v", err)
	}
	pool.Reset()
	after, resumed := freshAgent(pool)
	for _, id := range ids {
		if err := after.ResolvePendingAction(ctx, id, true); err == nil || !strings.Contains(err.Error(), "already resolved") {
			t.Fatalf("replay: %v", err)
		}
	}
	rows, err := after.messages.ListByConversation(ctx, conv)
	if err != nil || len(rows) != 2 || rows[1].Role != db.RoleUser || mock.count.Load() != 1 || resumed.count.Load() != 0 {
		t.Fatalf("combined result or model dispatch duplicated: %v", err)
	}
}

func TestLegacyNullIsNotAResult(t *testing.T) {
	for _, raw := range []string{
		`null`, `{"is_error": false}`, `{"content": "ok"}`, `{"content": 1, "is_error": false}`,
		`{"content": "ok", "is_error": null}`, `[]`, `{"CONTENT":"no","is_error":false}`,
	} {
		t.Run(raw, func(t *testing.T) { checkLegacyResult(t, raw) })
	}
}

func checkLegacyResult(t *testing.T, raw string) {
	pool := dbtest.New(t)
	a, mock, conv, ids := stagedPair(t, pool)
	ctx := t.Context()
	// A malformed stored result differs from the SQL NULL of an in-flight claim.
	if ok, err := a.pending.Claim(ctx, ids[0], db.PendingStatusApplied); err != nil || !ok {
		t.Fatalf("claim: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE ai_pending_action SET result_jsonb=$2::jsonb WHERE id=$1`, ids[0], raw); err != nil {
		t.Fatal(err)
	}
	before, getErr := a.pending.Get(ctx, ids[0])
	if getErr != nil || before == nil {
		t.Fatal("missing legacy fixture")
	}
	if err := a.ResolvePendingAction(ctx, ids[0], true); err == nil || !strings.Contains(err.Error(), "reconcile") {
		t.Fatalf("legacy result: %v", err)
	}
	if err := a.ResolvePendingAction(ctx, ids[1], false); err == nil || !strings.Contains(err.Error(), "reconcile") {
		t.Fatalf("legacy sibling: %v", err)
	}
	legacy, err := a.pending.Get(ctx, ids[0])
	if err != nil || legacy == nil || string(legacy.Result) != string(before.Result) {
		t.Fatal("changed legacy data")
	}
	other, err := a.pending.Get(ctx, ids[1])
	if err != nil || other == nil || other.Status != db.PendingStatusRejected || !json.Valid(other.Result) {
		t.Fatal("lost known outcome")
	}
	rows, err := a.messages.ListByConversation(ctx, conv)
	if err != nil || len(rows) != 1 || mock.count.Load() != 0 {
		t.Fatal("continued through ambiguous result")
	}
}

func TestFinalizeRequiresOriginalClaim(t *testing.T) {
	pool := dbtest.New(t)
	a, mock, _, ids := stagedPair(t, pool)
	ctx := t.Context()
	action, err := a.pending.Get(ctx, ids[0])
	if err != nil || action == nil {
		t.Fatal("missing action")
	}
	if ok, err := a.pending.Claim(ctx, ids[0], db.PendingStatusApplied); !ok || err != nil {
		t.Fatalf("claim: %v %v", ok, err)
	}
	malformed := json.RawMessage(`{"content":"missing error flag"}`)
	if ready, err := a.pending.Finalize(ctx, action, db.PendingStatusApplied, malformed, combinedResults); ready || err == nil || db.RetryFinalize(err) {
		t.Fatal("accepted or retried malformed new outcome")
	}
	result := json.RawMessage(`{"content":"provider confirmed","is_error":false}`)
	for _, change := range []func(*db.AIPendingAction){
		func(a *db.AIPendingAction) { a.ToolUseID = "other" },
		func(a *db.AIPendingAction) { a.ToolName = "other" },
		func(a *db.AIPendingAction) { a.ToolInput = json.RawMessage(`{"other":true}`) },
	} {
		changed := *action
		change(&changed)
		if ready, err := a.pending.Finalize(ctx, &changed, db.PendingStatusApplied, result, combinedResults); ready || err == nil || db.RetryFinalize(err) {
			t.Fatal("accepted or retried mismatched result")
		}
	}
	if ready, err := a.pending.Finalize(ctx, action, db.PendingStatusApplied, result, combinedResults); ready || err != nil {
		t.Fatalf("original result: %v %v", ready, err)
	}
	if ready, err := a.pending.Finalize(ctx, action, db.PendingStatusApplied, result, combinedResults); ready || err == nil || mock.count.Load() != 0 {
		t.Fatal("accepted duplicate result")
	}
}
