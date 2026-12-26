package db

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// AIConversation states.
const (
	ConvStateIdle                 = "idle"
	ConvStateAwaitingConfirmation = "awaiting_confirmation"
	ConvStateThinking             = "thinking"
)

// AIPendingAction statuses.
const (
	PendingStatusPending  = "pending_v2"
	PendingStatusLegacy   = "legacy_pending"
	PendingStatusApplied  = "applied"
	PendingStatusRejected = "rejected"
)

// Message roles (mirrors Anthropic API).
const (
	RoleUser      = "user"
	RoleAssistant = "assistant"
)

type AIConversation struct {
	ID        int64
	Title     string
	State     string
	CreatedAt time.Time
	UpdatedAt time.Time
}

type AIMessage struct {
	ID             int64
	ConversationID int64
	Role           string
	Content        json.RawMessage // array of Anthropic content blocks
	CreatedAt      time.Time
}

type AIPendingAction struct {
	ID             int64
	ConversationID int64
	MessageID      int64
	ToolUseID      string
	ToolName       string
	ToolInput      json.RawMessage
	Status         string
	Result         json.RawMessage
	CreatedAt      time.Time
	ResolvedAt     *time.Time
}

// ---------------------------------------------------------------------------

type AIConversationRepo struct{ pool *pgxpool.Pool }

func NewAIConversationRepo(pool *pgxpool.Pool) *AIConversationRepo {
	return &AIConversationRepo{pool: pool}
}

func (r *AIConversationRepo) Create(ctx context.Context, title string) (int64, error) {
	var id int64
	err := r.pool.QueryRow(ctx, `
		INSERT INTO ai_conversation (title) VALUES ($1) RETURNING id`, title).Scan(&id)
	return id, err
}

