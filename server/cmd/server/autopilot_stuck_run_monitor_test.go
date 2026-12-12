package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/inbox"
	dbfx "github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func stuckRunMonitorTestConfig() stuckRunMonitorConfig {
	return stuckRunMonitorConfig{Interval: time.Hour, StuckAfter: 6 * time.Hour, MinStuck: 1}
}

// seedStuckAutopilotRun inserts one autopilot_run row and returns its id.
// issueID is nil for a run_only run (issue_id stays NULL).
func seedStuckAutopilotRun(t *testing.T, autopilotID pgtype.UUID, status string, triggeredAt time.Time, issueID *pgtype.UUID) pgtype.UUID {
	t.Helper()
	ctx := context.Background()
	var issueIDArg any
	if issueID != nil {
		issueIDArg = *issueID
	}
	var runID pgtype.UUID
	if err := testPool.QueryRow(ctx, `
		INSERT INTO autopilot_run (autopilot_id, source, status, created_at, triggered_at, issue_id)
		VALUES ($1, 'schedule', $2, $3, $3, $4)
		RETURNING id
	`, autopilotID, status, triggeredAt, issueIDArg).Scan(&runID); err != nil {
		t.Fatalf("seed autopilot_run: %v", err)
	}
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM autopilot_run WHERE id = $1`, runID)
	})
	return runID
}

// seedTaskLinkedToRun inserts an agent_task_queue row linked to runID via
// autopilot_run_id, the same link SelectAutopilotsWithStuckRuns checks.
// runtime_id is required by agent_task_queue_active_requires_runtime for any
// row with no completed_at, so this always carries the fixture agent's own
// runtime.
func seedTaskLinkedToRun(t *testing.T, agentID pgtype.UUID, status string, runID pgtype.UUID) {
	t.Helper()
	ctx := context.Background()
	var runtimeID pgtype.UUID
	if err := testPool.QueryRow(ctx, `SELECT runtime_id FROM agent WHERE id = $1`, agentID).Scan(&runtimeID); err != nil {
		t.Fatalf("load fixture agent runtime: %v", err)
	}
	var taskID pgtype.UUID
	if err := testPool.QueryRow(ctx, `
		INSERT INTO agent_task_queue (agent_id, issue_id, status, autopilot_run_id, runtime_id)
		VALUES ($1, NULL, $2, $3, $4)
		RETURNING id
	`, agentID, status, runID, runtimeID).Scan(&taskID); err != nil {
		t.Fatalf("seed agent_task_queue: %v", err)
	}
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE id = $1`, taskID)
	})
}

func countOpenAutopilotStuckIssues(t *testing.T, autopilotID pgtype.UUID, title string) int {
	t.Helper()
	var count int
	if err := testPool.QueryRow(context.Background(), `
		SELECT count(*) FROM issue
		WHERE origin_type = 'autopilot' AND origin_id = $1 AND title = $2
		  AND status NOT IN ('done', 'cancelled')
	`, autopilotID, title).Scan(&count); err != nil {
		t.Fatalf("count open autopilot stuck issues: %v", err)
	}
	return count
}

func TestAutopilotStuckRunMonitor_CancelledDispatchTaskFilesOneIssue(t *testing.T) {
	queries := db.New(testPool)
	bus := events.New()
	cfg := stuckRunMonitorTestConfig()

	agentID := pickFixtureAgent(t)
	ap := seedAutopilot(t, queries, "Stuck monitor: cancelled dispatch", "member", parseUUID(testUserID), agentID)
	cleanupAutopilotFailureIssues(t, ap.ID)

	old := time.Now().Add(-7 * time.Hour)
	runID := seedStuckAutopilotRun(t, ap.ID, "issue_created", old, nil)
	seedTaskLinkedToRun(t, agentID, "cancelled", runID)

	tickAutopilotStuckRunMonitor(context.Background(), queries, testPool, bus, cfg)

	title := "Autopilot stuck: " + ap.Title
	if got := countOpenAutopilotStuckIssues(t, ap.ID, title); got != 1 {
		t.Fatalf("expected exactly 1 open issue, got %d", got)
	}
	if got := reloadAutopilotStatus(t, queries, ap.ID); got != "active" {
		t.Fatalf("stuck-run monitor must never pause: expected active, got %q", got)
	}
}

