package service

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

// TestSyncRunFromLinkedIssueTask_CancelledDispatchTaskFailsRun is the
// IPS-1471 commit-5 verification test: a create_issue autopilot run whose
// dispatch task ends `cancelled` must fail, not hang in `issue_created`
// forever. SyncRunFromLinkedIssueTask only recognised "completed" and
// "failed" task statuses (autopilot.go), so a cancelled dispatch task
// reached neither branch and the run never settled — invisible to the
// failure-ratio monitor and the IPS-1451 consecutive-failure detector alike,
// since both exclude non-terminal runs.
func TestSyncRunFromLinkedIssueTask_CancelledDispatchTaskFailsRun(t *testing.T) {
	ctx := context.Background()
	pool := sharedTestPool(t)
	q := db.New(pool)
	fx := testutil.New(pool, "", "")

	suffix := time.Now().UnixNano()
	fx.UserID = fx.User(t, "cancelled dispatch reader", fmt.Sprintf("cancelled-dispatch-%d@example.test", suffix))
	fx.WorkspaceID = fx.Workspace(t, "cancelled dispatch", fmt.Sprintf("cancelled-dispatch-%d", suffix))
	fx.Member(t, fx.WorkspaceID, fx.UserID, "owner")
	runtimeID := fx.Runtime(t, "cancelled dispatch runtime")
	agentID := fx.Agent(t, "cancelled dispatch agent", runtimeID)

	ap, err := q.CreateAutopilot(ctx, db.CreateAutopilotParams{
		WorkspaceID:   util.MustParseUUID(fx.WorkspaceID),
		Title:         "Cancelled dispatch test",
		AssigneeType:  "agent",
		AssigneeID:    util.MustParseUUID(agentID),
		Status:        "active",
		ExecutionMode: "create_issue",
		CreatedByType: "agent",
		CreatedByID:   util.MustParseUUID(agentID),
	})
	if err != nil {
		t.Fatalf("CreateAutopilot: %v", err)
	}
	t.Cleanup(func() { pool.Exec(context.Background(), `DELETE FROM autopilot WHERE id = $1`, ap.ID) })

	issueID := fx.Issue(t, "autopilot-created issue", testutil.Cols{
		"creator_type":  "agent",
		"creator_id":    agentID,
		"assignee_type": "agent",
		"assignee_id":   agentID,
		"origin_type":   "autopilot",
		"origin_id":     util.UUIDToString(ap.ID),
	})

	taskID := fx.Task(t, agentID, testutil.Cols{"issue_id": issueID, "runtime_id": runtimeID, "status": "running"})

	run, err := q.CreateAutopilotRun(ctx, db.CreateAutopilotRunParams{
		ID:          dbid.NewV7(),
		AutopilotID: ap.ID,
		Source:      "schedule",
		Status:      "issue_created",
	})
	if err != nil {
		t.Fatalf("CreateAutopilotRun: %v", err)
	}
	t.Cleanup(func() { pool.Exec(context.Background(), `DELETE FROM autopilot_run WHERE id = $1`, run.ID) })

	if _, err := q.UpdateAutopilotRunIssueCreated(ctx, db.UpdateAutopilotRunIssueCreatedParams{
		ID:      run.ID,
		IssueID: util.MustParseUUID(issueID),
	}); err != nil {
		t.Fatalf("UpdateAutopilotRunIssueCreated: %v", err)
	}
	if _, err := q.SetAutopilotRunDispatchTask(ctx, db.SetAutopilotRunDispatchTaskParams{
		ID:     run.ID,
		TaskID: util.MustParseUUID(taskID),
	}); err != nil {
		t.Fatalf("SetAutopilotRunDispatchTask: %v", err)
	}

	// Move the dispatch task to 'cancelled' — the known in-tree cause of the
	// hollow-fire hang.
	if _, err := pool.Exec(ctx, `UPDATE agent_task_queue SET status = 'cancelled', completed_at = now() WHERE id = $1`, taskID); err != nil {
		t.Fatalf("cancel dispatch task: %v", err)
	}
	task, err := q.GetAgentTask(ctx, util.MustParseUUID(taskID))
	if err != nil {
		t.Fatalf("GetAgentTask: %v", err)
	}

	svc := &AutopilotService{Queries: q, Bus: events.New()}
	svc.SyncRunFromLinkedIssueTask(ctx, task)

	reloaded, err := q.GetAutopilotRun(ctx, run.ID)
	if err != nil {
		t.Fatalf("GetAutopilotRun: %v", err)
	}
	if reloaded.Status != "failed" {
		t.Fatalf("run status = %q, want failed (a cancelled dispatch task must fail the run, not leave it hanging in issue_created)", reloaded.Status)
	}
	if !reloaded.FailureReason.Valid || reloaded.FailureReason.String != "dispatch task cancelled" {
		t.Errorf("failure_reason = %+v, want %q", reloaded.FailureReason, "dispatch task cancelled")
	}
}
