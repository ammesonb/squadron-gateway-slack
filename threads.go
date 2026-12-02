package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
)

// conversation holds the Slack destination shared by a mission thread
// (a chain of Squadron runs). Root is a Slack channel/timestamp reference.
// g.mu protects its fields and map membership; mu serializes complete Slack
// operations, including I/O, so root creation and attachment cannot overlap.
type conversation struct {
	mu          sync.Mutex
	Root        string          `json:"root,omitempty"`
	Requester   string          `json:"requester,omitempty"`
	Missions    []missionEntry  `json:"missions,omitempty"`
	RootText    string          `json:"root_text,omitempty"`
	RootBlocks  json.RawMessage `json:"root_blocks,omitempty"`
	FooterDirty bool            `json:"footer_dirty,omitempty"`
}

type missionEntry struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
	URL  string `json:"url,omitempty"`
}

// rememberMission keeps one entry per run, in first-seen order.
func (g *slackGateway) rememberMission(threadID, missionID, name, runURL string) {
	if threadID == "" || missionID == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	c := g.conversations[g.resolveThreadLocked(threadID)]
	if c == nil {
		c = &conversation{}
		g.conversations[g.resolveThreadLocked(threadID)] = c
	}
	for i := range c.Missions {
		m := &c.Missions[i]
		if m.ID != missionID {
			continue
		}
		changed := false
		if name != "" && m.Name != name {
			m.Name = name
			changed = true
		}
		if runURL != "" && m.URL != runURL {
			m.URL = runURL
			changed = true
		}
		if changed {
			c.FooterDirty = true
			g.writeCheckpointLocked()
		}
		return
	}
	c.Missions = append(c.Missions, missionEntry{ID: missionID, Name: name, URL: runURL})
	c.FooterDirty = true
	g.writeCheckpointLocked()
}

// rememberRootContent retains the body separately so footer updates preserve it.
func (g *slackGateway) rememberRootContent(root, text string, blocks json.RawMessage) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, c := range g.conversations {
		if c.Root == root {
			c.RootText, c.RootBlocks, c.FooterDirty = text, append(json.RawMessage(nil), blocks...), false
			g.writeCheckpointLocked()
			return
		}
	}
}

// refreshRoot updates a changed mission list while retaining the root body.
// The caller holds the conversation lock through the Slack update.
func (g *slackGateway) refreshRoot(ctx context.Context, threadID string) error {
	g.mu.Lock()
	c := g.conversations[g.resolveThreadLocked(threadID)]
	if c == nil || c.Root == "" || !c.FooterDirty {
		g.mu.Unlock()
		return nil
	}
	root, text, blocks, client := c.Root, c.RootText, c.RootBlocks, g.client
	g.mu.Unlock()
	channel, ts := splitSlackThreadRef(root)
	if _, _, _, err := client.UpdateMessageContext(ctx, channel, ts, messageOptions(text, blocks, g.requestLines(root))...); err != nil {
		return fmt.Errorf("update mission list: %w", err)
	}
	g.rememberRootContent(root, text, blocks)
	return nil
}

// lookupConversation returns a stable pointer, not a routing guarantee. Release
// g.mu before the caller waits for c.mu: an active post may need g.mu to finish.
func (g *slackGateway) lookupConversation(threadID string) (string, *conversation) {
	g.mu.Lock()
	defer g.mu.Unlock()
	resolvedThread := g.resolveThreadLocked(threadID)
	c := g.conversations[resolvedThread]
	if c == nil {
		c = &conversation{}
		g.conversations[resolvedThread] = c
	}
	return resolvedThread, c
}

// withConversation holds the selected conversation lock for the complete
// operation and releases it on return or panic. The operation runs without
// g.mu held, so it can read and persist gateway state while posting.
func (g *slackGateway) withConversation(threadID, rootID string, operation func() error) error {
	if threadID == "" {
		if rootID != "" {
			return fmt.Errorf("root_message_id requires a Squadron thread ID")
		}
		return operation()
	}
	for {
		resolvedThread, c := g.lookupConversation(threadID)

		c.mu.Lock()
		g.mu.Lock()
		// Another operation may have attached A to B while this post waited
		// for A's lock. Retry under B's lock before using the new destination.
		if g.resolveThreadLocked(threadID) != resolvedThread {
			g.mu.Unlock()
			c.mu.Unlock()
			continue
		}
		if rootID != "" {
			if err := g.associateRootLocked(threadID, rootID); err != nil {
				g.mu.Unlock()
				c.mu.Unlock()
				return err
			}
		}
		// This call may have attached A to B above. We still hold A's lock,
		// which cannot serialize this post with operations already using B.
		changed := g.resolveThreadLocked(threadID) != resolvedThread
		g.mu.Unlock()
		if changed {
			// Attachment selected another conversation. Release the old lock
			// before acquiring its destination's lock, avoiding cross-root waits.
			c.mu.Unlock()
			continue
		}
		defer c.mu.Unlock()
		return operation()
	}
}

