// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package agent

import (
	"context"
	"testing"

	agent_model "gitea.dev/models/agent"
	"gitea.dev/models/db"
	issues_model "gitea.dev/models/issues"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unittest"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/timeutil"
	issues_service "gitea.dev/services/issue"
	notify_service "gitea.dev/services/notify"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A comment that names the agent starts a run in the session of that repository, and the run
// answers for the user who wrote it while its tools work as the agent's own account. A comment
// the agent wrote, or one that names nobody, starts nothing.
func TestMentionStartsARunForTheMentioningUser(t *testing.T) {
	require.NoError(t, prepareTestDatabase())
	ctx := context.Background()

	agentUser := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	defer func(previous string) { setting.Agent.Username = previous }(setting.Agent.Username)
	setting.Agent.Username = agentUser.Name
	InitMentions()
	defer func() { notify_service.CommentListener = nil }()

	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	issue := unittest.AssertExistsAndLoadBean(t, &issues_model.Issue{ID: 1})
	mentioner := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	comment := &issues_model.Comment{ID: 1, IssueID: issue.ID, Content: "@" + agentUser.Name + " 이 이슈 봐줘"}

	notify_service.CreateIssueComment(ctx, mentioner, repo, issue, comment, []*user_model.User{agentUser})

	sessions, err := findConversations(ctx, agent_model.ConversationKindRepository, agentUser.ID)
	require.NoError(t, err)
	require.Len(t, sessions, 1)
	assert.Equal(t, repo.ID, sessions[0].RepoID)

	messages, err := ListMessages(ctx, sessions[0].ID, 20)
	require.NoError(t, err)
	require.NotEmpty(t, messages)
	assert.Contains(t, messages[len(messages)-1].Content, "[mention]")
	assert.Contains(t, messages[len(messages)-1].Content, comment.Content)

	run, err := LatestRun(ctx, sessions[0].ID)
	require.NoError(t, err)
	require.NotNil(t, run)
	assert.Equal(t, mentioner.ID, run.UserID, "the run answers for the user who asked")
	// the thread is told the work started, before there is an answer to give
	require.NotZero(t, run.StatusCommentID)
	note, err := issues_model.GetCommentByID(ctx, run.StatusCommentID)
	require.NoError(t, err)
	assert.Equal(t, agentUser.ID, note.PosterID, "the working note is the agent's own")
	assert.Equal(t, issue.ID, note.IssueID)

	// the agent answering itself would name it again, forever
	before := len(messages)
	notify_service.CreateIssueComment(ctx, agentUser, repo, issue, comment, []*user_model.User{agentUser})
	after, err := ListMessages(ctx, sessions[0].ID, 20)
	require.NoError(t, err)
	assert.Len(t, after, before)

	// a comment naming nobody starts nothing
	notify_service.CreateIssueComment(ctx, mentioner, repo, issue, comment, nil)
	again, err := ListMessages(ctx, sessions[0].ID, 20)
	require.NoError(t, err)
	assert.Len(t, again, before)
}

// A session the agent owns writes as the agent, so the thread shows who answered while the
// reads stay with the user who asked.
func TestAgentSessionWritesAsTheAgent(t *testing.T) {
	require.NoError(t, prepareTestDatabase())
	ctx := context.Background()
	agentUser := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	defer func(previous string) { setting.Agent.Username = previous }(setting.Agent.Username)
	setting.Agent.Username = agentUser.Name

	conversation, err := CreateConversation(ctx, agent_model.ConversationKindRepository, agentUser.ID, 1, "agent session")
	require.NoError(t, err)
	session := engine.sessionFor(ctx, conversation, &agent_model.Run{UserID: 1})
	assert.Equal(t, agentUser.ID, session.ActorID)

	// a session a user opened writes as that user
	userSession, err := CreateConversation(ctx, agent_model.ConversationKindRepository, 1, 1, "user session")
	require.NoError(t, err)
	assert.Zero(t, engine.sessionFor(ctx, userSession, &agent_model.Run{UserID: 1}).ActorID)
}

// startedMention is a run a mention started, resting in the middle of its work.
func startedMention(t *testing.T) (*agent_model.Run, *user_model.User, *issues_model.Issue) {
	t.Helper()
	require.NoError(t, prepareTestDatabase())
	ctx := context.Background()
	agentUser := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	previous := setting.Agent.Username
	setting.Agent.Username = agentUser.Name
	t.Cleanup(func() { setting.Agent.Username = previous })

	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	issue := unittest.AssertExistsAndLoadBean(t, &issues_model.Issue{ID: 1})
	note, err := issues_service.CreateIssueComment(ctx, agentUser, repo, issue, statusText(nil, "agent.status_working"), nil)
	require.NoError(t, err)
	conversation, err := CreateConversation(ctx, agent_model.ConversationKindRepository, agentUser.ID, repo.ID, "agent session")
	require.NoError(t, err)
	_, err = AppendMessage(ctx, conversation.ID, agent_model.MessageRoleUser, "[mention] …", "")
	require.NoError(t, err)
	run := &agent_model.Run{
		ConversationID: conversation.ID, UserID: 1, Status: agent_model.RunStatusWaiting,
		StatusCommentID: note.ID, ReplyRepoID: repo.ID, ReplyIssueID: issue.ID,
	}
	require.NoError(t, db.Insert(ctx, run))
	return run, agentUser, issue
}

// The comment that said the agent was working is the one that says how it ended, whoever ends the
// run: a thread keeps one line per run, not a comment for every step.
func TestStatusCommentIsSettledInPlace(t *testing.T) {
	ctx := context.Background()
	for _, testCase := range []struct {
		name string
		end  func(run *agent_model.Run)
		says string
	}{
		{"failed", func(run *agent_model.Run) {
			engine.finishRun(ctx, run, agent_model.RunStatusFailed, "the model did not answer in time")
		}, "the model did not answer in time"},
		{"stopped", func(run *agent_model.Run) {
			require.NoError(t, CancelRun(run.ConversationID))
		}, statusText(nil, "agent.status_stopped")},
		{"succeeded without a word", func(run *agent_model.Run) {
			engine.finishRun(ctx, run, agent_model.RunStatusSucceeded, "")
		}, statusText(nil, "agent.status_failed")},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			run, _, _ := startedMention(t)
			testCase.end(run)
			settled, err := issues_model.GetCommentByID(ctx, run.StatusCommentID)
			require.NoError(t, err)
			assert.Contains(t, settled.Content, testCase.says)
		})
	}

	// a reader may have deleted the comment meanwhile: the ending is said in a new one
	run, agentUser, issue := startedMention(t)
	comment, err := issues_model.GetCommentByID(ctx, run.StatusCommentID)
	require.NoError(t, err)
	require.NoError(t, issues_service.DeleteComment(ctx, agentUser, comment))
	engine.finishRun(ctx, run, agent_model.RunStatusFailed, "the model did not answer in time")
	last := lastCommentOf(t, issue.ID)
	assert.Contains(t, last.Content, "the model did not answer in time")
	assert.Equal(t, agentUser.ID, last.PosterID)
}

