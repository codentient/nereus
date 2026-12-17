package runner

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/codentient/nereus/internal/audit"
	"github.com/codentient/nereus/internal/store"
	"github.com/codentient/nereus/internal/tasks"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
)

// toolContext is what the built-in tools need to act on one run: the
// company and agent they act for, the task being worked, and the run they
// record against.
type toolContext struct {
	db        *sql.DB
	tasks     *tasks.Service
	companyID int64
	agentID   int64
	runID     int64
	taskID    int64 // the task being worked on; 0 for a heartbeat with no task
}

// tools builds the v0 built-in toolset: post comment, create subtask,
// request approval, record ledger entry. Side-effecting tools go through
// the domain services (design D7), so every mutation carries its audit
// event.
func (tc *toolContext) tools() ([]tool.Tool, error) {
	postComment, err := functiontool.New(functiontool.Config{
		Name:        "post_comment",
		Description: "Post a comment on the task you are working on, to report progress, findings, or questions.",
	}, func(ctx agent.Context, args postCommentArgs) (postCommentResult, error) {
		return tc.postComment(ctx, args)
	})
	if err != nil {
		return nil, fmt.Errorf("runner: post_comment tool: %w", err)
	}
	createSubtask, err := functiontool.New(functiontool.Config{
		Name:        "create_subtask",
		Description: "Create a subtask under the task you are working on, to break the work into smaller pieces.",
	}, func(ctx agent.Context, args createSubtaskArgs) (createSubtaskResult, error) {
		return tc.createSubtask(ctx, args)
	})
	if err != nil {
		return nil, fmt.Errorf("runner: create_subtask tool: %w", err)
	}
	requestApproval, err := functiontool.New(functiontool.Config{
		Name:        "request_approval",
		Description: "Ask the operator to approve a consequential action. The request waits for a human decision; keep working on other things.",
	}, func(ctx agent.Context, args requestApprovalArgs) (requestApprovalResult, error) {
		return tc.requestApproval(ctx, args)
	})
	if err != nil {
		return nil, fmt.Errorf("runner: request_approval tool: %w", err)
	}
	recordLedger, err := functiontool.New(functiontool.Config{
		Name:        "record_ledger_entry",
		Description: "Record a budget ledger entry for money the task spent or earned, in cents.",
	}, func(ctx agent.Context, args ledgerArgs) (ledgerResult, error) {
		return tc.recordLedger(ctx, args)
	})
	if err != nil {
		return nil, fmt.Errorf("runner: record_ledger_entry tool: %w", err)
	}
	return []tool.Tool{postComment, createSubtask, requestApproval, recordLedger}, nil
}

// postCommentArgs are the arguments of the post_comment tool.
type postCommentArgs struct {
	Body string `json:"body" jsonschema:"the comment body to post on the task"`
}

type postCommentResult struct {
	Status    string `json:"status"`
	CommentID int64  `json:"comment_id"`
}

func (tc *toolContext) postComment(ctx context.Context, args postCommentArgs) (postCommentResult, error) {
	if tc.taskID == 0 {
		return postCommentResult{}, errors.New("post_comment: this wake has no task to comment on")
	}
	c, err := tc.tasks.AddComment(ctx, tc.companyID, tc.taskID, audit.Agent, &tc.agentID, args.Body)
	if err != nil {
		return postCommentResult{}, fmt.Errorf("post_comment: %w", err)
	}
	return postCommentResult{Status: "posted", CommentID: c.ID}, nil
}

// createSubtaskArgs are the arguments of the create_subtask tool.
type createSubtaskArgs struct {
	Title       string `json:"title" jsonschema:"the subtask title"`
	Description string `json:"description,omitempty" jsonschema:"what the subtask must accomplish"`
}

type createSubtaskResult struct {
	Status     string `json:"status"`
	TaskID     int64  `json:"task_id"`
	Unassigned bool   `json:"unassigned"`
}

