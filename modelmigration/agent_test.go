// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package modelmigration

import (
	"testing"

	"gitea.dev/modelmigration/migrationtest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"xorm.io/xorm/names"
)

func TestMain(m *testing.M) {
	migrationtest.MainTest(m)
}

func TestAdoptOldAgentNumbering(t *testing.T) {
	type AgentProvider struct {
		ID   int64
		Name string
	}
	type AuthToken struct {
		ID string `xorm:"pk"`
	}
	x, cleanup := migrationtest.PrepareTestEnv(t, 0, new(AgentProvider), new(AuthToken), new(Version))
	defer cleanup()
	if x == nil || t.Failed() {
		return
	}
	x.SetMapper(names.GonicMapper{})
	_, err := x.Insert(&AgentProvider{Name: "kept"})
	require.NoError(t, err)
	current := &Version{Version: 383} // one short of the last old number
	_, err = x.Insert(current)
	require.NoError(t, err)

	require.NoError(t, adoptOldAgentNumbering(t.Context(), x, prepareMigrationTasks(), current))
	stored, err := GetCurrentDBVersion(x)
	require.NoError(t, err)
	assert.Equal(t, agentOldFirstID, stored)
	exist, err := x.IsTableExist("agent_mcp_server")
	require.NoError(t, err)
	assert.True(t, exist)
	count, err := x.Count(&AgentProvider{Name: "kept"})
	require.NoError(t, err)
	assert.EqualValues(t, 1, count)

	// the agent migrations leave a database alone that already has all of them
	ran := newAgentMigration(agentFirstID, "", nil)
	require.NoError(t, ran.Migrate(t.Context(), x))

	// a database that followed upstream's numbers keeps its version
	_, err = x.Exec("ALTER TABLE auth_token ADD COLUMN previous_token_hash VARCHAR(255)")
	require.NoError(t, err)
	current.Version = 384
	require.NoError(t, adoptOldAgentNumbering(t.Context(), x, prepareMigrationTasks(), current))
	assert.EqualValues(t, 384, current.Version)
}
