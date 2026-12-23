// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package agent

import (
	"context"
	"fmt"

	"gitea.dev/models/db"
	"gitea.dev/modules/timeutil"
)

// Conversation kinds. They differ in scope, not in mechanics.
const (
	// ConversationKindResident is the single always-on agent that looks after the instance.
	ConversationKindResident = "resident"
	// ConversationKindServer is a throwaway agent for server-wide work, kept apart from the
	// resident one so experiments do not leak into it.
	ConversationKindServer = "server"
	// ConversationKindRepository is bound to one repository: code changes, pull requests, CI.
	ConversationKindRepository = "repository"
)

// IsValidConversationKind reports whether kind names a known session scope.
func IsValidConversationKind(kind string) bool {
	switch kind {
	case ConversationKindResident, ConversationKindServer, ConversationKindRepository:
		return true
	}
	return false
}

// Conversation is one agent chat session.
type Conversation struct {
	ID      int64  `xorm:"pk autoincr"`
	Kind    string `xorm:"VARCHAR(16) NOT NULL"`
	OwnerID int64  `xorm:"INDEX NOT NULL DEFAULT 0"` // the session list owner; 0 is the instance-wide resident
	RepoID  int64  `xorm:"INDEX NOT NULL DEFAULT 0"` // only set for repository sessions
	Title   string `xorm:"VARCHAR(100) NOT NULL"`
	// Autopilot lets this session decide for itself instead of asking a reader. It counts once
	// AutopilotSet says the session chose it; until then the session follows the instance.
	Autopilot    bool `xorm:"NOT NULL DEFAULT false"`
	AutopilotSet bool `xorm:"NOT NULL DEFAULT false"`
	// Summary describes the recent work of the session. The resident session keeps its name,
	// so its generated name is shown as this summary instead.
	Summary string `xorm:"VARCHAR(200) NOT NULL DEFAULT ''"`
	// Icon is an icon name of the icon set, or empty for no icon.
	Icon string `xorm:"VARCHAR(60) NOT NULL DEFAULT ''"`
	// FolderID is the folder shown in the sidebar; 0 means the conversation is at the root.
	FolderID int64 `xorm:"INDEX NOT NULL DEFAULT 0"`
	// TitleSet records that a human or the model named the session, so a placeholder
	// title is never overwritten twice.
	TitleSet bool `xorm:"NOT NULL DEFAULT FALSE"`

	CreatedUnix timeutil.TimeStamp `xorm:"created NOT NULL"`
	UpdatedUnix timeutil.TimeStamp `xorm:"updated NOT NULL"`
}

func (Conversation) TableName() string {
	return "agent_conversation"
}

// Message roles.
const (
	MessageRoleUser      = "user"
	MessageRoleAssistant = "assistant"
	MessageRoleSystem    = "system"
	// MessageRoleTool records a call the agent made and what came back; it is history
	// for the reader, not part of a later prompt.
	MessageRoleTool = "tool"
)

// Message is one entry of a conversation transcript.
type Message struct {
	ID             int64  `xorm:"pk autoincr"`
	ConversationID int64  `xorm:"INDEX NOT NULL"`
	Role           string `xorm:"VARCHAR(16) NOT NULL"`
	Content        string `xorm:"TEXT NOT NULL"`
	// Reasoning is what the model thought before it wrote the message; only an answer has it.
	Reasoning string `xorm:"TEXT"`

	CreatedUnix timeutil.TimeStamp `xorm:"created NOT NULL"`
	// EditedUnix is set when the user rewrote the message: the transcript after it was
	// discarded and the agent answers again from here.
	EditedUnix timeutil.TimeStamp `xorm:"NOT NULL DEFAULT 0"`
}

func (Message) TableName() string {
	return "agent_message"
}

// DeleteConversationData removes what a session owns besides itself: its transcript, the runs
// that answered in it and the calls a reader answered. The files sent with it are on disk and
// are removed by the caller once the deletion is committed.
func DeleteConversationData(ctx context.Context, conversationIDs ...int64) error {
	if len(conversationIDs) == 0 {
		return nil
	}
	sess := db.GetEngine(ctx)
	for _, table := range []any{&Message{}, &ToolApproval{}, &Run{}, &Attachment{}} {
		if _, err := sess.In("conversation_id", conversationIDs).Delete(table); err != nil {
			return fmt.Errorf("delete %T of conversations %v: %w", table, conversationIDs, err)
		}
	}
	return nil
}

// Run statuses. A run is one server-side execution of the agent for a user message.
const (
	RunStatusQueued    = "queued"
	RunStatusWaiting   = "waiting" // paused on a call that waits for its reader, however long that takes
	RunStatusRunning   = "running"
	RunStatusSucceeded = "succeeded"
	RunStatusFailed    = "failed"
	RunStatusCanceled  = "canceled"
)

// IsRunActive reports whether the run is still going to produce output.
func IsRunActive(status string) bool {
	return status == RunStatusQueued || status == RunStatusRunning || status == RunStatusWaiting
}

// Run is one server-side agent execution. It is stored before the work starts so a
// client can disconnect, and the instance can recover after a restart.
type Run struct {
	ID             int64 `xorm:"pk autoincr"`
	ConversationID int64 `xorm:"INDEX NOT NULL"`
	// UserID is who sent the message the run answers; tools run with that user's rights.
	UserID int64  `xorm:"NOT NULL DEFAULT 0"`
	Status string `xorm:"VARCHAR(16) NOT NULL"`
	Model  string `xorm:"VARCHAR(160) NOT NULL DEFAULT ''"` // model that answered
	Error  string `xorm:"TEXT"`                             // failure reason, when failed
	// ReplyRepoID and ReplyIssueID name the thread a run reports into, when it was asked for on
	// the surface rather than in the chat.
	ReplyRepoID  int64 `xorm:"NOT NULL DEFAULT 0"`
	ReplyIssueID int64 `xorm:"NOT NULL DEFAULT 0"`
	// StatusCommentID is the comment a reader watches to see how the run is going.
	StatusCommentID int64 `xorm:"NOT NULL DEFAULT 0"`

	CreatedUnix  timeutil.TimeStamp `xorm:"created NOT NULL"`
	StartedUnix  timeutil.TimeStamp `xorm:"NOT NULL DEFAULT 0"`
	FinishedUnix timeutil.TimeStamp `xorm:"NOT NULL DEFAULT 0"`
}

func (Run) TableName() string {
	return "agent_run"
}

func init() {
	db.RegisterModel(new(Conversation))
	db.RegisterModel(new(Message))
	db.RegisterModel(new(Run))
}
