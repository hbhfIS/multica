package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/issuestatus"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// stuckRunMonitorConfig is the tunable knob set for the autopilot stuck-run
// detector (IPS-1471): fires whose autopilot_run never reaches a terminal
// status and has no live task left to reach one — invisible to both the
// ratio monitor (autopilot_failure_monitor.go) and the consecutive-failure
// detector (autopilot_stall_monitor.go), which both read only
// completed/failed runs.
//
// Setting Interval <= 0 disables the monitor entirely.
type stuckRunMonitorConfig struct {
	Interval     time.Duration
	StuckAfter   time.Duration
	MinStuck     int64
	StartupDelay time.Duration
}

func defaultStuckRunMonitorConfig() stuckRunMonitorConfig {
	return stuckRunMonitorConfig{
		Interval:     30 * time.Minute,
		StuckAfter:   6 * time.Hour,
		MinStuck:     1,
		StartupDelay: 2 * time.Minute,
	}
}

func envStuckRunMonitorConfig() stuckRunMonitorConfig {
	cfg := defaultStuckRunMonitorConfig()
	cfg.Interval = envDurationOrZero("AUTOPILOT_STUCK_RUN_MONITOR_INTERVAL", cfg.Interval)
	// A zero or negative StuckAfter would flag every in-flight run, so this
	// falls back to the default (with a warning) rather than honouring it,
	// unlike the monitor's own Interval, which <= 0 legitimately disables.
	cfg.StuckAfter = envDurationPositive("AUTOPILOT_STUCK_RUN_MONITOR_STUCK_AFTER", cfg.StuckAfter)
	cfg.StartupDelay = envDurationNonNegative("AUTOPILOT_STUCK_RUN_MONITOR_STARTUP_DELAY", cfg.StartupDelay)
	if v, ok := envInt64Positive("AUTOPILOT_STUCK_RUN_MONITOR_MIN_STUCK"); ok {
		cfg.MinStuck = v
	}
	return cfg
}

// runAutopilotStuckRunMonitor periodically looks for active autopilots with
// fires whose run never settled and has no live task left to settle it, and
// files one `todo`/`high` issue per offender (deduped while a card is still
// open).
//
// This monitor NEVER pauses the autopilot and NEVER mutates a run row: a run
// might be stuck because its task event is merely late, and failing the run
// here would destroy evidence and could race a genuine settle. Detect and
// report only — same reasoning as the stall monitor (autopilot_stall_monitor.go).
//
// Disable with `AUTOPILOT_STUCK_RUN_MONITOR_INTERVAL=0`.
func runAutopilotStuckRunMonitor(ctx context.Context, queries *db.Queries, tx service.TxStarter, bus *events.Bus, cfg stuckRunMonitorConfig) {
	if cfg.Interval <= 0 {
		slog.Info("autopilot stuck-run monitor: disabled (interval <= 0)")
		return
	}

	slog.Info(
		"autopilot stuck-run monitor: starting",
		"interval", cfg.Interval.String(),
		"stuck_after", cfg.StuckAfter.String(),
		"min_stuck", cfg.MinStuck,
	)

	if cfg.StartupDelay > 0 {
		select {
		case <-ctx.Done():
			return
		case <-time.After(cfg.StartupDelay):
		}
	}

	tickAutopilotStuckRunMonitor(ctx, queries, tx, bus, cfg)

	ticker := time.NewTicker(cfg.Interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			tickAutopilotStuckRunMonitor(ctx, queries, tx, bus, cfg)
		}
	}
}

// tickAutopilotStuckRunMonitor performs a single sweep: query candidates,
// dedupe against any already-open card for each, and file one issue +
// inbox notification per newly-detected offender.
func tickAutopilotStuckRunMonitor(ctx context.Context, queries *db.Queries, tx service.TxStarter, bus *events.Bus, cfg stuckRunMonitorConfig) {
	stuckAfter := pgtype.Interval{Microseconds: cfg.StuckAfter.Microseconds(), Valid: true}
	candidates, err := queries.SelectAutopilotsWithStuckRuns(ctx, db.SelectAutopilotsWithStuckRunsParams{
		MinStuck:   cfg.MinStuck,
		StuckAfter: stuckAfter,
	})
	if err != nil {
		slog.Warn("autopilot stuck-run monitor: failed to query candidates", "error", err)
		return
	}
	if len(candidates) == 0 {
		return
	}

	slog.Info("autopilot stuck-run monitor: candidates", "count", len(candidates))

	for _, c := range candidates {
		stuckAutopilotRunCandidate(ctx, queries, tx, bus, cfg, stuckAfter, c)
	}
}

