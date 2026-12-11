package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// seedAutopilotRunSequence inserts one autopilot_run per status in
// newestFirstStatuses, newest first, with strictly decreasing created_at so
// row ordering is deterministic regardless of insertion order. A 'failed'
// row gets a fixed failure_reason so description-building tests have
// something to assert on.
func seedAutopilotRunSequence(t *testing.T, autopilotID pgtype.UUID, newestFirstStatuses []string, newest time.Time) {
	t.Helper()
	ctx := context.Background()
	for i, status := range newestFirstStatuses {
		createdAt := newest.Add(-time.Duration(i) * time.Minute)
		reason := pgtype.Text{}
		if status == "failed" {
			reason = pgtype.Text{String: "Failed to authenticate: OAuth session expired and could not be refreshed", Valid: true}
		}
		if _, err := testPool.Exec(ctx, `
			INSERT INTO autopilot_run (autopilot_id, source, status, created_at, triggered_at, completed_at, failure_reason)
			VALUES ($1, 'schedule', $2, $3, $3, $3, $4)
		`, autopilotID, status, createdAt, reason); err != nil {
			t.Fatalf("seed autopilot_run: %v", err)
		}
	}
}

func countOpenAutopilotFailureIssues(t *testing.T, autopilotID pgtype.UUID, title string) int {
	t.Helper()
	var count int
	if err := testPool.QueryRow(context.Background(), `
		SELECT count(*) FROM issue
		WHERE origin_type = 'autopilot' AND origin_id = $1 AND title = $2
		  AND status NOT IN ('done', 'cancelled')
	`, autopilotID, title).Scan(&count); err != nil {
		t.Fatalf("count open autopilot failure issues: %v", err)
	}
	return count
}

