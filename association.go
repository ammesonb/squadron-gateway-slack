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
	targetKey := g.conversationRoots[root]
	if targetKey == "" {
		return fmt.Errorf("unknown root_message_id %q; restore the gateway checkpoint before posting", root)
	}
	targetKey = g.conversationKeyLocked(targetKey)
	currentKey := g.conversationKeyLocked(threadID)
	if currentKey == targetKey {
		return nil
	}
	if g.conversationAliases[threadID] != "" {
		return fmt.Errorf("Squadron thread is already associated with root %q", g.conversations[currentKey].Root)
	}

	// Threads sharing this conversation move together. Its lock is held, so
	// their queued operations will recheck and acquire the new destination.
	previous := make(map[string]string)
	for source, target := range g.conversationAliases {
		if target == threadID {
			previous[source] = target
			g.conversationAliases[source] = targetKey
		}
	}
	g.conversationAliases[threadID] = targetKey
	if err := g.writeCheckpointLocked(); err != nil {
		delete(g.conversationAliases, threadID)
		for source, target := range previous {
			g.conversationAliases[source] = target
		}
		return fmt.Errorf("persist conversation association: %w", err)
	}
	return nil
}

// canonicalThread follows checkpoint aliases independently of map iteration
// order. Reject cycles instead of restoring an unusable routing destination.
func canonicalThread(aliases map[string]string, source string) string {
	seen := make(map[string]bool)
	for aliases[source] != "" {
		if seen[source] {
			return ""
		}
		seen[source] = true
		source = aliases[source]
	}
	return source
}