func stuckAutopilotRunCandidate(
	ctx context.Context,
	queries *db.Queries,
	tx service.TxStarter,
	bus *events.Bus,
	cfg stuckRunMonitorConfig,
	stuckAfter pgtype.Interval,
	c db.SelectAutopilotsWithStuckRunsRow,
) {
	autopilotIDStr := util.UUIDToString(c.ID)
	title := fmt.Sprintf("Autopilot stuck: %s", c.Title)

	terminalStatusKeys, err := issuestatus.ExpandCategories(ctx, queries, c.WorkspaceID, []string{
		issuestatus.CategoryDone, issuestatus.CategoryClosed,
	})
	if err != nil {
		slog.Warn("autopilot stuck-run monitor: failed to resolve terminal status keys",
			"autopilot_id", autopilotIDStr, "error", err)
		return
	}

	_, err = queries.FindOpenAutopilotFailureIssue(ctx, db.FindOpenAutopilotFailureIssueParams{
		WorkspaceID:        c.WorkspaceID,
		OriginID:           c.ID,
		Title:              title,
		TerminalStatusKeys: terminalStatusKeys,
	})
	if err == nil {
		// An open card already tracks this autopilot's stuck runs.
		slog.Debug("autopilot stuck-run monitor: open card already exists, skipping", "autopilot_id", autopilotIDStr)
		return
	}
	if !isNoRows(err) {
		slog.Warn("autopilot stuck-run monitor: dedupe lookup failed", "autopilot_id", autopilotIDStr, "error", err)
		return
	}

	subject := autopilotMonitorSubject{
		ID:            c.ID,
		WorkspaceID:   c.WorkspaceID,
		Title:         c.Title,
		AssigneeType:  c.AssigneeType,
		AssigneeID:    c.AssigneeID,
		CreatedByType: c.CreatedByType,
		CreatedByID:   c.CreatedByID,
	}

	creatorType, creatorID, ok := resolveMonitorIssueCreator(subject)
	if !ok {
		slog.Warn("autopilot stuck-run monitor: no agent creator resolvable, skipping",
			"autopilot_id", autopilotIDStr, "assignee_type", c.AssigneeType, "created_by_type", c.CreatedByType)
		return
	}

	details, err := queries.ListAutopilotStuckRunDetails(ctx, db.ListAutopilotStuckRunDetailsParams{
		AutopilotID: c.ID,
		StuckAfter:  stuckAfter,
	})
	if err != nil {
		slog.Warn("autopilot stuck-run monitor: failed to list stuck run details", "autopilot_id", autopilotIDStr, "error", err)
	}

	description := buildAutopilotStuckRunIssueDescription(c, details)

	issue, err := createAutopilotMonitorIssue(ctx, queries, tx, subject, title, description, creatorType, creatorID)
	if err != nil {
		slog.Warn("autopilot stuck-run monitor: failed to file issue", "autopilot_id", autopilotIDStr, "error", err)
		return
	}

	slog.Info("autopilot stuck-run monitor: filed issue",
		"autopilot_id", autopilotIDStr, "issue_id", util.UUIDToString(issue.ID), "stuck_count", c.StuckCount)

	emitAutopilotStuckRunNotification(ctx, queries, bus, subject, c, issue, cfg)
}

func buildAutopilotStuckRunIssueDescription(
	c db.SelectAutopilotsWithStuckRunsRow,
	details []db.ListAutopilotStuckRunDetailsRow,
) string {
	window := "unknown"
	if c.OldestTriggeredAt.Valid && c.NewestTriggeredAt.Valid {
		window = fmt.Sprintf("%s to %s", util.TimestampToString(c.OldestTriggeredAt), util.TimestampToString(c.NewestTriggeredAt))
	}

	rows := "unknown"
	if len(details) > 0 {
		var b strings.Builder
		for _, d := range details {
			issueID := "none"
			if d.IssueID.Valid {
				issueID = util.UUIDToString(d.IssueID)
			}
			fmt.Fprintf(&b, "- run %s: status=%s, triggered_at=%s, issue_id=%s\n",
				util.UUIDToString(d.ID), d.Status, util.TimestampToString(d.TriggeredAt), issueID)
		}
		rows = b.String()
	}

	return fmt.Sprintf(
		"Autopilot **%s** (`%s`, `%s`) has %d fire(s) whose run never reached a terminal "+
			"status and has no live task left to settle it — it is neither a failure, a "+
			"success, nor a skip, so neither the consecutive-failure detector nor the "+
			"failure-ratio monitor can see it. The autopilot's failure streak will never "+
			"reflect these runs, and they will stay stuck forever unless something "+
			"intervenes.\n\n"+
			"- Stuck fires: %d\n"+
			"- Window: %s\n"+
			"- Fires:\n%s\n"+
			"A known cause: a dispatch task that ends `cancelled` is not settled by "+
			"settleRunFromDispatchTask, so the run stays non-terminal forever.\n\n"+
			"Re-check live status with:\n\n```\nmultica autopilot runs %s --limit 60 --output json\n```",
		c.Title, util.UUIDToString(c.ID), c.ExecutionMode, c.StuckCount, c.StuckCount, window, rows, util.UUIDToString(c.ID),
	)
}

func emitAutopilotStuckRunNotification(
	ctx context.Context,
	queries *db.Queries,
	bus *events.Bus,
	subject autopilotMonitorSubject,
	c db.SelectAutopilotsWithStuckRunsRow,
	issue db.Issue,
	cfg stuckRunMonitorConfig,
) {
	title := fmt.Sprintf("Autopilot stuck: %s", c.Title)
	body := fmt.Sprintf(
		"%d fire(s) never settled and have no live task left. Filed as a card so it is "+
			"visible on the board; the autopilot was NOT paused.",
		c.StuckCount,
	)
	details, _ := json.Marshal(map[string]any{
		"autopilot_id":    util.UUIDToString(c.ID),
		"autopilot_title": c.Title,
		"stuck_count":     c.StuckCount,
		"stuck_after":     cfg.StuckAfter.String(),
		"issue_id":        util.UUIDToString(issue.ID),
		"reason":          "stuck_runs",
	})

	emitAutopilotMonitorNotification(ctx, queries, bus, subject, issue, "autopilot_stuck", title, body, details)
}