func lastCommentOf(t *testing.T, issueID int64) *issues_model.Comment {
	t.Helper()
	comments, err := issues_model.FindComments(context.Background(), &issues_model.FindCommentsOptions{IssueID: issueID, Type: issues_model.CommentTypeComment})
	require.NoError(t, err)
	require.NotEmpty(t, comments)
	return comments[len(comments)-1]
}

// Only a comment the model really wrote in the thread takes the place of its answer.
func TestMentionAnswerReachesTheThread(t *testing.T) {
	ctx := context.Background()
	call := `gitea_comment_issue {"index":1,"body":"hello"}` + "\n"
	for _, testCase := range []struct {
		name     string
		record   string
		answered bool
	}{
		{"commented", call + "Commented on user2/repo1 #1 (comment 9).", true},
		{"commented after a review", call + "(the run reviewed this call and allowed it: fine)\nCommented on user2/repo1 #1 (comment 9).", true},
		{"switched off", call + "That tool is switched off for this session.", false},
		{"failed", call + "The tool could not run: no", false},
		{"commented elsewhere", call + "Commented on user2/repo1 #11 (comment 9).", false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			run, _, _ := startedMention(t)
			_, err := AppendMessage(ctx, run.ConversationID, agent_model.MessageRoleTool, testCase.record, "")
			require.NoError(t, err)
			_, err = AppendMessage(ctx, run.ConversationID, agent_model.MessageRoleAssistant, "this is the answer", "")
			require.NoError(t, err)

			engine.finishRun(ctx, run, agent_model.RunStatusSucceeded, "")

			comment, err := issues_model.GetCommentByID(ctx, run.StatusCommentID)
			if testCase.answered {
				require.True(t, issues_model.IsErrCommentNotExist(err), "the working note is taken back once the answer is in the thread")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "this is the answer", comment.Content)
		})
	}
}

