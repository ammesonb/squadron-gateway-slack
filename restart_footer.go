package main

import (
	"context"
	"encoding/json"
	"log"

	"github.com/slack-go/slack"
)

// rootMessageOptions adds the gateway's restart control to the root only.
// Mission-supplied content stays separate so edits cannot erase the control.
func (g *slackGateway) rootMessageOptions(threadID, text string, blocks json.RawMessage) []slack.MsgOption {
	lines := g.threadLines(threadID)
	if g.mcp == nil || threadID == "" {
		return messageOptions(text, blocks, lines)
	}
	button := slack.NewButtonBlockElement(restartAction, threadID, slack.NewTextBlockObject(slack.PlainTextType, "Restart mission", false, false))
	return messageOptions(text, blocks, lines, slack.NewActionBlock("sq-restart-footer", button))
}

func (g *slackGateway) optionsForEditedMessage(root, text string, blocks json.RawMessage) []slack.MsgOption {
	g.mu.Lock()
	threadID := ""
	for id, c := range g.conversations {
		if c.Root == root {
			threadID = id
			break
		}
	}
	g.mu.Unlock()
	if threadID != "" {
		return g.rootMessageOptions(threadID, text, blocks)
	}
	return messageOptions(text, blocks, "")
}

// refreshRestartControls makes saved roots actionable after an upgrade. Use
// the normal conversation lock so a concurrent mission update remains intact.
func (g *slackGateway) refreshRestartControls(ctx context.Context) {
	g.mu.Lock()
	var threads []string
	for thread, c := range g.conversations {
		if c.Root != "" && len(c.Missions) > 0 {
			threads = append(threads, thread)
		}
	}
	g.mu.Unlock()
	for _, thread := range threads {
		if ctx.Err() != nil {
			return
		}
		unlock := g.lockConversation(thread)
		g.mu.Lock()
		g.conversations[thread].FooterDirty = true
		g.mu.Unlock()
		if err := g.refreshRoot(ctx, thread); err != nil {
			log.Printf("restore restart control: %v", err)
		}
		unlock()
	}
}
