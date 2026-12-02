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

// associateRoot persists the destination used for this thread's subsequent messages.
// It acquires its own locks; callers must not hold g.mu or a conversation lock.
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