// A run that waited for an approval when the server restarted cannot be resumed: it ends, and
// the thread that was told it waits is told that instead of waiting forever.
func TestWaitingRunDoesNotOutliveARestart(t *testing.T) {
	require.NoError(t, prepareTestDatabase())
	ctx := context.Background()
	agentUser := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	defer func(previous string) { setting.Agent.Username = previous }(setting.Agent.Username)
	setting.Agent.Username = agentUser.Name

	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	issue := unittest.AssertExistsAndLoadBean(t, &issues_model.Issue{ID: 1})
	note, err := issues_service.CreateIssueComment(ctx, agentUser, repo, issue, statusText(nil, "agent.status_working"), nil)
	require.NoError(t, err)

	run := &agent_model.Run{ConversationID: 1, UserID: 1, Status: agent_model.RunStatusWaiting, StatusCommentID: note.ID, ReplyRepoID: repo.ID, ReplyIssueID: issue.ID}
	require.NoError(t, db.Insert(ctx, run))
	approval := &agent_model.ToolApproval{ConversationID: 1, RunID: run.ID, Tool: "gitea_commit_files", Arguments: "{}", Status: agent_model.ToolApprovalPending}
	require.NoError(t, db.Insert(ctx, approval))

	require.NoError(t, recoverRuns(ctx))

	recovered := &agent_model.Run{}
	has, err := db.GetEngine(ctx).ID(run.ID).Get(recovered)
	require.NoError(t, err)
	require.True(t, has)
	assert.Equal(t, agent_model.RunStatusFailed, recovered.Status)
	assert.Contains(t, recovered.Error, "approval the restart closed")

	closed := &agent_model.ToolApproval{}
	has, err = db.GetEngine(ctx).ID(approval.ID).Get(closed)
	require.NoError(t, err)
	require.True(t, has)
	assert.NotEqual(t, agent_model.ToolApprovalPending, closed.Status)

	settled, err := issues_model.GetCommentByID(ctx, note.ID)
	require.NoError(t, err)
	assert.NotEqual(t, statusText(nil, "agent.status_working"), settled.Content)
}

// A busy thread cannot turn a burst of comments into a burst of model calls, and a mention that is
// not taken up is told so.
func TestMentionStopsAtTheRateLimit(t *testing.T) {
	require.NoError(t, prepareTestDatabase())
	ctx := context.Background()
	agentUser := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	defer func(previous string) { setting.Agent.Username = previous }(setting.Agent.Username)
	setting.Agent.Username = agentUser.Name
	InitMentions()
	defer func() { notify_service.CommentListener = nil }()

	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	issue := unittest.AssertExistsAndLoadBean(t, &issues_model.Issue{ID: 1})
	mentioner := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	session, err := repositorySessionOf(ctx, agentUser, repo)
	require.NoError(t, err)
	for range setting.Agent.MentionsPerMinute {
		require.NoError(t, db.Insert(ctx, &agent_model.Run{ConversationID: session.ID, UserID: mentioner.ID, Status: agent_model.RunStatusSucceeded}))
	}

	mention := func() {
		comment := &issues_model.Comment{ID: 1, IssueID: issue.ID, Content: "@" + agentUser.Name + " 또 하나"}
		notify_service.CreateIssueComment(ctx, mentioner, repo, issue, comment, []*user_model.User{agentUser})
	}
	mention()
	messages, err := ListMessages(ctx, session.ID, 10)
	require.NoError(t, err)
	assert.Empty(t, messages, "the thread is too busy to reach the agent again this minute")
	declined := lastCommentOf(t, issue.ID)
	assert.Equal(t, statusText(mentioner, "agent.status_rate_limited"), declined.Content)
	mention()
	assert.Equal(t, declined.ID, lastCommentOf(t, issue.ID).ID, "the thread was told the same thing twice")

	// the limit is per minute: what was asked before that no longer counts
	_, err = db.GetEngine(ctx).Where("conversation_id = ?", session.ID).NoAutoTime().Cols("created_unix").
		Update(&agent_model.Run{CreatedUnix: timeutil.TimeStampNow().Add(-61)})
	require.NoError(t, err)
	mention()
	messages, err = ListMessages(ctx, session.ID, 10)
	require.NoError(t, err)
	assert.NotEmpty(t, messages, "a mention was held back by runs older than a minute")
	started, err := LatestRun(ctx, session.ID)
	require.NoError(t, err)
	waitForRunToEnd(t, session.ID, started.ID)
}

