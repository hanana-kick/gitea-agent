// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package v29

import (
	"testing"

	"gitea.dev/modelmigration/migrationtest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAddAgentConversationAutopilotSet(t *testing.T) {
	x, cleanup := migrationtest.PrepareTestEnv(t, 0, new(agentConversationV412))
	defer cleanup()
	if x == nil || t.Failed() {
		return
	}
	_, err := x.Insert([]agentConversationV412{
		{Kind: "server", Title: "never chose"},
		{Kind: "server", Title: "turned it on", Autopilot: true},
	})
	require.NoError(t, err)

	require.NoError(t, AddAgentConversationAutopilotSet(t.Context(), x))

	var set []bool
	require.NoError(t, x.Table("agent_conversation").Asc("id").Cols("autopilot_set").Find(&set))
	assert.Equal(t, []bool{false, true}, set)
}
