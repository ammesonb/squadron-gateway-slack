package main

import (
	"fmt"
	"strings"
)

// An association selects a saved conversation record directly; it does not
// follow or modify the associations of other Squadron threads. Call with g.mu held.
func (g *slackGateway) conversationKeyLocked(threadID string) string {
	if target := g.conversationAliases[threadID]; target != "" {
		return target
	}
	return threadID
}

// associateRoot preserves the selected conversation's content and attribution.
// Only the requesting Squadron thread gains an association; normal posting adds
// its run to the destination's existing mission list.
func (g *slackGateway) associateRoot(threadID, root string) error {
	if threadID == "" {
		return fmt.Errorf("root_message_id requires a Squadron thread ID")
	}
	channel, ts := splitSlackThreadRef(root)
	if channel == "" || ts == "" || strings.Contains(ts, "/") {
		return fmt.Errorf("root_message_id must be <channel>/<ts>")
	}
	unlock := g.lockConversation(threadID)
	defer unlock()
	g.mu.Lock()
	defer g.mu.Unlock()
	current := g.conversations[g.conversationKeyLocked(threadID)]
	if current.Root == root {
		return nil
	}
	if g.conversationAliases[threadID] != "" {
		return fmt.Errorf("Squadron thread is already associated with root %q", current.Root)
	}
	targetKey := ""
	for key, c := range g.conversations {
		if c.Root == root {
			targetKey = key
			break
		}
	}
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