// A mention made while the agent works on another request of the repository is told so.
func TestMentionIsDeclinedWhileTheAgentIsBusy(t *testing.T) {
	run, agentUser, issue := startedMention(t)
	ctx := context.Background()
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	mentioner := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})

	requestMention(ctx, mentioner, repo, issue, "@"+agentUser.Name+" and this?", []*user_model.User{agentUser})

	assert.Equal(t, statusText(mentioner, "agent.status_busy"), lastCommentOf(t, issue.ID).Content)
	latest, err := LatestRun(ctx, run.ConversationID)
	require.NoError(t, err)
	assert.Equal(t, run.ID, latest.ID, "a second run was started")
}

// A review body that names the agent is a request like a comment, and is answered the same way.
func TestReviewBodyMentionStartsARun(t *testing.T) {
	require.NoError(t, prepareTestDatabase())
	ctx := context.Background()
	agentUser := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	defer func(previous string) { setting.Agent.Username = previous }(setting.Agent.Username)
	setting.Agent.Username = agentUser.Name
	InitMentions()
	defer func() {
		notify_service.CommentListener = nil
		notify_service.ReviewListener = nil
	}()

	pr := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: 1})
	require.NoError(t, pr.LoadIssue(ctx))
	require.NoError(t, pr.Issue.LoadRepo(ctx))
	reviewer := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	review := &issues_model.Review{
		ID: 1, IssueID: pr.IssueID, ReviewerID: reviewer.ID, Reviewer: reviewer,
		Type: issues_model.ReviewTypeComment, Content: "@" + agentUser.Name + " 이 변경 봐줘",
	}

	// the listener the notifier calls, as the notifier itself is registered by the app
	require.NotNil(t, notify_service.ReviewListener)
	notify_service.ReviewListener(ctx, pr, review, nil, []*user_model.User{agentUser})

	sessions, err := findConversations(ctx, agent_model.ConversationKindRepository, agentUser.ID)
	require.NoError(t, err)
	require.Len(t, sessions, 1)
	messages, err := ListMessages(ctx, sessions[0].ID, 10)
	require.NoError(t, err)
	require.NotEmpty(t, messages)
	assert.Contains(t, messages[len(messages)-1].Content, "이 변경 봐줘")
}

// A pull request whose description names the agent asks a question the moment it is opened, and
// a review comment on a line asks one about that line.
func TestBodyAndCodeCommentMentionsStartRuns(t *testing.T) {
	require.NoError(t, prepareTestDatabase())
	ctx := context.Background()
	agentUser := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	defer func(previous string) { setting.Agent.Username = previous }(setting.Agent.Username)
	setting.Agent.Username = agentUser.Name
	InitMentions()
	defer func() {
		notify_service.IssueListener = nil
		notify_service.CodeCommentListener = nil
	}()

	pr := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: 3})
	require.NoError(t, pr.LoadIssue(ctx))
	require.NoError(t, pr.Issue.LoadRepo(ctx))
	mentioner := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	pr.Issue.Poster = mentioner
	pr.Issue.Content = "@" + agentUser.Name + " 이 변경 설명을 요약해줘"

	require.NotNil(t, notify_service.IssueListener)
	notify_service.IssueListener(ctx, mentioner, pr.Issue.Repo, pr.Issue, []*user_model.User{agentUser})

	sessions, err := findConversations(ctx, agent_model.ConversationKindRepository, agentUser.ID)
	require.NoError(t, err)
	require.Len(t, sessions, 1)
	messages, err := ListMessages(ctx, sessions[0].ID, 10)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Contains(t, messages[0].Content, "이 변경 설명을 요약해줘")

	// the change is read to the end before the line comment is answered, so clear what the body
	// left behind
	_, err = db.GetEngine(ctx).Where("conversation_id = ?", sessions[0].ID).Delete(new(agent_model.Run))
	require.NoError(t, err)
	_, err = db.GetEngine(ctx).Where("conversation_id = ?", sessions[0].ID).Delete(new(agent_model.Message))
	require.NoError(t, err)

	codeComment := &issues_model.Comment{
		ID: 1, IssueID: pr.IssueID, PosterID: mentioner.ID, Poster: mentioner,
		Type: issues_model.CommentTypeCode, Content: "@" + agentUser.Name + " 이 줄 왜 이래?",
		TreePath: "README.md", Line: 3,
	}
	require.NotNil(t, notify_service.CodeCommentListener)
	notify_service.CodeCommentListener(ctx, pr, codeComment, []*user_model.User{agentUser})

	messages, err = ListMessages(ctx, sessions[0].ID, 10)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Contains(t, messages[0].Content, "review comment")
	assert.Contains(t, messages[0].Content, "README.md line 3")
	assert.Contains(t, messages[0].Content, "이 줄 왜 이래?")
}