func TestAutopilotStuckRunMonitor_LiveTaskNoOp(t *testing.T) {
	queries := db.New(testPool)
	bus := events.New()
	cfg := stuckRunMonitorTestConfig()

	agentID := pickFixtureAgent(t)
	ap := seedAutopilot(t, queries, "Stuck monitor: live task", "member", parseUUID(testUserID), agentID)
	cleanupAutopilotFailureIssues(t, ap.ID)

	old := time.Now().Add(-7 * time.Hour)
	runID := seedStuckAutopilotRun(t, ap.ID, "issue_created", old, nil)
	seedTaskLinkedToRun(t, agentID, "queued", runID)

	tickAutopilotStuckRunMonitor(context.Background(), queries, testPool, bus, cfg)

	title := "Autopilot stuck: " + ap.Title
	if got := countOpenAutopilotStuckIssues(t, ap.ID, title); got != 0 {
		t.Fatalf("expected no issue while a task is still live, got %d", got)
	}
}

func TestAutopilotStuckRunMonitor_YoungerThanStuckAfterNoOp(t *testing.T) {
	queries := db.New(testPool)
	bus := events.New()
	cfg := stuckRunMonitorTestConfig()

	agentID := pickFixtureAgent(t)
	ap := seedAutopilot(t, queries, "Stuck monitor: too young", "member", parseUUID(testUserID), agentID)
	cleanupAutopilotFailureIssues(t, ap.ID)

	recent := time.Now().Add(-time.Hour)
	runID := seedStuckAutopilotRun(t, ap.ID, "issue_created", recent, nil)
	seedTaskLinkedToRun(t, agentID, "cancelled", runID)

	tickAutopilotStuckRunMonitor(context.Background(), queries, testPool, bus, cfg)

	title := "Autopilot stuck: " + ap.Title
	if got := countOpenAutopilotStuckIssues(t, ap.ID, title); got != 0 {
		t.Fatalf("expected no issue below stuck_after, got %d", got)
	}
}

func TestAutopilotStuckRunMonitor_TerminalStatusesNoOp(t *testing.T) {
	queries := db.New(testPool)
	bus := events.New()
	cfg := stuckRunMonitorTestConfig()

	agentID := pickFixtureAgent(t)
	ap := seedAutopilot(t, queries, "Stuck monitor: terminal statuses", "member", parseUUID(testUserID), agentID)
	cleanupAutopilotFailureIssues(t, ap.ID)

	old := time.Now().Add(-7 * time.Hour)
	seedStuckAutopilotRun(t, ap.ID, "completed", old, nil)
	seedStuckAutopilotRun(t, ap.ID, "skipped", old, nil)

	tickAutopilotStuckRunMonitor(context.Background(), queries, testPool, bus, cfg)

	title := "Autopilot stuck: " + ap.Title
	if got := countOpenAutopilotStuckIssues(t, ap.ID, title); got != 0 {
		t.Fatalf("expected no issue for completed/skipped runs, got %d", got)
	}
}

func TestAutopilotStuckRunMonitor_RunOnlyModeFilesOneIssue(t *testing.T) {
	queries := db.New(testPool)
	bus := events.New()
	cfg := stuckRunMonitorTestConfig()

	agentID := pickFixtureAgent(t)
	ap := seedAutopilot(t, queries, "Stuck monitor: run_only", "member", parseUUID(testUserID), agentID)
	cleanupAutopilotFailureIssues(t, ap.ID)

	old := time.Now().Add(-7 * time.Hour)
	// run_only: issue_id stays NULL, link is autopilot_run_id only.
	runID := seedStuckAutopilotRun(t, ap.ID, "running", old, nil)
	seedTaskLinkedToRun(t, agentID, "cancelled", runID)

	tickAutopilotStuckRunMonitor(context.Background(), queries, testPool, bus, cfg)

	title := "Autopilot stuck: " + ap.Title
	if got := countOpenAutopilotStuckIssues(t, ap.ID, title); got != 1 {
		t.Fatalf("expected the run_only stuck run to be caught (issue_id IS NULL is not an obstacle), got %d", got)
	}
}