func (r *AIConversationRepo) Get(ctx context.Context, id int64) (*AIConversation, error) {
	row := r.pool.QueryRow(ctx, `
		SELECT id, title, CASE WHEN upgrade_hold THEN 'reconciliation_required' ELSE state END, created_at, updated_at
		FROM ai_conversation WHERE id = $1`, id)
	var c AIConversation
	if err := row.Scan(&c.ID, &c.Title, &c.State, &c.CreatedAt, &c.UpdatedAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &c, nil
}

func (r *AIConversationRepo) List(ctx context.Context, limit int) ([]AIConversation, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT id, title, CASE WHEN upgrade_hold THEN 'reconciliation_required' ELSE state END, created_at, updated_at
		FROM ai_conversation ORDER BY updated_at DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AIConversation
	for rows.Next() {
		var c AIConversation
		if err := rows.Scan(&c.ID, &c.Title, &c.State, &c.CreatedAt, &c.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (r *AIConversationRepo) Touch(ctx context.Context, id int64) error {
	_, err := r.pool.Exec(ctx, `UPDATE ai_conversation SET updated_at = NOW() WHERE id = $1`, id)
	return err
}

func (r *AIConversationRepo) SetState(ctx context.Context, id int64, state string) error {
	_, err := r.pool.Exec(ctx, `UPDATE ai_conversation SET state = $2, updated_at = NOW() WHERE id = $1`, id, state)
	return err
}

func (r *AIConversationRepo) SetTitle(ctx context.Context, id int64, title string) error {
	_, err := r.pool.Exec(ctx, `UPDATE ai_conversation SET title = $2, updated_at = NOW() WHERE id = $1`, id, title)
	return err
}

func (r *AIConversationRepo) Delete(ctx context.Context, id int64) error {
	_, err := r.pool.Exec(ctx, `DELETE FROM ai_conversation WHERE id = $1`, id)
	return err
}

// DeleteOlderThan removes conversations whose updated_at is older than the cutoff.
// Returns the number of conversations deleted.
func (r *AIConversationRepo) DeleteOlderThan(ctx context.Context, age time.Duration) (int64, error) {
	cmd, err := r.pool.Exec(ctx, `
		DELETE FROM ai_conversation WHERE updated_at < NOW() - $1::interval`, age)
	if err != nil {
		return 0, err
	}
	return cmd.RowsAffected(), nil
}

// ---------------------------------------------------------------------------

type AIMessageRepo struct{ pool *pgxpool.Pool }

func NewAIMessageRepo(pool *pgxpool.Pool) *AIMessageRepo { return &AIMessageRepo{pool: pool} }

func (r *AIMessageRepo) Insert(ctx context.Context, m *AIMessage) (int64, error) {
	if len(m.Content) == 0 {
		m.Content = json.RawMessage(`[]`)
	}
	var id int64
	err := r.pool.QueryRow(ctx, `
		INSERT INTO ai_message (conversation_id, role, content_jsonb)
		VALUES ($1, $2, $3) RETURNING id`,
		m.ConversationID, m.Role, m.Content).Scan(&id)
	return id, err
}

func (r *AIMessageRepo) ListByConversation(ctx context.Context, convID int64) ([]AIMessage, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT id, conversation_id, role, content_jsonb, created_at
		FROM ai_message WHERE conversation_id = $1 ORDER BY created_at, id`, convID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AIMessage
	for rows.Next() {
		var m AIMessage
		if err := rows.Scan(&m.ID, &m.ConversationID, &m.Role, &m.Content, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------------------

type AIPendingActionRepo struct{ pool *pgxpool.Pool }

func NewAIPendingActionRepo(pool *pgxpool.Pool) *AIPendingActionRepo {
	return &AIPendingActionRepo{pool: pool}
}

func (r *AIPendingActionRepo) Insert(ctx context.Context, p *AIPendingAction) (int64, error) {
	if len(p.ToolInput) == 0 {
		p.ToolInput = json.RawMessage(`{}`)
	}
	var id int64
	err := r.pool.QueryRow(ctx, `
		INSERT INTO ai_pending_action (conversation_id, message_id, tool_use_id, tool_name, tool_input_jsonb, status)
		VALUES ($1, $2, $3, $4, $5, 'pending_v2') RETURNING id`,
		p.ConversationID, p.MessageID, p.ToolUseID, p.ToolName, p.ToolInput).Scan(&id)
	return id, err
}

// InsertResolved is for read tools that we executed eagerly during a turn that
// also staged writes. Their results need to ride alongside the writes when we
// finally call back to Anthropic.
func (r *AIPendingActionRepo) InsertResolved(ctx context.Context, p *AIPendingAction, status string, result json.RawMessage) (int64, error) {
	if len(p.ToolInput) == 0 {
		p.ToolInput = json.RawMessage(`{}`)
	}
	if len(result) == 0 {
		result = json.RawMessage(`null`)
	}
	var id int64
	err := r.pool.QueryRow(ctx, `
		INSERT INTO ai_pending_action (conversation_id, message_id, tool_use_id, tool_name, tool_input_jsonb,
		                               status, result_jsonb, resolved_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NOW()) RETURNING id`,
		p.ConversationID, p.MessageID, p.ToolUseID, p.ToolName, p.ToolInput, status, result).Scan(&id)
	return id, err
}

func (r *AIPendingActionRepo) Get(ctx context.Context, id int64) (*AIPendingAction, error) {
	row := r.pool.QueryRow(ctx, `
		SELECT id, conversation_id, message_id, tool_use_id, tool_name, tool_input_jsonb,
		       status, result_jsonb, created_at, resolved_at
		FROM ai_pending_action WHERE id = $1`, id)
	return scanPendingAction(row)
}

func (r *AIPendingActionRepo) ListPendingByConversation(ctx context.Context, convID int64) ([]AIPendingAction, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT id, conversation_id, message_id, tool_use_id, tool_name, tool_input_jsonb,
		       status, result_jsonb, created_at, resolved_at
		FROM ai_pending_action
		WHERE conversation_id = $1 AND status = 'pending_v2'
          AND NOT EXISTS (SELECT FROM ai_conversation WHERE id=$1 AND upgrade_hold)
		ORDER BY created_at, id`, convID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectPendingActions(rows)
}

// ListForMessage returns every pending action attached to a particular assistant
// message (regardless of status). Used to assemble tool_results once they're all
// resolved.
func (r *AIPendingActionRepo) ListForMessage(ctx context.Context, messageID int64) ([]AIPendingAction, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT id, conversation_id, message_id, tool_use_id, tool_name, tool_input_jsonb,
		       status, result_jsonb, created_at, resolved_at
		FROM ai_pending_action
		WHERE message_id = $1
		ORDER BY created_at, id`, messageID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectPendingActions(rows)
}

// Claim moves a pending action to status in one statement and reports
// whether this caller won it. The check and the write have to be a single
// UPDATE: checking Status after a Get lets two concurrent Applies both see
// "pending" and both execute the write against Google.
func (r *AIPendingActionRepo) Claim(ctx context.Context, id int64, status string) (bool, error) {
	tag, err := r.pool.Exec(ctx, `
		UPDATE ai_pending_action SET status = $2, resolved_at = NOW()
		WHERE id = $1 AND status = 'pending_v2' AND result_jsonb IS NULL
          AND NOT EXISTS (SELECT FROM ai_conversation c WHERE c.id=ai_pending_action.conversation_id AND c.upgrade_hold)`, id, status)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

func lockAssistantMessage(ctx context.Context, tx pgx.Tx, msgID, convID int64) (json.RawMessage, error) {
	var content json.RawMessage
	err := tx.QueryRow(ctx, `
        SELECT content_jsonb FROM ai_message
        WHERE id = $1 AND conversation_id = $2 AND role = 'assistant'
        FOR UPDATE`, msgID, convID).Scan(&content)
	return content, err
}

// Legacy staging could stop between inserts. Compare the exact set rather
// than its size or order: completed reads are staged after the writes.
func coversToolCalls(content json.RawMessage, actions []AIPendingAction) bool {
	var blocks []map[string]json.RawMessage
	if len(actions) == 0 || json.Unmarshal(content, &blocks) != nil {
		return false
	}
	expected := make(map[string]bool, len(actions))
	for _, block := range blocks {
		var kind, id string
		if json.Unmarshal(block["type"], &kind) != nil || strings.TrimSpace(kind) == "" {
			return false
		}
		if kind != "tool_use" {
			continue
		}
		if json.Unmarshal(block["id"], &id) != nil || strings.TrimSpace(id) == "" || expected[id] {
			return false
		}
		expected[id] = true
	}
	for _, action := range actions {
		if !expected[action.ToolUseID] {
			return false
		}
		delete(expected, action.ToolUseID)
	}
	return len(expected) == 0
}

// StageTurn publishes the entire sibling set and the confirmation state
// atomically. An early click cannot observe only the first action.
func (r *AIPendingActionRepo) StageTurn(ctx context.Context, convID, msgID int64, actions []AIPendingAction) error {
	return pgx.BeginTxFunc(ctx, r.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		assistant, err := lockAssistantMessage(ctx, tx, msgID, convID)
		if err != nil {
			return err
		}
		if !coversToolCalls(assistant, actions) {
			return errors.New("staged actions do not match assistant tool calls")
		}
		var existing bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM ai_pending_action WHERE message_id=$1)`, msgID).Scan(&existing); err != nil {
			return err
		}
		if existing {
			return errors.New("turn already staged")
		}

		hasPending := false
		for _, a := range actions {
			if len(a.ToolInput) == 0 {
				a.ToolInput = json.RawMessage(`{}`)
			}
			if a.Status == PendingStatusPending && a.Result == nil {
				hasPending = true
			} else if a.Status != PendingStatusApplied || len(a.Result) == 0 {
				return errors.New("invalid staged action")
			}
			if _, err := tx.Exec(ctx, `
                INSERT INTO ai_pending_action
                    (conversation_id, message_id, tool_use_id, tool_name, tool_input_jsonb, status, result_jsonb, resolved_at)
                VALUES ($1, $2, $3, $4, $5, $6, $7, CASE WHEN $6 = 'applied' THEN NOW() END)`,
				convID, msgID, a.ToolUseID, a.ToolName, a.ToolInput, a.Status, a.Result); err != nil {
				return err
			}
		}
		if !hasPending {
			return errors.New("missing pending action")
		}
		_, err = tx.Exec(ctx, `UPDATE ai_conversation SET state=$2,updated_at=NOW() WHERE id=$1`, convID, ConvStateAwaitingConfirmation)
		return err
	})
}

// DecodeToolResult is shared by storage and message assembly. A missing,
// null or mistyped field cannot establish the outcome of a tool call.
func DecodeToolResult(raw json.RawMessage) (string, bool, bool) {
	var fields map[string]json.RawMessage
	var content *string
	var failed *bool
	if json.Unmarshal(raw, &fields) != nil ||
		json.Unmarshal(fields["content"], &content) != nil || content == nil ||
		json.Unmarshal(fields["is_error"], &failed) != nil || failed == nil {
		return "", false, false
	}
	return *content, *failed, true
}

// ErrLegacyResult means this result committed but the complete set of
// tool results cannot be established. Never synthesize missing outcomes.
var ErrLegacyResult = errors.New("result recorded. The turn has incomplete or inconsistent actions. Please reconcile it before continuing")

// RetryFinalize covers transient persistence failures only. A retry must
// still pass the original claim and SQL NULL guards, even after a lost ACK.
func RetryFinalize(err error) bool {
	var e *pgconn.PgError
	if errors.As(err, &e) {
		switch e.Code {
		case "57014", "40001", "40P01", "55P03":
			return true
		}
		return false
	}
	return pgconn.SafeToRetry(err) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

// Finalize stores one claimed result. An applied/rejected claim with SQL NULL
// result is still in progress. Serialize sibling finalizers on their assistant
// message, then use a fresh READ COMMITTED snapshot for the sibling query.
// No external tool or provider I/O occurs under the lock.
func (r *AIPendingActionRepo) Finalize(ctx context.Context, action *AIPendingAction, status string, result json.RawMessage, assemble func([]AIPendingAction) (json.RawMessage, error)) (bool, error) {
	if _, _, valid := DecodeToolResult(result); !valid || (status != PendingStatusApplied && status != PendingStatusRejected) {
		return false, errors.New("invalid action result")
	}
	var replyID int64
	var reply json.RawMessage
	ready, legacy := false, false
	err := pgx.BeginTxFunc(ctx, r.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		assistant, err := lockAssistantMessage(ctx, tx, action.MessageID, action.ConversationID)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
            UPDATE ai_pending_action SET result_jsonb = $5, resolved_at = NOW()
            WHERE id = $1 AND conversation_id = $2 AND message_id = $3 AND status = $4
              AND result_jsonb IS NULL AND jsonb_typeof($5::jsonb) = 'object'
              AND NOT EXISTS (SELECT FROM ai_conversation WHERE id=$2 AND upgrade_hold)
              AND tool_use_id=$6 AND tool_name=$7 AND tool_input_jsonb=$8::jsonb`,
			action.ID, action.ConversationID, action.MessageID, status, result,
			action.ToolUseID, action.ToolName, action.ToolInput)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return errors.New("action not claimed or already finalized")
		}
		rows, err := tx.Query(ctx, `
            SELECT id, conversation_id, message_id, tool_use_id, tool_name, tool_input_jsonb,
                   status, result_jsonb, created_at, resolved_at
            FROM ai_pending_action WHERE message_id = $1 ORDER BY created_at, id`, action.MessageID)
		if err != nil {
			return err
		}
		siblings, err := collectPendingActions(rows)
		if err != nil {
			return err
		}
		// Commit the confirmed outcome even when the turn cannot continue.
		legacy = !coversToolCalls(assistant, siblings)
		waiting := false
		for _, s := range siblings {
			if s.ConversationID != action.ConversationID {
				legacy = true
			}
			if len(s.Result) > 0 {
				// Preserve this worker's known outcome, but never build a
				// partial combined message or replace an unreadable sibling.
				if _, _, ok := DecodeToolResult(s.Result); !ok {
					legacy = true
				}
			}
			if s.Status == PendingStatusPending || len(s.Result) == 0 {
				waiting = true
				continue
			}
			if s.Status != PendingStatusApplied && s.Status != PendingStatusRejected {
				legacy = true
			}
		}
		if waiting || legacy {
			return nil
		}
		content, err := assemble(siblings)
		if err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO ai_message(conversation_id,role,content_jsonb)
            VALUES($1,$2,$3) RETURNING id`, action.ConversationID, RoleUser, content).Scan(&replyID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE ai_conversation SET state=$2, updated_at=NOW() WHERE id=$1`, action.ConversationID, ConvStateThinking); err != nil {
			return err
		}
		reply = content
		ready = true
		return nil
	})
	if err != nil && ready {
		// Preserve the existing single CAS persistence retry for explicit
		// transaction aborts. pgconn.SafeToRetry can also describe a
		// closed connection *after* COMMIT, so require proof in that case.
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) {
			return false, err
		}
		// Only this worker knows the ID returned before COMMIT and has yet
		// to dispatch its continuation. Never infer ownership from a later
		// retry, another sibling's result or the thinking state alone.
		verify, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		var confirmed bool
		readErr := r.pool.QueryRow(verify, `
           SELECT EXISTS (
             SELECT 1 FROM ai_message m
             JOIN ai_conversation c ON c.id=m.conversation_id
             JOIN ai_pending_action a ON a.conversation_id=c.id
             WHERE m.id=$1 AND c.id=$2 AND m.role=$3 AND m.content_jsonb=$4::jsonb
               AND c.state=$5 AND c.updated_at=m.created_at
               AND a.id=$6 AND a.message_id=$7 AND a.status=$8
               AND a.result_jsonb=$9::jsonb AND a.resolved_at=m.created_at
               AND a.tool_use_id=$10 AND a.tool_name=$11 AND a.tool_input_jsonb=$12::jsonb
               AND NOT EXISTS (
                 SELECT 1 FROM ai_message other WHERE other.conversation_id=c.id
                 AND (other.id>m.id OR (other.created_at,other.id)>(m.created_at,m.id))
               )
           )`, replyID, action.ConversationID, RoleUser, reply, ConvStateThinking,
			action.ID, action.MessageID, status, result, action.ToolUseID, action.ToolName, action.ToolInput).Scan(&confirmed)
		if readErr != nil || !confirmed {
			return false, errors.New("cannot confirm ownership of the committed reply")
		}
		return true, nil
	}
	if err == nil && legacy {
		return false, ErrLegacyResult
	}
	return ready && err == nil, err
}

func collectPendingActions(rows pgx.Rows) ([]AIPendingAction, error) {
	var out []AIPendingAction
	for rows.Next() {
		p, err := scanPendingAction(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

func scanPendingAction(row rowScanner) (*AIPendingAction, error) {
	var p AIPendingAction
	if err := row.Scan(&p.ID, &p.ConversationID, &p.MessageID, &p.ToolUseID, &p.ToolName,
		&p.ToolInput, &p.Status, &p.Result, &p.CreatedAt, &p.ResolvedAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &p, nil
}