func cleanupAutopilotFailureIssues(t *testing.T, autopilotID pgtype.UUID) {
	t.Helper()
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM issue WHERE origin_type = 'autopilot' AND origin_id = $1`, autopilotID)
	})
}

func stallMonitorTestConfig() stallMonitorConfig {
	return stallMonitorConfig{Interval: time.Hour, MinConsecutive: 3}
}

func TestAutopilotStallMonitor_ThreeConsecutiveFailuresFileOneIssue(t *testing.T) {
	queries := db.New(testPool)
	bus := events.New()
	cfg := stallMonitorTestConfig()

	agentID := pickFixtureAgent(t)
	ap := seedAutopilot(t, queries, "Stall monitor: three in a row", "member", parseUUID(testUserID), agentID)
	cleanupAutopilotFailureIssues(t, ap.ID)

	seedAutopilotRunSequence(t, ap.ID, []string{"failed", "failed", "failed", "completed"}, time.Now())

	tickAutopilotStallMonitor(context.Background(), queries, testPool, bus, cfg)

	title := "Autopilot failing: " + ap.Title
	if got := countOpenAutopilotFailureIssues(t, ap.ID, title); got != 1 {
		t.Fatalf("expected exactly 1 open issue, got %d", got)
	}
	if got := reloadAutopilotStatus(t, queries, ap.ID); got != "active" {
		t.Fatalf("stall monitor must never pause: expected active, got %q", got)
	}
	reloaded, err := queries.GetAutopilot(context.Background(), ap.ID)
	if err != nil {
		t.Fatalf("GetAutopilot: %v", err)
	}
	if reloaded.PauseReason.Valid {
		t.Fatalf("expected pause_reason untouched (invalid), got %+v", reloaded.PauseReason)
	}
}

func TestAutopilotStallMonitor_TwoConsecutiveFailuresNoOp(t *testing.T) {
	queries := db.New(testPool)
	bus := events.New()
	cfg := stallMonitorTestConfig()

	agentID := pickFixtureAgent(t)
	ap := seedAutopilot(t, queries, "Stall monitor: only two", "member", parseUUID(testUserID), agentID)
	cleanupAutopilotFailureIssues(t, ap.ID)

	seedAutopilotRunSequence(t, ap.ID, []string{"failed", "failed", "completed"}, time.Now())

	tickAutopilotStallMonitor(context.Background(), queries, testPool, bus, cfg)

	title := "Autopilot failing: " + ap.Title
	if got := countOpenAutopilotFailureIssues(t, ap.ID, title); got != 0 {
		t.Fatalf("expected no issue below min_consecutive, got %d", got)
	}
}

func TestAutopilotStallMonitor_RecoveredStreakNoOp(t *testing.T) {
	queries := db.New(testPool)
	bus := events.New()
	cfg := stallMonitorTestConfig()

	agentID := pickFixtureAgent(t)
	ap := seedAutopilot(t, queries, "Stall monitor: recovered", "member", parseUUID(testUserID), agentID)
	cleanupAutopilotFailureIssues(t, ap.ID)

	// Newest run is 'completed': the streak the three older failures would
	// otherwise form is broken by recovery, so nothing should be filed.
	seedAutopilotRunSequence(t, ap.ID, []string{"completed", "failed", "failed", "failed"}, time.Now())

	tickAutopilotStallMonitor(context.Background(), queries, testPool, bus, cfg)

	title := "Autopilot failing: " + ap.Title
	if got := countOpenAutopilotFailureIssues(t, ap.ID, title); got != 0 {
		t.Fatalf("expected no issue after recovery, got %d", got)
	}
}

func TestAutopilotStallMonitor_SkipDoesNotBreakStreak(t *testing.T) {
	queries := db.New(testPool)
	bus := events.New()
	cfg := stallMonitorTestConfig()

	agentID := pickFixtureAgent(t)
	ap := seedAutopilot(t, queries, "Stall monitor: skip interleaved", "member", parseUUID(testUserID), agentID)
	cleanupAutopilotFailureIssues(t, ap.ID)

	// 'skipped' rows are excluded from the sequence entirely, so this is a
	// streak of 3 failures with two skips folded in that must not break it
	// and must not count toward it.
	seedAutopilotRunSequence(t, ap.ID, []string{"failed", "skipped", "failed", "skipped", "failed", "completed"}, time.Now())

	tickAutopilotStallMonitor(context.Background(), queries, testPool, bus, cfg)

	title := "Autopilot failing: " + ap.Title
	if got := countOpenAutopilotFailureIssues(t, ap.ID, title); got != 1 {
		t.Fatalf("expected the skip-interleaved streak to still trip, got %d open issues", got)
	}
}

func TestAutopilotStallMonitor_SecondTickWhileCardOpenDoesNotDuplicate(t *testing.T) {
	queries := db.New(testPool)
	bus := events.New()
	cfg := stallMonitorTestConfig()

	agentID := pickFixtureAgent(t)
	ap := seedAutopilot(t, queries, "Stall monitor: dedupe", "member", parseUUID(testUserID), agentID)
	cleanupAutopilotFailureIssues(t, ap.ID)

	seedAutopilotRunSequence(t, ap.ID, []string{"failed", "failed", "failed"}, time.Now())

	tickAutopilotStallMonitor(context.Background(), queries, testPool, bus, cfg)
	tickAutopilotStallMonitor(context.Background(), queries, testPool, bus, cfg)

	title := "Autopilot failing: " + ap.Title
	if got := countOpenAutopilotFailureIssues(t, ap.ID, title); got != 1 {
		t.Fatalf("expected the second sweep to dedupe against the open card, got %d issues", got)
	}
}

func TestAutopilotStallMonitor_NewIssueAfterFirstCardClosed(t *testing.T) {
	queries := db.New(testPool)
	bus := events.New()
	cfg := stallMonitorTestConfig()

	agentID := pickFixtureAgent(t)
	ap := seedAutopilot(t, queries, "Stall monitor: reopens after close", "member", parseUUID(testUserID), agentID)
	cleanupAutopilotFailureIssues(t, ap.ID)

	seedAutopilotRunSequence(t, ap.ID, []string{"failed", "failed", "failed"}, time.Now())
	tickAutopilotStallMonitor(context.Background(), queries, testPool, bus, cfg)

	title := "Autopilot failing: " + ap.Title
	if got := countOpenAutopilotFailureIssues(t, ap.ID, title); got != 1 {
		t.Fatalf("expected 1 open issue after first sweep, got %d", got)
	}

	if _, err := testPool.Exec(context.Background(),
		`UPDATE issue SET status = 'done' WHERE origin_type = 'autopilot' AND origin_id = $1 AND title = $2`,
		ap.ID, title,
	); err != nil {
		t.Fatalf("close first card: %v", err)
	}

	// The autopilot is still failing (another, newer failed run lands), so
	// the next sweep must file a fresh card rather than staying quiet.
	seedAutopilotRunSequence(t, ap.ID, []string{"failed"}, time.Now().Add(time.Minute))
	tickAutopilotStallMonitor(context.Background(), queries, testPool, bus, cfg)

	var total int
	if err := testPool.QueryRow(context.Background(), `
		SELECT count(*) FROM issue WHERE origin_type = 'autopilot' AND origin_id = $1 AND title = $2
	`, ap.ID, title).Scan(&total); err != nil {
		t.Fatalf("count all autopilot failure issues: %v", err)
	}
	if total != 2 {
		t.Fatalf("expected a second card to be filed after the first closed, got %d total", total)
	}
	if got := countOpenAutopilotFailureIssues(t, ap.ID, title); got != 1 {
		t.Fatalf("expected exactly 1 OPEN card after the reopen, got %d", got)
	}
}

func TestAutopilotStallMonitor_IssueFields(t *testing.T) {
	queries := db.New(testPool)
	bus := events.New()
	cfg := stallMonitorTestConfig()

	agentID := pickFixtureAgent(t)
	ap := seedAutopilot(t, queries, "Stall monitor: field check", "member", parseUUID(testUserID), agentID)
	cleanupAutopilotFailureIssues(t, ap.ID)

	seedAutopilotRunSequence(t, ap.ID, []string{"failed", "failed", "failed"}, time.Now())

	tickAutopilotStallMonitor(context.Background(), queries, testPool, bus, cfg)

	title := "Autopilot failing: " + ap.Title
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
	if !strings.Contains(desc, "Failed to authenticate: OAuth session expired") {
		t.Errorf("description missing distinct failure_reason: %s", desc)
	}
}