func TestAutopilotStuckRunMonitor_SecondTickWhileCardOpenDoesNotDuplicate(t *testing.T) {
	queries := db.New(testPool)
	bus := events.New()
	cfg := stuckRunMonitorTestConfig()

	agentID := pickFixtureAgent(t)
	ap := seedAutopilot(t, queries, "Stuck monitor: dedupe", "member", parseUUID(testUserID), agentID)
	cleanupAutopilotFailureIssues(t, ap.ID)

	old := time.Now().Add(-7 * time.Hour)
	runID := seedStuckAutopilotRun(t, ap.ID, "issue_created", old, nil)
	seedTaskLinkedToRun(t, agentID, "cancelled", runID)

	tickAutopilotStuckRunMonitor(context.Background(), queries, testPool, bus, cfg)
	tickAutopilotStuckRunMonitor(context.Background(), queries, testPool, bus, cfg)

	title := "Autopilot stuck: " + ap.Title
	if got := countOpenAutopilotStuckIssues(t, ap.ID, title); got != 1 {
		t.Fatalf("expected the second sweep to dedupe against the open card, got %d issues", got)
	}

	// Close the card; the autopilot is still stuck, so the next sweep must
	// file a fresh card rather than staying quiet forever.
	if _, err := testPool.Exec(context.Background(),
		`UPDATE issue SET status = 'done' WHERE origin_type = 'autopilot' AND origin_id = $1 AND title = $2`,
		ap.ID, title,
	); err != nil {
		t.Fatalf("close first card: %v", err)
	}

	tickAutopilotStuckRunMonitor(context.Background(), queries, testPool, bus, cfg)

	var total int
	if err := testPool.QueryRow(context.Background(), `
		SELECT count(*) FROM issue WHERE origin_type = 'autopilot' AND origin_id = $1 AND title = $2
	`, ap.ID, title).Scan(&total); err != nil {
		t.Fatalf("count all autopilot stuck issues: %v", err)
	}
	if total != 2 {
		t.Fatalf("expected a second card after the first closed, got %d total", total)
	}
	if got := countOpenAutopilotStuckIssues(t, ap.ID, title); got != 1 {
		t.Fatalf("expected exactly 1 OPEN card after the reopen, got %d", got)
	}
}

func TestAutopilotStuckRunMonitor_PausedAutopilotNoOp(t *testing.T) {
	queries := db.New(testPool)
	bus := events.New()
	cfg := stuckRunMonitorTestConfig()

	agentID := pickFixtureAgent(t)
	ap := seedAutopilot(t, queries, "Stuck monitor: paused", "member", parseUUID(testUserID), agentID)
	cleanupAutopilotFailureIssues(t, ap.ID)

	if _, err := testPool.Exec(context.Background(), `UPDATE autopilot SET status = 'paused' WHERE id = $1`, ap.ID); err != nil {
		t.Fatalf("pause autopilot: %v", err)
	}

	old := time.Now().Add(-7 * time.Hour)
	runID := seedStuckAutopilotRun(t, ap.ID, "issue_created", old, nil)
	seedTaskLinkedToRun(t, agentID, "cancelled", runID)

	tickAutopilotStuckRunMonitor(context.Background(), queries, testPool, bus, cfg)

	title := "Autopilot stuck: " + ap.Title
	if got := countOpenAutopilotStuckIssues(t, ap.ID, title); got != 0 {
		t.Fatalf("expected no issue for a paused autopilot, got %d", got)
	}
}

