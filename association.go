package main

import (
	"fmt"
	"strings"
)

// Resolve the saved conversation record for this Squadron thread. Call with g.mu held.
func (g *slackGateway) conversationKeyLocked(threadID string) string {
	if target := g.conversationAliases[threadID]; target != "" {
		return target
	}
	return threadID
}

// associateRootLocked records the optional destination as part of opening a
// conversation operation. The current conversation lock and g.mu are already held.
func (g *slackGateway) associateRootLocked(threadID, root string) error {
	channel, ts := splitSlackThreadRef(root)
	if channel == "" || ts == "" || strings.Contains(ts, "/") {
		return fmt.Errorf("root_message_id must be <channel>/<ts>")
	}
	current := g.conversations[g.conversationKeyLocked(threadID)]
	if current != nil && current.Root == root {
		return nil
	}
	if g.conversationAliases[threadID] != "" {
		return fmt.Errorf("Squadron thread is already associated with root %q", current.Root)
	}
	targetKey := g.conversationRoots[root]
	if targetKey == "" {
		return fmt.Errorf("unknown root_message_id %q; restore the gateway checkpoint before posting", root)
	}
	g.conversationAliases[threadID] = targetKey
	if err := g.writeCheckpointLocked(); err != nil {
		delete(g.conversationAliases, threadID)
		return fmt.Errorf("persist conversation association: %w", err)
	}
	return nil
}