func (g *slackGateway) threadForMissionThread(missionThreadID string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if c := g.conversations[g.resolveThreadLocked(missionThreadID)]; c != nil {
		return c.Root
	}
	return ""
}

// startThread creates the root for a question-first conversation.
// The caller holds the mission thread's conversation lock.
func (g *slackGateway) startThread(ctx context.Context, missionThreadID, title string) (string, error) {
	g.mu.Lock()
	client, channel := g.client, g.channelID
	g.mu.Unlock()
	if client == nil {
		return "", fmt.Errorf("slack client not initialized")
	}
	posted, ts, err := client.PostMessageContext(ctx, channel, messageOptions(title, nil, g.threadLines(missionThreadID))...)
	if err != nil {
		return "", fmt.Errorf("post thread root: %w", err)
	}
	root := slackThreadRef(posted, ts)
	g.rememberThread(missionThreadID, root)
	g.rememberRootContent(root, title, nil)
	return root, nil
}

// rememberThread records a newly posted root and its reverse lookup together.
// The caller holds the conversation lock from root selection through recording
// so another post cannot create a second root or attach this thread meanwhile.
func (g *slackGateway) rememberThread(missionThreadID, root string) {
	if missionThreadID == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	c := g.conversations[g.resolveThreadLocked(missionThreadID)]
	if c == nil {
		c = &conversation{}
		g.conversations[g.resolveThreadLocked(missionThreadID)] = c
	}
	g.setConversationRootLocked(missionThreadID, c, root)
	g.writeCheckpointLocked()
}

// setConversationRootLocked keeps the root index aligned with its owning record.
func (g *slackGateway) setConversationRootLocked(threadID string, c *conversation, root string) {
	delete(g.conversationRoots, c.Root)
	c.Root = root
	if root != "" {
		g.conversationRoots[root] = g.resolveThreadLocked(threadID)
	}
}

// slackThreadRef includes the channel because Slack timestamps are only
// unique within a conversation.
func slackThreadRef(channel, ts string) string { return channel + "/" + ts }

func splitSlackThreadRef(ref string) (channel, ts string) {
	channel, ts, _ = strings.Cut(ref, "/")
	return channel, ts
}

// rememberRequest publishes the root and requester together under g.mu, so
// lookups cannot see partial state. The caller holds the conversation lock
// through posting and recording to keep concurrent messages on that root.
func (g *slackGateway) rememberRequest(missionThreadID, root, userID string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	c := g.conversations[g.resolveThreadLocked(missionThreadID)]
	if c == nil {
		c = &conversation{}
		g.conversations[g.resolveThreadLocked(missionThreadID)] = c
	}
	g.setConversationRootLocked(missionThreadID, c, root)
	c.Requester = userID
	g.writeCheckpointLocked()
}

// requestLines preserves the gateway-owned attribution when a root is replaced.
func (g *slackGateway) requestLines(root string) string {
	if root == "" {
		return ""
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, c := range g.conversations {
		if c.Root != root {
			continue
		}
		return conversationLines(c)
	}
	return ""
}

func (g *slackGateway) threadLines(threadID string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return conversationLines(g.conversations[g.resolveThreadLocked(threadID)])
}

func conversationLines(c *conversation) string {
	if c == nil {
		return ""
	}
	var lines []string
	for _, m := range c.Missions {
		lines = append(lines, missionLine(m.Name, m.ID, m.URL))
	}
	if c.Requester != "" {
		lines = append(lines, requesterText(c.Requester))
	}
	return strings.Join(lines, "\n")
}

// missionLine renders a supplied run link, or plain attribution when absent.
func missionLine(name, missionID, runURL string) string {
	if name == "" {
		name = missionID
	}
	if runURL != "" {
		return "*<" + runURL + "|" + name + ">*"
	}
	if name == missionID {
		return "Run `" + missionID + "`"
	}
	return "*" + name + "* (run `" + missionID + "`)"
}

func requesterText(user string) string {
	return "Requester: <@" + user + ">"
}
