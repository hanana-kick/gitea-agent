// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package agent

import (
	"context"
	"fmt"
	"slices"
	"strings"

	agent_model "gitea.dev/models/agent"
	"gitea.dev/models/db"
	issues_model "gitea.dev/models/issues"
	access_model "gitea.dev/models/perm/access"
	repo_model "gitea.dev/models/repo"
	unit_model "gitea.dev/models/unit"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/log"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/translation"
	agent_tools "gitea.dev/services/agent/tools"
	issues_service "gitea.dev/services/issue"
	notify_service "gitea.dev/services/notify"
)

// AgentUser is the account the agent writes as on the surfaces it works on; nil when the
// instance has not named one, and then the agent answers nothing on its own.
func UserOf(ctx context.Context) *user_model.User {
	if setting.Agent.Username == "" {
		return nil
	}
	user, err := user_model.GetUserByName(ctx, setting.Agent.Username)
	if err != nil {
		return nil
	}
	return user
}

// answerMention starts a run for a comment that named the agent. Every tool of that run works
// as the agent's own account, and the answer is meant for the thread the mention came from.
func answerMention(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, issue *issues_model.Issue, comment *issues_model.Comment, mentions []*user_model.User) {
	if comment == nil {
		return
	}
	requestMention(ctx, doer, repo, issue, comment.Content, mentions)
}

// answerReview answers a review body that names the agent: a review is a request made on the
// surface like any other.
func answerReview(ctx context.Context, pr *issues_model.PullRequest, review *issues_model.Review, _ *issues_model.Comment, mentions []*user_model.User) {
	agent := UserOf(ctx)
	if agent == nil || pr == nil || review == nil || review.Reviewer == nil || review.ReviewerID == agent.ID {
		return
	}
	if err := pr.LoadIssue(ctx); err != nil {
		log.Error("Agent mention: loading the issue of pull request %d failed: %v", pr.ID, err)
		return
	}
	if err := pr.Issue.LoadRepo(ctx); err != nil {
		log.Error("Agent mention: loading the repository of pull request %d failed: %v", pr.ID, err)
		return
	}
	requestMention(ctx, review.Reviewer, pr.Issue.Repo, pr.Issue, review.Content, mentions)
}

// answerIssue answers an issue or a pull request whose description names the agent: a change
// opened with a question in it is a request like a comment.
func answerIssue(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, issue *issues_model.Issue, mentions []*user_model.User) {
	if issue == nil {
		return
	}
	if repo == nil {
		if err := issue.LoadRepo(ctx); err != nil {
			log.Error("Agent mention: loading the repository of issue %d failed: %v", issue.ID, err)
			return
		}
		repo = issue.Repo
	}
	if doer == nil {
		doer = issue.Poster
	}
	requestMention(ctx, doer, repo, issue, issue.Content, mentions)
}

// answerCodeComment answers a review comment written on a line of a change: the question is
// about that line, so the run is told where it is.
func answerCodeComment(ctx context.Context, pr *issues_model.PullRequest, comment *issues_model.Comment, mentions []*user_model.User) {
	if pr == nil || comment == nil {
		return
	}
	if err := pr.LoadIssue(ctx); err != nil {
		log.Error("Agent mention: loading the issue of pull request %d failed: %v", pr.ID, err)
		return
	}
	if err := pr.Issue.LoadRepo(ctx); err != nil {
		log.Error("Agent mention: loading the repository of pull request %d failed: %v", pr.ID, err)
		return
	}
	location := comment.TreePath
	if line := comment.UnsignedLine(); line > 0 {
		location = fmt.Sprintf("%s line %d", location, line)
	}
	body := fmt.Sprintf("[review comment] A comment on %s of the change says:\n%s", location, strings.TrimSpace(comment.Content))
	if pr.HeadBranch != "" && comment.TreePath != "" {
		body += fmt.Sprintf("\nThe change is on %s: gitea_read_file reads that file at that ref.", pr.HeadBranch)
	}
	requestMention(ctx, comment.Poster, pr.Issue.Repo, pr.Issue, body, mentions)
}

