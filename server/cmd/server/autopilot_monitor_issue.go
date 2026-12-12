package main

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/inbox"
	"github.com/multica-ai/multica/server/internal/issueposition"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

// autopilotMonitorSubject is the autopilot identity both autopilot monitors
// need in order to file a card: enough to dedupe, attribute and notify, and
// nothing about why it was flagged.
type autopilotMonitorSubject struct {
	ID            pgtype.UUID
	WorkspaceID   pgtype.UUID
	Title         string
	AssigneeType  string
	AssigneeID    pgtype.UUID
	CreatedByType string
	CreatedByID   pgtype.UUID
}

// resolveMonitorIssueCreator picks an agent to attribute the filed issue to.
// issue.creator_type only accepts 'member'/'agent' (no 'system' actor, unlike
// the inbox notification below), so this prefers the autopilot's own
// assignee agent and falls back to its agent creator. If neither resolves to
// an agent (e.g. a squad-assigned autopilot created by a member — no agent
// identity is available without resolving the squad leader, which is an
// unexported service-layer concern this package does not reach), the
// candidate is skipped rather than guessing; this is a known, narrow scope
// gap called out in the PR body.
func resolveMonitorIssueCreator(subject autopilotMonitorSubject) (creatorType string, creatorID pgtype.UUID, ok bool) {
	if subject.AssigneeType == "agent" && subject.AssigneeID.Valid {
		return "agent", subject.AssigneeID, true
	}
	if subject.CreatedByType == "agent" && subject.CreatedByID.Valid {
		return "agent", subject.CreatedByID, true
	}
	return "", pgtype.UUID{}, false
}

func createAutopilotMonitorIssue(
	ctx context.Context,
	queries *db.Queries,
	tx service.TxStarter,
	subject autopilotMonitorSubject,
	title string,
	description string,
	creatorType string,
	creatorID pgtype.UUID,
) (db.Issue, error) {
	recipients := resolveAutopilotPausedRecipients(ctx, queries, db.Autopilot{
		ID:            subject.ID,
		WorkspaceID:   subject.WorkspaceID,
		CreatedByType: subject.CreatedByType,
		CreatedByID:   subject.CreatedByID,
	})
	assigneeType := pgtype.Text{}
	assigneeID := pgtype.UUID{}
	if len(recipients) > 0 && recipients[0].Type == "member" {
		assigneeType = pgtype.Text{String: "member", Valid: true}
		assigneeID = recipients[0].ID
	}

	const maxAttempts = 2
	var issue db.Issue
	var err error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		issue, err = attemptCreateAutopilotMonitorIssue(ctx, queries, tx, subject, title, description, creatorType, creatorID, assigneeType, assigneeID)
		if err == nil {
			return issue, nil
		}
		slog.Warn("autopilot monitor: create issue attempt failed",
			"autopilot_id", util.UUIDToString(subject.ID), "attempt", attempt, "error", err)
	}
	return db.Issue{}, fmt.Errorf("create autopilot monitor issue after %d attempts: %w", maxAttempts, err)
}

