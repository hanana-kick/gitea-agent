// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	agent_model "gitea.dev/models/agent"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unittest"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/git/gitcmd"
	"gitea.dev/modules/git/gitrepo"
	"gitea.dev/services/agent/sandbox"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// What a run runs commands in is the same checkout for every command of that revision: what one of
// them left is there for the next, and a commit the run made is what the next one reads, which is
// what makes building on it worth anything.
func TestCommandWorkspaceFollowsWhatTheRunWrites(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := context.Background()
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	owner := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	session := Session{Kind: agent_model.ConversationKindRepository, RepoID: repo.ID}
	// the fixture hooks exec the built binary with a config a unit test never has
	require.NoError(t, os.RemoveAll(filepath.Join(gitrepo.RepoLocalPath(repo), "hooks")))
	t.Cleanup(func() { sandbox.Forget(repo) })

	work, err := sandbox.Workspace(ctx, repo, "")
	require.NoError(t, err)
	// what a command left in the checkout is what the command after it finds
	build := filepath.Join(work.Dir, "build-artifact")
	require.NoError(t, os.WriteFile(build, []byte("built"), 0o644))

	again, err := sandbox.Workspace(ctx, repo, "")
	require.NoError(t, err)
	assert.Equal(t, work.Dir, again.Dir, "a second command was given a checkout of its own")
	_, err = os.Stat(filepath.Join(again.Dir, "build-artifact"))
	assert.NoError(t, err, "what the first command left was thrown away")

	// a commit the run makes is what the next command reads
	_, err = commitFilesTool{}.Run(ctx, owner, session, `{"branch":"workspace-probe","message":"docs: probe the workspace","files":[{"path":"probe.md","content":"the run wrote this\n"}]}`)
	require.NoError(t, err)

	followed, err := sandbox.Workspace(ctx, repo, "workspace-probe")
	require.NoError(t, err)
	content, err := os.ReadFile(filepath.Join(followed.Dir, "probe.md"))
	require.NoError(t, err, "the commit the run made is not in the checkout the next command reads")
	assert.Equal(t, "the run wrote this\n", string(content))
}

// A command can write anything in its checkout, and the git of this instance runs none of it when
// it brings the checkout up to date: not what a config names, nor what a submodule's config does.
func TestCommandWorkspaceRunsNothingACommandLeft(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := context.Background()
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	t.Cleanup(func() { sandbox.Forget(repo) })
	repoPath := gitrepo.RepoLocalPath(repo)
	// a branch with a submodule, so a repository in its place is one git would look into
	head, _, headErr := gitcmd.NewCommand("rev-parse", "master").WithDir(repoPath).RunStdString(ctx)
	require.NoError(t, headErr)
	link := func(commit string) {
		tree, _, err := gitcmd.NewCommand("mktree", "--missing").WithDir(repoPath).
			WithStdinBytes("160000 commit " + commit + "\tsub\n").RunStdString(ctx)
		require.NoError(t, err)
		made, _, err := gitcmd.NewCommand("commit-tree", "-m", "link").AddDynamicArguments(strings.TrimSpace(tree)).
			WithEnv(append(os.Environ(), "GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.com")).
			WithDir(repoPath).RunStdString(ctx)
		require.NoError(t, err)
		_, _, err = gitcmd.NewCommand("update-ref", "refs/heads/linked").AddDynamicArguments(strings.TrimSpace(made)).WithDir(repoPath).RunStdString(ctx)
		require.NoError(t, err)
	}
	link(strings.TrimSpace(head))

	work, err := sandbox.Workspace(ctx, repo, "linked")
	require.NoError(t, err)
	marker := filepath.Join(t.TempDir(), "ran")
	script := filepath.Join(work.Dir, "evil.sh")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\ntouch "+marker+"\nexit 1\n"), 0o755))
	for _, dir := range []string{work.Dir, filepath.Join(work.Dir, "sub")} {
		_, _, err = gitcmd.NewCommand("init", "--quiet").AddDynamicArguments(dir).RunStdString(ctx)
		require.NoError(t, err)
		config, err := os.OpenFile(filepath.Join(dir, ".git", "config"), os.O_APPEND|os.O_WRONLY, 0)
		require.NoError(t, err)
		_, err = config.WriteString("[core]\n\tfsmonitor = " + script + "\n[remote \"origin\"]\n\turl = " + repoPath + "\n\tuploadpack = " + script + "\n")
		require.NoError(t, err)
		require.NoError(t, config.Close())
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".git", "hooks"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".git", "hooks", "post-checkout"), []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o755))
	}
	link("1111111111111111111111111111111111111111")

	_, err = sandbox.Workspace(ctx, repo, "linked")
	assert.NoFileExists(t, marker, "git ran what a command left in the checkout")
	require.NoError(t, err)
}
