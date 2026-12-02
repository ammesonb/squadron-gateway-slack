package main

import (
	"fmt"
	"strings"
)

// Resolve a Squadron thread to its canonical destination. Call with g.mu held.
func (g *slackGateway) resolveThreadLocked(threadID string) string {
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
	rootThread := g.conversationRoots[root]
	if rootThread == "" {
		return fmt.Errorf("unknown root_message_id %q; restore the gateway checkpoint before posting", root)
	}
	resolvedRootThread := g.resolveThreadLocked(rootThread)
	// Resolve existing attachments too: repeating the same destination is valid.
	currentThread := g.resolveThreadLocked(threadID)
	if currentThread == resolvedRootThread {
		return nil
	}
	if g.conversationAliases[threadID] != "" {
		return fmt.Errorf("Squadron thread is already associated with root %q", g.conversations[currentThread].Root)
	}

	threadsToReassign := g.reassignAttachedThreadsLocked(threadID, resolvedRootThread)
	g.conversationAliases[threadID] = resolvedRootThread
	if err := g.writeCheckpointLocked(); err != nil {
		delete(g.conversationAliases, threadID)
		for _, attachedThread := range threadsToReassign {
			g.conversationAliases[attachedThread] = threadID
		}
		return fmt.Errorf("persist conversation association: %w", err)
	}
	return nil
}

// reassignAttachedThreadsLocked keeps aliases direct: if A -> C and C attaches
// to D, change A -> D too. Hold C's conversation lock and g.mu so posts using
// that destination finish before it changes. Return affected threads for rollback.
func (g *slackGateway) reassignAttachedThreadsLocked(currentThread, resolvedRootThread string) []string {
	var threadsToReassign []string
	for thread, rootThread := range g.conversationAliases {
		if rootThread == currentThread {
			threadsToReassign = append(threadsToReassign, thread)
			g.conversationAliases[thread] = resolvedRootThread
		}
	}
	return threadsToReassign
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
