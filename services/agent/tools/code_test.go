// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package tools

import (
	"context"
	"testing"

	agent_model "gitea.dev/models/agent"
	"gitea.dev/models/unittest"
	user_model "gitea.dev/models/user"
	code_indexer "gitea.dev/modules/indexer/code"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCodeReadsTheRepositoryHistory(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := context.Background()
	owner := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	session := Session{Kind: agent_model.ConversationKindRepository, RepoID: 1}

	listed, err := listCommitsTool{}.Run(ctx, owner, session, `{}`)
	require.NoError(t, err)
	assert.Contains(t, listed, "Initial commit")

	commits, err := listCommitsTool{}.Run(ctx, owner, session, `{"path":"README.md"}`)
	require.NoError(t, err)
	assert.Contains(t, commits, "Initial commit")

	branches, err := listBranchesTool{}.Run(ctx, owner, session, `{}`)
	require.NoError(t, err)
	assert.Contains(t, branches, "master (the default branch)")
	assert.Contains(t, branches, "branch2")
}

func TestSearchFindsWhereThingsAreWritten(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := context.Background()
	owner := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	session := Session{Kind: agent_model.ConversationKindRepository, RepoID: 1}

	found, err := searchCodeTool{}.Run(ctx, owner, session, `{"keyword":"Description for repo1"}`)
	require.NoError(t, err)
	assert.Contains(t, found, "README.md")

	missing, err := searchCodeTool{}.Run(ctx, owner, session, `{"keyword":"quantum-widget-macro"}`)
	require.NoError(t, err)
	assert.Contains(t, missing, "Nothing in user2/repo1")
}

func TestCommitIsRefusedWhereItMustNotLand(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := context.Background()
	owner := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	session := Session{Kind: agent_model.ConversationKindRepository, RepoID: 1}

	// the default branch is not for an agent to write to
	refused, err := commitFilesTool{}.Run(ctx, owner, session, `{"branch":"master","message":"docs: x","files":[{"path":"NOTES.md","content":"x"}]}`)
	require.NoError(t, err)
	assert.Contains(t, refused, "default branch")

	// a call without the branch and message is answered rather than run
	missing, err := commitFilesTool{}.Run(ctx, owner, session, `{"branch":"agent/notes"}`)
	require.NoError(t, err)
	assert.Contains(t, missing, "The branch and message arguments are required.")
}

// The search tool answers from what the instance indexed when it can, and from the files when it
// cannot: an instance that runs no index, and a search narrowed to a path, read the files.
func TestSearchCodeReadsTheFilesWhenNoIndexAnswers(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := context.Background()
	session := Session{Kind: agent_model.ConversationKindRepository, RepoID: 1}
	owner := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})

	assert.False(t, indexedSearch(ctx, ""), "an instance without a code index answered from one")
	assert.False(t, indexedSearch(ctx, "services/"), "a search narrowed to a path was answered from the index")

	found, err := searchCodeTool{}.Run(ctx, owner, session, `{"keyword":"Description"}`)
	require.NoError(t, err)
	assert.Contains(t, found, "README.md:3:", "the line the word is on is not named")
	assert.Contains(t, found, "Description for repo1")

	inFile, err := searchCodeTool{}.Run(ctx, owner, session, `{"keyword":"description","path":"README.md"}`)
	require.NoError(t, err)
	assert.Contains(t, inFile, "README.md:3:")

	nothing, err := searchCodeTool{}.Run(ctx, owner, session, `{"keyword":"surely-not-in-this-fixture"}`)
	require.NoError(t, err)
	assert.Contains(t, nothing, "Nothing in")
}

// A line is named once however often it matches, and a file found by its name alone is still named.
func TestMatchedLinesNamesEachLineOnce(t *testing.T) {
	result := &code_indexer.Result{Filename: "a.go", Content: "x\n  drift = drift\n\ndrift", ContentMatches: []code_indexer.MatchRange{
		{Start: 4, End: 9}, {Start: 12, End: 17}, {Start: 19, End: 24},
	}}
	assert.Equal(t, []string{"a.go:2: drift = drift", "a.go:4: drift"}, matchedLines(result))
	assert.Equal(t, []string{"drift.go"}, matchedLines(&code_indexer.Result{Filename: "drift.go"}))
}