// attemptCreateAutopilotMonitorIssue runs the same create-issue primitive
// sequence dispatchCreateIssue uses in internal/service/autopilot.go
// (increment counter → next top position → CreateIssueWithOrigin) inside one
// transaction. That function's issue-number-collision retry
// (classifyIssueNumberCollision / healIssueCounterAfterCollision) is
// unexported and not reachable from this package; createAutopilotMonitorIssue
// retries this whole attempt once on any error instead of inventing a new
// collision-classification scheme, per the plan's explicit fallback.
func attemptCreateAutopilotMonitorIssue(
	ctx context.Context,
	queries *db.Queries,
	tx service.TxStarter,
	subject autopilotMonitorSubject,
	title string,
	description string,
	creatorType string,
	creatorID pgtype.UUID,
	assigneeType pgtype.Text,
	assigneeID pgtype.UUID,
) (db.Issue, error) {
	pgTx, err := tx.Begin(ctx)
	if err != nil {
		return db.Issue{}, fmt.Errorf("begin tx: %w", err)
	}
	defer pgTx.Rollback(ctx)

	qtx := queries.WithTx(pgTx)

	issueNumber, err := qtx.IncrementIssueCounter(ctx, subject.WorkspaceID)
	if err != nil {
		return db.Issue{}, fmt.Errorf("increment issue counter: %w", err)
	}

	newPosition, err := issueposition.NextTopPosition(ctx, pgTx, subject.WorkspaceID, "todo")
	if err != nil {
		return db.Issue{}, fmt.Errorf("next issue position: %w", err)
	}

	issue, err := qtx.CreateIssueWithOrigin(ctx, db.CreateIssueWithOriginParams{
		ID:            dbid.NewV7(),
		WorkspaceID:   subject.WorkspaceID,
		Title:         title,
		Description:   util.StrToText(description),
		Status:        "todo",
		Priority:      "high",
		AssigneeType:  assigneeType,
		AssigneeID:    assigneeID,
		CreatorType:   creatorType,
		CreatorID:     creatorID,
		ParentIssueID: pgtype.UUID{},
		Position:      newPosition,
		StartDate:     pgtype.Date{},
		DueDate:       pgtype.Date{},
		Number:        issueNumber,
		ProjectID:     pgtype.UUID{},
		OriginType:    pgtype.Text{String: "autopilot", Valid: true},
		OriginID:      subject.ID,
	})
	if err != nil {
		return db.Issue{}, fmt.Errorf("create issue: %w", err)
	}

	if err := pgTx.Commit(ctx); err != nil {
		return db.Issue{}, fmt.Errorf("commit tx: %w", err)
	}
	return issue, nil
}

// emitAutopilotMonitorNotification mirrors emitAutopilotPausedNotifications in
// autopilot_failure_monitor.go: one inbox_item per recipient, best-effort (a
// failed write logs and does not abort the sweep). It does not publish a
// `protocol.EventAutopilotUpdated` (nothing about the autopilot row changed —
// publishing that event here would be wrong) and does not publish
// `issue:created` either: that event's existing payload builder
// (`IssueToMapResolved`) and workspace issue-prefix lookup live in the
// `service` package's unexported internals, and this issue never dispatches
// an agent (its assignee, if any, is the human recipient below, not an
// agent) — so the only loss from skipping it is a live board update, not a
// missed notification, which the inbox item below still delivers.
func emitAutopilotMonitorNotification(
	ctx context.Context,
	queries *db.Queries,
	bus *events.Bus,
	subject autopilotMonitorSubject,
	issue db.Issue,
	notifType string,
	notifTitle string,
	notifBody string,
	details []byte,
) {
	recipients := resolveAutopilotPausedRecipients(ctx, queries, db.Autopilot{
		ID:            subject.ID,
		WorkspaceID:   subject.WorkspaceID,
		CreatedByType: subject.CreatedByType,
		CreatedByID:   subject.CreatedByID,
	})
	if len(recipients) == 0 {
		return
	}

	autopilotIDStr := util.UUIDToString(subject.ID)
	emitted := make(map[string]bool, len(recipients))
	for _, r := range recipients {
		key := r.Type + ":" + util.UUIDToString(r.ID)
		if emitted[key] {
			continue
		}
		emitted[key] = true

		_, _, err := inbox.Deliver(ctx, queries, bus, inbox.Notification{Params: db.CreateInboxItemParams{
			ID:            dbid.NewV7(),
			WorkspaceID:   subject.WorkspaceID,
			RecipientType: r.Type,
			RecipientID:   r.ID,
			Type:          notifType,
			Severity:      "attention",
			IssueID:       issue.ID,
			Title:         notifTitle,
			Body:          util.StrToText(notifBody),
			ActorType:     util.StrToText("system"),
			ActorID:       pgtype.UUID{},
			Details:       details,
		}})
		if err != nil {
			slog.Warn("autopilot monitor: inbox write failed",
				"autopilot_id", autopilotIDStr,
				"notification_type", notifType,
				"recipient_type", r.Type,
				"recipient_id", util.UUIDToString(r.ID),
				"error", err,
			)
		}
	}
}
