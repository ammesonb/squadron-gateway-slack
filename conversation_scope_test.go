package main

import (
	"fmt"
	"testing"
)

func TestWithConversationReleasesLockAfterOperation(t *testing.T) {
	for _, outcome := range []string{"success", "error", "panic"} {
		t.Run(outcome, func(t *testing.T) {
			g := newSlackGateway()
			sentinel := fmt.Errorf("operation failed")
			called := false
			var err error
			var recovered any
			func() {
				defer func() { recovered = recover() }()
				err = g.withConversation("thread", "", func() error {
					called = true
					// State access remains available while the operation holds c.mu.
					_, c := g.lookupConversation("thread")
					if c.mu.TryLock() {
						c.mu.Unlock()
						t.Fatal("operation ran without the conversation lock")
					}
					switch outcome {
					case "error":
						return sentinel
					case "panic":
						panic(sentinel)
					}
					return nil
				})
			}()
			if !called || (outcome == "error" && err != sentinel) || (outcome != "error" && err != nil) {
				t.Fatalf("callback result lost: called=%v err=%v", called, err)
			}
			if (outcome == "panic" && recovered != sentinel) || (outcome != "panic" && recovered != nil) {
				t.Fatalf("unexpected panic result: %v", recovered)
			}
			_, c := g.lookupConversation("thread")
			if !c.mu.TryLock() {
				t.Fatal("operation left the conversation locked")
			}
			c.mu.Unlock()
		})
	}
}

func TestWithConversationRejectsAttachmentBeforeExecutingOperation(t *testing.T) {
	g := newSlackGateway()
	called := false
	err := g.withConversation("thread", "CUNKNOWN/123.456", func() error {
		called = true
		return nil
	})
	if err == nil || called {
		t.Fatalf("invalid attachment executed operation: called=%v err=%v", called, err)
	}
	_, c := g.lookupConversation("thread")
	if !c.mu.TryLock() {
		t.Fatal("invalid attachment left the conversation locked")
	}
	c.mu.Unlock()
}
