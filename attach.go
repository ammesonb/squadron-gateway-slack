package main

import (
	"fmt"
	"strings"

	gatewaysdk "github.com/mlund01/squadron-gateway-sdk"
)

// Aliases always point directly to a canonical conversation. Call with g.mu held.
func (g *slackGateway) conversationKeyLocked(threadID string) string {
	if target := g.conversationAliases[threadID]; target != "" {
		return target
	}
	return threadID
}

// attachConversation changes only future routing; existing messages and pending
// questions retain their original destinations. Known roots preserve their body,
// requester and mission list without requiring additional Slack read scopes.
func (g *slackGateway) attachConversation(req gatewaysdk.PostMessageRequest, root string) (string, error) {
	if req.ThreadID == "" {
		return "", fmt.Errorf("attaching requires a mission thread ID")
	}
	channel, ts := splitSlackThreadRef(root)
	if channel == "" || ts == "" || strings.Contains(ts, "/") {
		return "", fmt.Errorf("attach_root must be <channel>/<ts>")
	}
	// Serialize attachments before taking either conversation lock, preventing
	// opposite attachments from each holding the other's destination lock.
	g.attachMu.Lock()
	defer g.attachMu.Unlock()
	unlockSource := g.lockConversation(req.ThreadID)
	defer unlockSource()
	g.mu.Lock()
	sourceKey := g.conversationKeyLocked(req.ThreadID)
	targetKey := ""
	for key, c := range g.conversations {
		if c.Root == root && g.conversationKeyLocked(key) == key {
			targetKey = key
			break
		}
	}
	g.mu.Unlock()
	if targetKey == "" {
		return "", fmt.Errorf("unknown conversation root %q; restore the gateway checkpoint before attaching", root)
	}
	if sourceKey != targetKey {
		unlockTarget := g.lockConversation(targetKey)
		defer unlockTarget()
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	source, target := g.conversations[sourceKey], g.conversations[targetKey]
	oldMissions := append([]missionEntry(nil), target.Missions...)
	oldDirty := target.FooterDirty
	oldAliases := make(map[string]string, len(g.conversationAliases))
	for k, v := range g.conversationAliases {
		oldAliases[k] = v
	}
	merge := func(m missionEntry) {
		if m.ID == "" {
			return
		}
		for i := range target.Missions {
			if target.Missions[i].ID == m.ID {
				if m.Name != "" {
					target.Missions[i].Name = m.Name
				}
				if m.URL != "" {
					target.Missions[i].URL = m.URL
				}
				return
			}
		}
		target.Missions = append(target.Missions, m)
	}
	for _, m := range source.Missions {
		merge(m)
	}
	merge(missionEntry{ID: req.MissionID, URL: req.RunURL})
	if sourceKey != targetKey {
		// Related runs already sharing the source remain together after attachment.
		for key, dest := range g.conversationAliases {
			if dest == sourceKey {
				g.conversationAliases[key] = targetKey
			}
		}
		g.conversationAliases[sourceKey] = targetKey
	}
	target.FooterDirty = true
	if err := g.writeCheckpointLocked(); err != nil {
		target.Missions, target.FooterDirty = oldMissions, oldDirty
		g.conversationAliases = oldAliases
		return "", fmt.Errorf("persist conversation attachment: %w", err)
	}
	return root, nil
}