func (tc *toolContext) createSubtask(ctx context.Context, args createSubtaskArgs) (createSubtaskResult, error) {
	if tc.taskID == 0 {
		return createSubtaskResult{}, errors.New("create_subtask: this wake has no parent task")
	}
	tk, err := tc.tasks.Create(ctx, tc.companyID, &tc.taskID, args.Title, args.Description, audit.Agent, &tc.agentID, nil)
	if err != nil {
		return createSubtaskResult{}, fmt.Errorf("create_subtask: %w", err)
	}
	return createSubtaskResult{Status: "created", TaskID: tk.ID, Unassigned: true}, nil
}

// requestApprovalArgs are the arguments of the request_approval tool.
type requestApprovalArgs struct {
	Question       string `json:"question" jsonschema:"the question for the operator"`
	ProposedAction string `json:"proposed_action,omitempty" jsonschema:"what you propose to do once approved"`
}

type requestApprovalResult struct {
	Status     string `json:"status"`
	ApprovalID int64  `json:"approval_id"`
}

// requestApproval records a pending approval and audits it. The decision
// arrives out-of-band (the operator's approve/deny); resuming the run from
// the decision is the runtime's continuation job.
func (tc *toolContext) requestApproval(ctx context.Context, args requestApprovalArgs) (requestApprovalResult, error) {
	agentID := tc.agentID
	var id int64
	err := store.WithTx(ctx, tc.db, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `
			INSERT INTO approvals (company_id, run_id, question, proposed_action)
			VALUES (?, ?, ?, ?) RETURNING id`,
			tc.companyID, tc.runID, args.Question, args.ProposedAction).Scan(&id)
		if err != nil {
			return fmt.Errorf("request_approval: %w", err)
		}
		payload, err := json.Marshal(map[string]any{
			"approval_id": id, "question": args.Question, "proposed_action": args.ProposedAction,
		})
		if err != nil {
			return fmt.Errorf("request_approval: %w", err)
		}
		return audit.Record(ctx, tx, audit.Event{
			CompanyID:    tc.companyID,
			ActorKind:    audit.Agent,
			ActorAgentID: &agentID,
			EventType:    "approval.requested",
			Payload:      string(payload),
		})
	})
	if err != nil {
		return requestApprovalResult{}, err
	}
	return requestApprovalResult{Status: "pending", ApprovalID: id}, nil
}

// ledgerArgs are the arguments of the record_ledger_entry tool.
type ledgerArgs struct {
	Kind        string `json:"kind" jsonschema:"what the money is for, e.g. 'data purchase'"`
	AmountCents int64  `json:"amount_cents" jsonschema:"the amount in cents; positive is a cost, negative is income"`
	Description string `json:"description" jsonschema:"a one-line description of the entry"`
}

type ledgerResult struct {
	Status      string `json:"status"`
	EntryID     int64  `json:"entry_id"`
	AmountCents int64  `json:"amount_cents"`
}

func (tc *toolContext) recordLedger(ctx context.Context, args ledgerArgs) (ledgerResult, error) {
	if args.AmountCents == 0 {
		return ledgerResult{}, errors.New("record_ledger_entry: amount must not be zero")
	}
	agentID := tc.agentID
	var id int64
	err := store.WithTx(ctx, tc.db, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `
			INSERT INTO ledger_entries (company_id, kind, amount_cents, description)
			VALUES (?, ?, ?, ?) RETURNING id`,
			tc.companyID, args.Kind, args.AmountCents, args.Description).Scan(&id)
		if err != nil {
			return fmt.Errorf("record_ledger_entry: %w", err)
		}
		payload, err := json.Marshal(map[string]any{
			"entry_id": id, "kind": args.Kind,
			"amount_cents": args.AmountCents, "description": args.Description,
		})
		if err != nil {
			return fmt.Errorf("record_ledger_entry: %w", err)
		}
		return audit.Record(ctx, tx, audit.Event{
			CompanyID:    tc.companyID,
			ActorKind:    audit.Agent,
			ActorAgentID: &agentID,
			EventType:    "ledger.entry",
			Payload:      string(payload),
		})
	})
	if err != nil {
		return ledgerResult{}, err
	}
	return ledgerResult{Status: "recorded", EntryID: id, AmountCents: args.AmountCents}, nil
}