// requestMention is one request made on the surface: it tells the thread the work began and starts
// the run that answers it. A request the agent does not take up is told so in the thread.
func requestMention(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, issue *issues_model.Issue, body string, mentions []*user_model.User) {
	agent := UserOf(ctx)
	if agent == nil || doer == nil || repo == nil || issue == nil {
		return
	}
	// an agent does not answer itself: the comments it writes carry its own name, and would
	// otherwise name it again forever
	if doer.ID == agent.ID {
		return
	}
	if !slices.ContainsFunc(mentions, func(mentioned *user_model.User) bool { return mentioned.ID == agent.ID }) {
		return
	}
	// the agent works as its own account, so a mention only reaches it where that account may
	// read the thread: elsewhere it stays silent rather than starting work it cannot do
	if !canReadTheThread(ctx, repo, agent) {
		log.Trace("Agent mention: the agent may not read %s, so the mention is ignored", repo.FullName())
		return
	}
	// and a comment is a request only from a reader of the repository it was written in
	if !canReadTheThread(ctx, repo, doer) {
		log.Trace("Agent mention: %s may not read %s, so the mention is ignored", doer.Name, repo.FullName())
		return
	}
	// a run is told what the repository's files and earlier runs say, so its asker has to be able
	// to read the code themselves
	if repo.UnitEnabled(ctx, unit_model.TypeCode) && !access_model.CheckRepoUnitUser(ctx, repo, doer, unit_model.TypeCode) {
		log.Trace("Agent mention: %s may not read the code of %s, so the mention is ignored", doer.Name, repo.FullName())
		return
	}
	canWrite, err := CanUseRepository(ctx, doer, repo)
	if err != nil {
		log.Error("Agent mention: reading the permission of %s on %s failed: %v", doer.Name, repo.FullName(), err)
		declineMention(ctx, agent, doer, repo, issue, "agent.status_not_started")
		return
	}
	if err := issue.LoadRepo(ctx); err != nil {
		log.Error("Agent mention: loading the repository of %s#%d failed: %v", repo.FullName(), issue.Index, err)
		return
	}
	session, err := repositorySessionOf(ctx, agent, repo)
	if err != nil {
		log.Error("Agent mention: the session of %s failed: %v", repo.FullName(), err)
		declineMention(ctx, agent, doer, repo, issue, "agent.status_not_started")
		return
	}
	// one mention at a time per repository, and a handful a minute: a burst of comments must not
	// become a burst of model calls
	recent, err := db.GetEngine(ctx).Where("conversation_id = ?", session.ID).
		And("created_unix > ?", timeutil.TimeStampNow().Add(-60)).
		Count(new(agent_model.Run))
	if err != nil {
		log.Error("Agent mention: counting the runs of %s failed: %v", repo.FullName(), err)
		declineMention(ctx, agent, doer, repo, issue, "agent.status_not_started")
		return
	}
	if recent >= int64(setting.Agent.MentionsPerMinute) {
		log.Trace("Agent mention: %s is answering often, so this mention is declined", repo.FullName())
		declineMention(ctx, agent, doer, repo, issue, "agent.status_rate_limited")
		return
	}
	if active, err := ActiveRun(ctx, session.ID); err != nil {
		log.Error("Agent mention: reading the active run of %s failed: %v", repo.FullName(), err)
		declineMention(ctx, agent, doer, repo, issue, "agent.status_not_started")
		return
	} else if active != nil {
		log.Trace("Agent mention: %s is already answering, so this mention is declined", repo.FullName())
		declineMention(ctx, agent, doer, repo, issue, "agent.status_busy")
		return
	}
	// the thread is told the agent is working before it can answer, so a reader knows the work
	// started even when the answer takes a while
	run := &agent_model.Run{ConversationID: session.ID, UserID: doer.ID, ReplyRepoID: repo.ID, ReplyIssueID: issue.ID}
	note, err := issues_service.CreateIssueComment(ctx, agent, repo, issue, statusText(doer, "agent.status_working"), nil)
	if err != nil {
		log.Error("Agent mention: saying that a run started on %s#%d failed: %v", repo.FullName(), issue.Index, err)
	} else {
		run.StatusCommentID = note.ID
	}
	// the run is stored with the thread it reports into, so its end is told there whichever
	// process sees it, however long it took
	if _, err := submitRun(ctx, session, run, mentionRequest(repo, issue, doer, body, canWrite)); err != nil {
		log.Error("Agent mention: starting a run for %s#%d failed: %v", repo.FullName(), issue.Index, err)
		settleThread(ctx, run, statusText(doer, "agent.status_not_started"))
	}
}

// declineMention tells a thread that a mention is not taken up, and why. The same words are not
// repeated within a minute: another bot that answers every comment would otherwise be answered
// forever.
func declineMention(ctx context.Context, agent, doer *user_model.User, repo *repo_model.Repository, issue *issues_model.Issue, key string) {
	text := statusText(doer, key)
	comments, err := issues_model.FindComments(ctx, &issues_model.FindCommentsOptions{
		IssueID: issue.ID, Type: issues_model.CommentTypeComment, Since: int64(timeutil.TimeStampNow().Add(-60)),
	})
	if err != nil {
		log.Error("Agent mention: reading the comments of %s#%d failed: %v", repo.FullName(), issue.Index, err)
		return
	}
	if slices.ContainsFunc(comments, func(comment *issues_model.Comment) bool {
		return comment.PosterID == agent.ID && comment.Content == text
	}) {
		return
	}
	if _, err := issues_service.CreateIssueComment(ctx, agent, repo, issue, text, nil); err != nil {
		log.Error("Agent mention: declining a mention on %s#%d failed: %v", repo.FullName(), issue.Index, err)
	}
}

