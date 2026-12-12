package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/issuestatus"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// stallMonitorConfig is the tunable knob set for the autopilot
// consecutive-failure detector. Unlike failureMonitorConfig (a long-window
// failure *ratio* that auto-pauses a runaway hot loop), this looks only at
// the newest terminal runs and never pauses — see the package doc comment
// on tickAutopilotStallMonitor for why the two are deliberately different
// shapes (IPS-1451).
//
// Setting Interval <= 0 disables the monitor entirely.
type stallMonitorConfig struct {
	Interval       time.Duration
	MinConsecutive int64
	StartupDelay   time.Duration
}

func defaultStallMonitorConfig() stallMonitorConfig {
	return stallMonitorConfig{
		Interval:       30 * time.Minute,
		MinConsecutive: 3,
		StartupDelay:   1 * time.Minute,
	}
}

func envStallMonitorConfig() stallMonitorConfig {
	cfg := defaultStallMonitorConfig()
	cfg.Interval = envDurationOrZero("AUTOPILOT_STALL_MONITOR_INTERVAL", cfg.Interval)
	cfg.StartupDelay = envDurationNonNegative("AUTOPILOT_STALL_MONITOR_STARTUP_DELAY", cfg.StartupDelay)
	if v, ok := envInt64Positive("AUTOPILOT_STALL_MONITOR_MIN_CONSECUTIVE"); ok {
		cfg.MinConsecutive = v
	}
	return cfg
}

// runAutopilotStallMonitor periodically looks for active autopilots whose
// newest terminal runs are an unbroken streak of failures, and files one
// `todo`/`high` issue per offender (deduped while a card is still open) so a
// short total outage of an otherwise healthy autopilot is visible on the
// board — not just to the once-a-day digest that reads `autopilot runs` by
// hand.
//
// This monitor NEVER pauses the autopilot. The failure it exists to catch
// (IPS-1451: 12 consecutive hourly fires killed by a transient workspace-wide
// credential fault) would have been made *worse* by pausing: the only
// watcher for a red `develop` would have stayed paused long after the fault
// cleared, with `pause_reason: NULL` giving no hint why. The existing
// ratio-based auto-pause monitor above is the right tool for a runaway hot
// loop; this one is the right tool for "something otherwise-healthy just
// stopped working" — the two intentionally do not share a threshold, an
// action, or a failure domain with each other.
//
// Disable with `AUTOPILOT_STALL_MONITOR_INTERVAL=0`.
func runAutopilotStallMonitor(ctx context.Context, queries *db.Queries, tx service.TxStarter, bus *events.Bus, cfg stallMonitorConfig) {
	if cfg.Interval <= 0 {
		slog.Info("autopilot stall monitor: disabled (interval <= 0)")
		return
	}

	slog.Info(
		"autopilot stall monitor: starting",
		"interval", cfg.Interval.String(),
		"min_consecutive", cfg.MinConsecutive,
	)

	if cfg.StartupDelay > 0 {
		select {
		case <-ctx.Done():
			return
		case <-time.After(cfg.StartupDelay):
		}
	}

	tickAutopilotStallMonitor(ctx, queries, tx, bus, cfg)

	ticker := time.NewTicker(cfg.Interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			tickAutopilotStallMonitor(ctx, queries, tx, bus, cfg)
		}
	}
}

// tickAutopilotStallMonitor performs a single sweep: query candidates, dedupe
// against any already-open card for each, and file one issue + inbox
// notification per newly-detected offender.
func tickAutopilotStallMonitor(ctx context.Context, queries *db.Queries, tx service.TxStarter, bus *events.Bus, cfg stallMonitorConfig) {
	candidates, err := queries.SelectAutopilotsWithConsecutiveFailures(ctx, cfg.MinConsecutive)
	if err != nil {
		slog.Warn("autopilot stall monitor: failed to query candidates", "error", err)
		return
	}
	if len(candidates) == 0 {
		return
	}

	slog.Info("autopilot stall monitor: candidates", "count", len(candidates))

	for _, c := range candidates {
		stallAutopilotStallCandidate(ctx, queries, tx, bus, cfg, c)
	}
}

