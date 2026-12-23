// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package modelmigration

import (
	"context"
	"fmt"

	"gitea.dev/modelmigration/base"
	"gitea.dev/modules/log"
)

// The agent migrations were first numbered from 358, which upstream then used for its own, so they
// now follow upstream's. A database migrated under the old numbers has the agent tables and lacks
// what upstream's migrations of the same numbers do.
const (
	agentOldFirstID int64 = 358
	agentFirstID    int64 = 390
	agentLastID     int64 = 415
)

// newAgentMigration skips what a database migrated under the old numbers already has: the table of
// the last agent migration exists before the first one runs only there.
func newAgentMigration(idNumber int64, desc string, fn func(context.Context, base.EngineMigration) error) *migration {
	return newMigration(idNumber, desc, func(ctx context.Context, x base.EngineMigration) error {
		if done, err := x.IsTableExist("agent_mcp_server"); err != nil || done {
			return err
		}
		return fn(ctx, x)
	})
}

// isOldAgentNumbering reports whether a database stands at a version of the old agent numbers. The
// column is what upstream's own migration 358 adds, so its absence tells the two numberings apart.
func isOldAgentNumbering(ctx context.Context, x base.EngineMigration, version int64) (bool, error) {
	if version <= agentOldFirstID || version > agentOldFirstID+agentLastID-agentFirstID+1 {
		return false, nil
	}
	if exist, err := x.IsTableExist("agent_provider"); err != nil || !exist {
		return false, err
	}
	upstream, err := x.Dialect().IsColumnExist(x.DB(), ctx, "auth_token", "previous_token_hash")
	return !upstream, err
}

// adoptOldAgentNumbering finishes the agent migrations of such a database under their old numbers,
// then hands it back at the version upstream's migrations continue from.
func adoptOldAgentNumbering(ctx context.Context, x base.EngineMigration, migrations []*migration, current *Version) error {
	old, err := isOldAgentNumbering(ctx, x, current.Version)
	if err != nil || !old {
		return err
	}
	log.Info("Migration: the agent tables carry their old numbers (version %d), so upstream's migrations run from %d", current.Version, agentOldFirstID)
	shift := agentFirstID - agentOldFirstID
	for _, m := range getPendingMigrations(current.Version+shift, migrations) {
		if m.idNumber > agentLastID {
			break
		}
		if err := m.Migrate(ctx, x); err != nil {
			return fmt.Errorf("migration[%d]: %s failed: %w", m.idNumber, m.description, err)
		}
		current.Version = migrationIDNumberToDBVersion(m.idNumber - shift)
		if _, err := x.ID(1).Update(current); err != nil {
			return err
		}
	}
	current.Version = agentOldFirstID
	_, err = x.ID(1).Update(current)
	return err
}