// ErrAgentNotConfigured is returned when the instance named no account for the agent to work
// as: without one there is nobody whose rights its tools could use.
type ErrAgentNotConfigured struct{}

func (ErrAgentNotConfigured) Error() string {
	return "no agent account is configured, an admin can name one in the settings"
}

func (ErrAgentNotConfigured) Is(target error) bool {
	_, ok := target.(ErrAgentNotConfigured)
	return ok
}

// canReadTheThread reports whether a user may read the thread a mention came from: a mention
// arrives on an issue, a pull request or a line of one, so either unit is enough.
func canReadTheThread(ctx context.Context, repo *repo_model.Repository, user *user_model.User) bool {
	if user == nil || repo == nil {
		return false
	}
	for _, unit := range []unit_model.Type{unit_model.TypeIssues, unit_model.TypePullRequests} {
		if access_model.CheckRepoUnitUser(ctx, repo, user, unit) {
			return true
		}
	}
	return false
}

// statusText is one line in the language of the reader the agent is answering.
func statusText(reader *user_model.User, key string) string {
	lang := "en-US"
	if reader != nil && reader.Language != "" {
		lang = reader.Language
	}
	return translation.NewLocale(lang).TrString(key)
}

// reportEnding says in the thread a run was asked for in how the run ended.
func reportEnding(ctx context.Context, run *agent_model.Run) {
	if run.ReplyIssueID == 0 {
		return
	}
	defer func() {
		// a report must never be the reason the instance stops
		if recovered := recover(); recovered != nil {
			log.Error("Agent mention: reporting run %d panicked: %v", run.ID, recovered)
		}
	}()
	settleThread(ctx, run, endingText(ctx, run))
}

// settleThread leaves the thread of a run with its last word, in the comment that said the work was
// under way when it still stands. No text means the thread has the answer already, and that comment
// is taken back.
func settleThread(ctx context.Context, run *agent_model.Run, text string) {
	agent := UserOf(ctx)
	if agent == nil || run.ReplyIssueID == 0 {
		return
	}
	comment := statusComment(ctx, run.StatusCommentID)
	if text == "" {
		if comment != nil {
			if err := issues_service.DeleteComment(ctx, agent, comment); err != nil {
				log.Error("Agent mention: taking back the status comment of run %d failed: %v", run.ID, err)
			}
		}
		return
	}
	if comment != nil {
		// a note of the run's progress may be written at the same moment, and the ending outlives it
		if !noteStatus(ctx, run, text) {
			noteStatus(ctx, run, text)
		}
		return
	}
	issue, err := issues_model.GetIssueByID(ctx, run.ReplyIssueID)
	if err != nil {
		log.Error("Agent mention: loading the thread of run %d failed: %v", run.ID, err)
		return
	}
	if err := issue.LoadRepo(ctx); err != nil {
		log.Error("Agent mention: loading the repository of run %d failed: %v", run.ID, err)
		return
	}
	if _, err := issues_service.CreateIssueComment(ctx, agent, issue.Repo, issue, text, nil); err != nil {
		log.Error("Agent mention: reporting on %s#%d failed: %v", issue.Repo.FullName(), issue.Index, err)
	}
}

// noteStatus rewrites the status comment of a run, when it has one that says something else. It
// reports false when the comment could not be rewritten.
func noteStatus(ctx context.Context, run *agent_model.Run, text string) bool {
	agent := UserOf(ctx)
	comment := statusComment(ctx, run.StatusCommentID)
	if agent == nil || comment == nil || comment.Content == text {
		return true
	}
	previous := comment.Content
	comment.Content = text
	if err := issues_service.UpdateComment(ctx, comment, comment.ContentVersion, agent, previous); err != nil {
		log.Error("Agent mention: updating the status comment of run %d failed: %v", run.ID, err)
		return false
	}
	return true
}

// endingText is what the thread is left with when a run ends: the failure, the stop, or the
// answer. It is empty when the model already wrote in the thread itself.
func endingText(ctx context.Context, run *agent_model.Run) string {
	reader := readerOf(ctx, run)
	switch run.Status {
	case agent_model.RunStatusCanceled:
		return statusText(reader, "agent.status_stopped")
	case agent_model.RunStatusSucceeded:
		if answeredInThread(ctx, run) {
			return ""
		}
		if answer := answeredText(ctx, run); answer != "" {
			return answer
		}
	}
	return strings.TrimSuffix(statusText(reader, "agent.status_failed")+": "+strings.TrimSpace(run.Error), ": ")
}

