package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Checkpoints preserve mission-thread conversations and the replay cursor across restarts.
type checkpoint struct {
	Latest        time.Time                `json:"latest"`
	Conversations map[string]*conversation `json:"conversations,omitempty"`
	Aliases       map[string]string        `json:"conversation_aliases,omitempty"`
}

func (g *slackGateway) readCheckpoint() checkpoint {
	if g.checkpointPath == "" {
		return checkpoint{}
	}
	data, err := os.ReadFile(g.checkpointPath)
	if err != nil {
		return checkpoint{}
	}
	var cp checkpoint
	if err := json.Unmarshal(data, &cp); err != nil {
		return checkpoint{}
	}
	return cp
}

// loadCheckpoint fills the gateway's state from the checkpoint file under
// g.mu, so nothing reads half-loaded thread maps.
func (g *slackGateway) loadCheckpoint() {
	cp := g.readCheckpoint()
	g.mu.Lock()
	defer g.mu.Unlock()
	g.latest = cp.Latest
	for source, target := range cp.Aliases {
		if source != target && cp.Conversations[target] != nil && cp.Conversations[target].Root != "" && cp.Aliases[target] == "" {
			g.conversationAliases[source] = target
		}
	}
	for id, c := range cp.Conversations {
		if c != nil {
			g.conversations[id] = c
		}
	}
}

// advanceCheckpoint only moves forward: catch-up and live events can arrive
// out of order, and a step back would replay events already handled.
func (g *slackGateway) advanceCheckpoint(t time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !t.After(g.latest) {
		return
	}
	g.latest = t
	g.writeCheckpointLocked()
}

// writeCheckpointLocked must run under g.mu, in the same critical section
// as the change it persists; otherwise a slower writer could overwrite a
// newer state on disk with its older snapshot.
func (g *slackGateway) writeCheckpointLocked() error {
	if g.checkpointPath == "" {
		return nil
	}
	data, err := json.Marshal(checkpoint{
		Latest:        g.latest,
		Conversations: g.conversations,
		Aliases:       g.conversationAliases,
	})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(g.checkpointPath), 0755); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(g.checkpointPath), ".slack-checkpoint-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err := file.Write(data); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), g.checkpointPath); err != nil {
		return fmt.Errorf("save checkpoint: %w", err)
	}
	return nil
}
