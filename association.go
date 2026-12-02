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
// conversation operation. Hold the incoming conversation lock and g.mu.
// Example: A -> D, incoming D, requested root owned by C. Resolve D and C,
// then attach D -> C and update A -> C. If A already points to C, it stays there.
func (g *slackGateway) associateRootLocked(threadToAttach, root string) error {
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
	resolvedIncomingThread := g.resolveThreadLocked(threadToAttach)
	if resolvedIncomingThread == resolvedRootThread {
		return nil
	}
	if g.conversationAliases[threadToAttach] != "" {
		return fmt.Errorf("Squadron thread is already associated with root %q", g.conversations[resolvedIncomingThread].Root)
	}

	threadsToReassign := g.reassignAttachedThreadsLocked(threadToAttach, resolvedRootThread)
	g.conversationAliases[threadToAttach] = resolvedRootThread
	if err := g.writeCheckpointLocked(); err != nil {
		delete(g.conversationAliases, threadToAttach)
		for _, attachedThread := range threadsToReassign {
			g.conversationAliases[attachedThread] = threadToAttach
		}
		return fmt.Errorf("persist conversation association: %w", err)
	}
	return nil
}

// reassignAttachedThreadsLocked keeps aliases direct: with A -> D, attaching
// D to C also changes A -> C. Hold the previous destination's conversation lock
// and g.mu so its posts finish first. Return affected threads for rollback.
func (g *slackGateway) reassignAttachedThreadsLocked(previousRootThread, resolvedRootThread string) []string {
	var threadsToReassign []string
	for thread, rootThread := range g.conversationAliases {
		if rootThread == previousRootThread {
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
