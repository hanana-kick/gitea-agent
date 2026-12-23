// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	agent_model "gitea.dev/models/agent"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unittest"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/git/gitrepo"
	"gitea.dev/modules/json"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The file tools read the repository of the session, with the rights of the user who asked:
// the model is told why it cannot read something instead of being handed a failure.
func TestFileToolsReadTheSessionRepository(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := context.Background()
	session := Session{Kind: agent_model.ConversationKindRepository, RepoID: 1}
	owner := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})

	listed, err := listFilesTool{}.Run(ctx, owner, session, `{}`)
	require.NoError(t, err)
	assert.Contains(t, listed, "README.md")

	read, err := readFileTool{}.Run(ctx, owner, session, `{"path":"README.md"}`)
	require.NoError(t, err)
	assert.Contains(t, read, "`README.md` at master")
	assert.Contains(t, read, "README", "the file's own text comes back with it")

	past, err := readFileTool{}.Run(ctx, owner, session, `{"path":"README.md","start_line":900}`)
	require.NoError(t, err)
	assert.Contains(t, past, "is past the end")

	// a path nothing stands at is an answer, not a failure: the model can try another one
	missing, err := readFileTool{}.Run(ctx, owner, session, `{"path":"docs/nope.md"}`)
	require.NoError(t, err)
	assert.Contains(t, missing, "There is nothing at")

	// a directory is not a file, and the answer says what to read it with instead
	directory, err := readFileTool{}.Run(ctx, owner, session, `{"path":"."}`)
	require.NoError(t, err)
	assert.Contains(t, directory, "is a directory")
	assert.Contains(t, directory, listFilesToolName)

	// a session that is not bound to a repository has nothing to read
	unbound, err := listFilesTool{}.Run(ctx, owner, Session{Kind: agent_model.ConversationKindServer}, `{}`)
	require.NoError(t, err)
	assert.Contains(t, unbound, "not bound to a repository")
}

// The end of a file larger than one answer is read by its lines, and an answer that stops early says
// where to go on.
func TestReadFileReachesTheEndOfALargeFile(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := context.Background()
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	owner := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	session := Session{Kind: agent_model.ConversationKindRepository, RepoID: repo.ID}
	// the fixture hooks exec the built binary with a config a unit test never has
	require.NoError(t, os.RemoveAll(filepath.Join(gitrepo.RepoLocalPath(repo), "hooks")))
	var content strings.Builder
	for n := range 2000 {
		fmt.Fprintf(&content, "this is line %d\n", n+1)
	}
	args, err := json.Marshal(map[string]any{
		"branch": "large-file", "message": "docs: add a large file",
		"files": []map[string]string{{"path": "large.md", "content": content.String()}},
	})
	require.NoError(t, err)
	_, err = commitFilesTool{}.Run(ctx, owner, session, string(args))
	require.NoError(t, err)

	read, err := readFileTool{}.Run(ctx, owner, session, `{"path":"large.md","ref":"large-file","start_line":1500,"end_line":1501}`)
	require.NoError(t, err)
	assert.Contains(t, read, "lines 1500-1501 of 2000")
	assert.True(t, strings.HasSuffix(read, "\n\nthis is line 1500\nthis is line 1501\n"), read)

	whole, err := readFileTool{}.Run(ctx, owner, session, `{"path":"large.md","ref":"large-file"}`)
	require.NoError(t, err)
	next := regexp.MustCompile(`go on from start_line (\d+)`).FindStringSubmatch(whole)
	require.Len(t, next, 2, whole[:200])
	assert.NotContains(t, whole, "this is line "+next[1]+"\n")
	rest, err := readFileTool{}.Run(ctx, owner, session, `{"path":"large.md","ref":"large-file","start_line":`+next[1]+`}`)
	require.NoError(t, err)
	assert.Contains(t, rest, "\n\nthis is line "+next[1]+"\n")
}

// A user who may not read the repository reads nothing through the agent either.
func TestFileToolsReadWithTheUsersRights(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := context.Background()
	session := Session{Kind: agent_model.ConversationKindRepository, RepoID: 2}
	stranger := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 4})

	out, err := readFileTool{}.Run(ctx, stranger, session, `{"path":"README.md"}`)
	require.NoError(t, err)
	assert.Contains(t, out, "You cannot read the code of user2/repo2.")
}