func stallAutopilotStallCandidate(
	ctx context.Context,
	queries *db.Queries,
	tx service.TxStarter,
	bus *events.Bus,
	cfg stallMonitorConfig,
	c db.SelectAutopilotsWithConsecutiveFailuresRow,
) {
	autopilotIDStr := util.UUIDToString(c.ID)
	title := fmt.Sprintf("Autopilot failing: %s", c.Title)

	terminalStatusKeys, err := issuestatus.ExpandCategories(ctx, queries, c.WorkspaceID, []string{
		issuestatus.CategoryDone, issuestatus.CategoryClosed,
	})
	if err != nil {
		slog.Warn("autopilot stall monitor: failed to resolve terminal status keys",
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
		// An open card already tracks this autopilot's failure streak.
		slog.Debug("autopilot stall monitor: open card already exists, skipping", "autopilot_id", autopilotIDStr)
		return
	}
	if !isNoRows(err) {
		slog.Warn("autopilot stall monitor: dedupe lookup failed", "autopilot_id", autopilotIDStr, "error", err)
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
		slog.Warn("autopilot stall monitor: no agent creator resolvable, skipping",
			"autopilot_id", autopilotIDStr, "assignee_type", c.AssigneeType, "created_by_type", c.CreatedByType)
		return
	}

	since := c.StreakStartedAt
	if !since.Valid {
		since = c.StreakLatestAt
	}
	var reasons []db.ListAutopilotStreakFailureReasonsRow
	if since.Valid {
		reasons, err = queries.ListAutopilotStreakFailureReasons(ctx, db.ListAutopilotStreakFailureReasonsParams{
			AutopilotID: c.ID,
			Since:       since,
		})
		if err != nil {
			slog.Warn("autopilot stall monitor: failed to list failure reasons", "autopilot_id", autopilotIDStr, "error", err)
		}
	}

	description := buildAutopilotStallIssueDescription(c, reasons)

	issue, err := createAutopilotMonitorIssue(ctx, queries, tx, subject, title, description, creatorType, creatorID)
	if err != nil {
		slog.Warn("autopilot stall monitor: failed to file issue", "autopilot_id", autopilotIDStr, "error", err)
		return
	}

	slog.Info("autopilot stall monitor: filed issue",
		"autopilot_id", autopilotIDStr, "issue_id", util.UUIDToString(issue.ID), "streak", c.Streak)

	emitAutopilotStallNotification(ctx, queries, bus, subject, c, issue, cfg)
}

func buildAutopilotStallIssueDescription(
	c db.SelectAutopilotsWithConsecutiveFailuresRow,
	reasons []db.ListAutopilotStreakFailureReasonsRow,
) string {
	window := "unknown"
	if c.StreakStartedAt.Valid && c.StreakLatestAt.Valid {
		window = fmt.Sprintf("%s to %s", util.TimestampToString(c.StreakStartedAt), util.TimestampToString(c.StreakLatestAt))
	}

	reasonLines := "unknown"
	if len(reasons) > 0 {
		reasonLines = ""
		for _, r := range reasons {
			reason := "(no failure_reason recorded)"
			if r.FailureReason.Valid && r.FailureReason.String != "" {
				reason = r.FailureReason.String
			}
			reasonLines += fmt.Sprintf("- %s (%d)\n", reason, r.Occurrences)
		}
	}

	return fmt.Sprintf(
		"Autopilot **%s** (`%s`) has failed its newest %d fires in a row — a short total "+
			"outage, not the long-window failure rate the auto-pause monitor watches for, so "+
			"it did not auto-pause (and should not: pausing the only watcher for something "+
			"over a transient fault outlives the fault).\n\n"+
			"- Streak: %d consecutive failures\n"+
			"- Window: %s\n"+
			"- Failure reasons in this streak:\n%s\n"+
			"Re-check live status with:\n\n```\nmultica autopilot runs %s --limit 60 --output json\n```",
		c.Title, util.UUIDToString(c.ID), c.Streak, c.Streak, window, reasonLines, util.UUIDToString(c.ID),
	)
}

// emitAutopilotStallNotification builds the stall monitor's notification
// payload and delegates delivery to emitAutopilotMonitorNotification
// (autopilot_monitor_issue.go), shared with the stuck-run monitor.
func emitAutopilotStallNotification(
	ctx context.Context,
	queries *db.Queries,
	bus *events.Bus,
	subject autopilotMonitorSubject,
	c db.SelectAutopilotsWithConsecutiveFailuresRow,
	issue db.Issue,
	cfg stallMonitorConfig,
) {
	title := fmt.Sprintf("Autopilot failing: %s", c.Title)
	body := fmt.Sprintf(
		"%d consecutive fires failed. Filed as a card so it is visible on the board; the "+
			"autopilot was NOT paused.",
		c.Streak,
	)
	details, _ := json.Marshal(map[string]any{
		"autopilot_id":    util.UUIDToString(c.ID),
		"autopilot_title": c.Title,
		"streak":          c.Streak,
		"min_consecutive": cfg.MinConsecutive,
		"issue_id":        util.UUIDToString(issue.ID),
		"reason":          "consecutive_failures",
	})

	emitAutopilotMonitorNotification(ctx, queries, bus, subject, issue, "autopilot_failing", title, body, details)
}
