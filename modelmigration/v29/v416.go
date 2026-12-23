// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package v29

import (
	"context"

	"gitea.dev/modelmigration/base"

	"xorm.io/xorm"
)

type agentConversationV416 struct {
	ID           int64 `xorm:"pk autoincr"`
	Autopilot    bool  `xorm:"NOT NULL DEFAULT false"`
	AutopilotSet bool  `xorm:"NOT NULL DEFAULT false"`
}

func (agentConversationV416) TableName() string {
	return "agent_conversation"
}

// AddAgentConversationAutopilotSet tells a session that turned autopilot off from one that never
// chose. Off was the default and had no effect, so only the sessions that turned it on chose.
func AddAgentConversationAutopilotSet(_ context.Context, x base.EngineMigration) error {
	if _, err := x.SyncWithOptions(xorm.SyncOptions{
		IgnoreConstrains:  true,
		IgnoreDropIndices: true,
	}, new(agentConversationV416)); err != nil {
		return err
	}
	_, err := x.Where("autopilot = ?", true).Cols("autopilot_set").Update(&agentConversationV416{AutopilotSet: true})
	return err
}