// answeredText is the last thing the model said, for a run whose answer never reached the thread.
func answeredText(ctx context.Context, run *agent_model.Run) string {
	messages, err := ListMessages(ctx, run.ConversationID, 20)
	if err != nil {
		return ""
	}
	for _, message := range slices.Backward(messages) {
		if message.Role == agent_model.MessageRoleAssistant && strings.TrimSpace(message.Content) != "" {
			return strings.TrimSpace(message.Content)
		}
	}
	return ""
}

// noteWaiting says in the thread that the run waits for its reader, and where to answer it.
func noteWaiting(ctx context.Context, run *agent_model.Run, waiting *agent_model.ToolApproval) {
	if run.StatusCommentID == 0 {
		return
	}
	reader := readerOf(ctx, run)
	noteStatus(ctx, run, fmt.Sprintf("%s: %s — [%s](%s/-/agent/approvals/%d)",
		statusText(reader, "agent.status_waiting"), waiting.Tool, statusText(reader, "agent.status_waiting_link"), setting.AppSubURL, waiting.ID))
}

// noteProgress says in the thread which tool the run uses now: a reader can tell work from a stall
// without a comment for every call.
func noteProgress(ctx context.Context, run *agent_model.Run, tool string) {
	if run.StatusCommentID == 0 || tool == "" {
		return
	}
	noteStatus(ctx, run, fmt.Sprintf(statusText(readerOf(ctx, run), "agent.status_working_on"), tool))
}

// statusComment is the comment a run says how it is going in, when it still stands.
func statusComment(ctx context.Context, id int64) *issues_model.Comment {
	if id == 0 {
		return nil
	}
	comment, err := issues_model.GetCommentByID(ctx, id)
	if err != nil {
		return nil
	}
	return comment
}

// answeredInThread reports whether the model itself commented in the thread its run answers. Only a
// comment that was written counts: a call that was refused or failed told the thread nothing.
func answeredInThread(ctx context.Context, run *agent_model.Run) bool {
	issue, err := issues_model.GetIssueByID(ctx, run.ReplyIssueID)
	if err != nil || issue.LoadRepo(ctx) != nil {
		return false
	}
	messages, err := ListMessages(ctx, run.ConversationID, 60)
	if err != nil {
		return false
	}
	written := "\n" + agent_tools.CommentedOn(issue.Repo.FullName(), issue.Index) + " "
	for _, message := range slices.Backward(messages) {
		if message.Role == agent_model.MessageRoleUser {
			return false // what came before answered an earlier request
		}
		if message.Role == agent_model.MessageRoleTool && strings.Contains(message.Content, written) {
			return true
		}
	}
	return false
}

// mentionRequest is what the run is told: where the mention came from, and where the answer
// belongs. It is written for the model, so it stays in English.
func mentionRequest(repo *repo_model.Repository, issue *issues_model.Issue, doer *user_model.User, body string, canWrite bool) string {
	builder := strings.Builder{}
	fmt.Fprintf(&builder, "[mention] @%s was named by @%s in a comment on %s #%d, %q.\n",
		setting.Agent.Username, doer.Name, repo.FullName(), issue.Index, issue.Title)
	if !canWrite {
		fmt.Fprintf(&builder, "@%s may not change this repository, so nothing can be changed for them. ", doer.Name)
	}
	builder.WriteString("Answer in words: your answer is posted in that thread, so it needs no tool; gitea_read_issue and gitea_read_pull_request read what it is about.\n")
	builder.WriteString(strings.TrimSpace(body))
	return builder.String()
}

// repositorySessionOf is the session the agent works in for a repository: one per repository,
// kept so that what it learned about it is not forgotten between mentions.
func repositorySessionOf(ctx context.Context, owner *user_model.User, repo *repo_model.Repository) (*agent_model.Conversation, error) {
	sessions, err := findConversations(ctx, agent_model.ConversationKindRepository, owner.ID)
	if err != nil {
		return nil, err
	}
	for _, session := range sessions {
		if session.RepoID == repo.ID {
			return session, nil
		}
	}
	return CreateConversation(ctx, agent_model.ConversationKindRepository, owner.ID, repo.ID, repo.FullName())
}

// InitMentions makes the agent answer the comments that name it. It is called once, at start
// up, after the engine has its workers.
func InitMentions() {
	if setting.Agent.Username == "" {
		return
	}
	notify_service.CommentListener = answerMention
	notify_service.ReviewListener = answerReview
	notify_service.IssueListener = answerIssue
	notify_service.CodeCommentListener = answerCodeComment
}