// TestAutopilotStuckRunMonitor_SquadAssigneeAndMemberCreatorSkipsWithoutPanic
// covers the known resolveMonitorIssueCreator scope gap inherited from #24
// (autopilot_monitor_issue.go): a squad-assigned autopilot created by a
// member resolves to neither an agent assignee nor an agent creator, since
// no agent identity is available without resolving the squad leader. That is
// a deliberate skip, not a crash. assignee_type can only be 'agent' or
// 'squad' at the DB level (autopilot_assignee_type_check) — 'member' is not
// a valid autopilot assignee at all, so this is the actual scope gap rather
// than the plan's "member assignee" phrasing taken literally.
func TestAutopilotStuckRunMonitor_SquadAssigneeAndMemberCreatorSkipsWithoutPanic(t *testing.T) {
	queries := db.New(testPool)
	bus := events.New()
	cfg := stuckRunMonitorTestConfig()

	fixture := dbfx.New(testPool, testWorkspaceID, testUserID)
	agentID := pickFixtureAgent(t)
	squadID := fixture.Squad(t, "Stuck monitor squad", util.UUIDToString(agentID))

	ap, err := queries.CreateAutopilot(context.Background(), db.CreateAutopilotParams{
		WorkspaceID:   parseUUID(testWorkspaceID),
		Title:         "Stuck monitor: squad assignee, member creator",
		AssigneeType:  "squad",
		AssigneeID:    parseUUID(squadID),
		Status:        "active",
		ExecutionMode: "run_only",
		CreatedByType: "member",
		CreatedByID:   parseUUID(testUserID),
	})
	if err != nil {
		t.Fatalf("CreateAutopilot: %v", err)
	}
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM autopilot WHERE id = $1`, ap.ID)
	})
	cleanupAutopilotFailureIssues(t, ap.ID)

	old := time.Now().Add(-7 * time.Hour)
	runID := seedStuckAutopilotRun(t, ap.ID, "running", old, nil)
	seedTaskLinkedToRun(t, agentID, "cancelled", runID)

	// Must not panic, and must file nothing: neither the assignee (squad, not
	// agent) nor the creator (member) resolves to an agent identity to
	// attribute the card to.
	tickAutopilotStuckRunMonitor(context.Background(), queries, testPool, bus, cfg)

	title := "Autopilot stuck: " + ap.Title
	if got := countOpenAutopilotStuckIssues(t, ap.ID, title); got != 0 {
		t.Fatalf("expected no issue when neither assignee nor creator resolves to an agent, got %d", got)
	}
}

func TestAutopilotStuckRunMonitor_IntervalDisabledFilesNothing(t *testing.T) {
	queries := db.New(testPool)
	bus := events.New()
	cfg := stuckRunMonitorConfig{Interval: 0}

	agentID := pickFixtureAgent(t)
	ap := seedAutopilot(t, queries, "Stuck monitor: disabled", "member", parseUUID(testUserID), agentID)
	cleanupAutopilotFailureIssues(t, ap.ID)

	old := time.Now().Add(-7 * time.Hour)
	runID := seedStuckAutopilotRun(t, ap.ID, "issue_created", old, nil)
	seedTaskLinkedToRun(t, agentID, "cancelled", runID)

	done := make(chan struct{})
	go func() {
		runAutopilotStuckRunMonitor(context.Background(), queries, testPool, bus, cfg)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("runAutopilotStuckRunMonitor did not return immediately for Interval <= 0")
	}

	title := "Autopilot stuck: " + ap.Title
	if got := countOpenAutopilotStuckIssues(t, ap.ID, title); got != 0 {
		t.Fatalf("expected no issue filed when disabled, got %d", got)
	}
}

// TestAutopilotNotificationTypesRegistered pins IPS-1471's own fix: both
// notification types this card's monitors write must be registered, or
// inbox.Deliver silently refuses them (the defect this PR found in #24).
func TestAutopilotNotificationTypesRegistered(t *testing.T) {
	for _, notifType := range []string{"autopilot_failing", "autopilot_stuck"} {
		if _, ok := inbox.Group(notifType); !ok {
			t.Errorf("inbox type %q is not registered in typeGroups; inbox.Deliver will refuse it", notifType)
		}
	}
}

// TestAutopilotStuckRunMonitor_IssueFields checks the filed card's fields and
// description content, mirroring TestAutopilotStallMonitor_IssueFields. It
// also pins that the notification write is best-effort: commit 1 registers
// both types this card writes, so the inbox write here succeeds, but the
// card itself does not depend on that write succeeding (createAutopilotMonitorIssue
// runs before emitAutopilotMonitorNotification and the latter's errors are
// only logged).
func TestAutopilotStuckRunMonitor_IssueFields(t *testing.T) {
	queries := db.New(testPool)
	bus := events.New()
	cfg := stuckRunMonitorTestConfig()

	agentID := pickFixtureAgent(t)
	ap := seedAutopilot(t, queries, "Stuck monitor: field check", "member", parseUUID(testUserID), agentID)
	cleanupAutopilotFailureIssues(t, ap.ID)

	old := time.Now().Add(-7 * time.Hour)
	runID := seedStuckAutopilotRun(t, ap.ID, "issue_created", old, nil)
	seedTaskLinkedToRun(t, agentID, "cancelled", runID)

	tickAutopilotStuckRunMonitor(context.Background(), queries, testPool, bus, cfg)

	title := "Autopilot stuck: " + ap.Title
	var (
		id          pgtype.UUID
		status      string
		priority    string
		originType  pgtype.Text
		originID    pgtype.UUID
		description pgtype.Text
	)
	if err := testPool.QueryRow(context.Background(), `
		SELECT id, status, priority, origin_type, origin_id, description
		FROM issue WHERE origin_type = 'autopilot' AND origin_id = $1 AND title = $2
	`, ap.ID, title).Scan(&id, &status, &priority, &originType, &originID, &description); err != nil {
		t.Fatalf("load filed issue: %v", err)
	}

	if status != "todo" {
		t.Errorf("status = %q, want todo", status)
	}
	if priority != "high" {
		t.Errorf("priority = %q, want high", priority)
	}
	if !originType.Valid || originType.String != "autopilot" {
		t.Errorf("origin_type = %+v, want autopilot", originType)
	}
	if originID.Bytes != ap.ID.Bytes {
		t.Errorf("origin_id = %+v, want %+v", originID, ap.ID)
	}
	desc := description.String
	if !strings.Contains(desc, ap.Title) {
		t.Errorf("description missing autopilot title: %s", desc)
	}
	if !strings.Contains(desc, util.UUIDToString(ap.ID)) {
		t.Errorf("description missing autopilot UUID: %s", desc)
	}
	if !strings.Contains(desc, util.UUIDToString(runID)) {
		t.Errorf("description missing the stuck run id: %s", desc)
	}
}
