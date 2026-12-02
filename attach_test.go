package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	gatewaysdk "github.com/mlund01/squadron-gateway-sdk"
)

func attachPayload(root string) string { return fmt.Sprintf(`{"attach_root":%q}`, root) }

func TestAttachRoutesAllCommunicationAndSurvivesRestart(t *testing.T) {
	g, calls := editTestGateway(t)
	g.checkpointPath = filepath.Join(t.TempDir(), "gateway.json")
	ctx := context.Background()
	root, err := g.postMessage(ctx, gatewaysdk.PostMessageRequest{ThreadID: "old", MissionID: "old-run", Payload: `{"text":"Saved case"}`})
	if err != nil {
		t.Fatal(err)
	}
	g.rememberRequest("old", root, "UOWNER")
	starter, err := g.postMessage(ctx, gatewaysdk.PostMessageRequest{ThreadID: "new", MissionID: "new-run", Payload: `{"text":"New starter"}`})
	if err != nil {
		t.Fatal(err)
	}
	before := len(calls())
	for i := 0; i < 2; i++ {
		got, err := g.postMessage(ctx, gatewaysdk.PostMessageRequest{ThreadID: "new", MissionID: "new-run", Payload: attachPayload(root)})
		if err != nil || got != root {
			t.Fatalf("attach: %q %v", got, err)
		}
	}
	if len(calls()) != before {
		t.Fatal("attachment sent or edited a Slack message")
	}
	if g.conversations["new"].Root != starter {
		t.Fatal("starter was removed")
	}
	restored := newSlackGateway()
	restored.checkpointPath = g.checkpointPath
	restored.client, restored.channelID = g.client, g.channelID
	restored.loadCheckpoint()
	if restored.threadForMissionThread("new") != root {
		t.Fatal("attachment lost after restart")
	}
	if _, err := restored.postMessage(ctx, gatewaysdk.PostMessageRequest{ThreadID: "new", MissionID: "new-run", Payload: `{"text":"Review ready"}`}); err != nil {
		t.Fatal(err)
	}
	if err := restored.postQuestion(ctx, gatewaysdk.HumanInputRecord{ThreadID: "new", MissionID: "new-run", ToolCallID: "q", Question: "What's next?"}); err != nil {
		t.Fatal(err)
	}
	if err := restored.postNotification(ctx, gatewaysdk.NotificationRecord{ThreadID: "new", MissionID: "next-run", Event: "mission_completed"}); err != nil {
		t.Fatal(err)
	}
	channel, ts := splitSlackThreadRef(root)
	posts := 0
	for _, c := range calls()[before:] {
		if c.method == "chat.postMessage" {
			posts++
			if c.channel != channel || c.threadTS != ts {
				t.Fatalf("escaped saved root: %+v", c)
			}
		}
		if c.method == "chat.update" && c.ts != ts {
			t.Fatalf("edited starter: %+v", c)
		}
	}
	if posts != 3 {
		t.Fatalf("got %d replies, want post, question and notification", posts)
	}
	footer := restored.requestLines(root)
	for _, want := range []string{"old-run", "new-run", "next-run", "UOWNER"} {
		if !strings.Contains(footer, want) {
			t.Fatalf("missing %s in %s", want, footer)
		}
	}
	if strings.Count(footer, "new-run") != 1 {
		t.Fatal("duplicate run after repeated attachment")
	}
	if restored.conversations["old"].RootText != "Saved case" {
		t.Fatal("root body lost")
	}
}

func TestAttachRejectsUnknownRootsAndMixedPayloads(t *testing.T) {
	g, calls := editTestGateway(t)
	g.rememberThread("old", "CROOT/123.456")
	for _, req := range []gatewaysdk.PostMessageRequest{
		{Payload: attachPayload("CROOT/123.456")},
		{ThreadID: "new", Payload: attachPayload("bad")},
		{ThreadID: "new", Payload: attachPayload("CROOT/999.999")},
		{ThreadID: "new", Payload: `{"attach_root":null}`},
		{ThreadID: "new", Payload: `{"attach_root":""}`},
		{ThreadID: "new", Payload: `{"attach_root":"CROOT/123.456","text":"oops"}`},
		{ThreadID: "new", Payload: `{"attach_root":"CROOT/123.456","root":false}`},
		{ThreadID: "new", Payload: `{"attach_root":"CROOT/123.456","channel":"COTHER"}`},
		{ThreadID: "new", Payload: `{"attach_root":"CROOT/123.456","blocks":[]}`},
		{ThreadID: "new", Payload: attachPayload("CROOT/123.456"), Attachments: []gatewaysdk.FileAttachment{{Filename: "test"}}},
	} {
		if _, err := g.postMessage(context.Background(), req); err == nil {
			t.Fatalf("accepted %+v", req)
		}
	}
	if err := g.editMessage(context.Background(), gatewaysdk.EditMessageRequest{ThreadID: "new", MessageID: "CROOT/123.456", Payload: attachPayload("CROOT/123.456")}); err == nil {
		t.Fatal("edit accepted attach operation")
	}
	if len(calls()) != 0 || g.threadForMissionThread("new") != "" {
		t.Fatal("rejected attachment changed routing or published")
	}
}

func TestAttachPersistenceFailureRollsBack(t *testing.T) {
	g, _ := editTestGateway(t)
	g.rememberThread("old", "CROOT/123.456")
	g.rememberThread("new", "CSTART/456.789")
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	g.checkpointPath = filepath.Join(path, "checkpoint.json")
	_, err := g.postMessage(context.Background(), gatewaysdk.PostMessageRequest{ThreadID: "new", MissionID: "new-run", Payload: attachPayload("CROOT/123.456")})
	if err == nil {
		t.Fatal("reported successful attachment without persistence")
	}
	if g.threadForMissionThread("new") != "CSTART/456.789" || len(g.conversations["old"].Missions) != 0 {
		t.Fatal("failed attachment changed state")
	}
}

func TestConcurrentAttachAndPostsKeepAliasesConsistent(t *testing.T) {
	g, _ := editTestGateway(t)
	g.checkpointPath = filepath.Join(t.TempDir(), "checkpoint.json")
	g.rememberThread("original", "CROOT/123.456")
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprintf("chain-%d", i)
			if _, err := g.postMessage(context.Background(), gatewaysdk.PostMessageRequest{ThreadID: id, MissionID: id, Payload: attachPayload("CROOT/123.456")}); err != nil {
				t.Error(err)
				return
			}
			if _, err := g.postMessage(context.Background(), gatewaysdk.PostMessageRequest{ThreadID: id, MissionID: id, Payload: `{"text":"hello"}`}); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	if len(g.conversations["original"].Missions) != 8 {
		t.Fatal("lost attached missions")
	}
}

func TestReattachmentFlattensAliasesAndKeepsExistingQuestions(t *testing.T) {
	g, calls := editTestGateway(t)
	g.checkpointPath = filepath.Join(t.TempDir(), "checkpoint.json")
	ctx := context.Background()
	g.rememberThread("first", "CFIRST/111.111")
	g.rememberThread("last", "CLAST/222.222")
	attach := func(id, root string) {
		t.Helper()
		if _, err := g.postMessage(ctx, gatewaysdk.PostMessageRequest{ThreadID: id, MissionID: id, Payload: attachPayload(root)}); err != nil {
			t.Fatal(err)
		}
	}
	attach("resumed", "CFIRST/111.111")
	if err := g.postQuestion(ctx, gatewaysdk.HumanInputRecord{ThreadID: "resumed", MissionID: "resumed", ToolCallID: "pending", Question: "Continue?"}); err != nil {
		t.Fatal(err)
	}
	before := g.messages["pending"]
	attach("resumed", "CLAST/222.222")
	for _, id := range []string{"first", "resumed", "last"} {
		if g.threadForMissionThread(id) != "CLAST/222.222" {
			t.Fatalf("%s lost shared destination", id)
		}
	}
	if g.messages["pending"] != before {
		t.Fatal("attachment moved the existing question")
	}
	n := len(calls())
	if _, err := g.postMessage(ctx, gatewaysdk.PostMessageRequest{ThreadID: "first", MissionID: "old-followup", Payload: `{"text":"next"}`}); err != nil {
		t.Fatal(err)
	}
	posted := calls()[n:]
	if last := posted[len(posted)-1]; last.channel != "CLAST" || last.threadTS != "222.222" {
		t.Fatalf("old chain escaped attachment: %+v", last)
	}
	restarted := newSlackGateway()
	restarted.checkpointPath = g.checkpointPath
	restarted.loadCheckpoint()
	if restarted.threadForMissionThread("resumed") != "CLAST/222.222" {
		t.Fatal("repeated attachment lost after restart")
	}
}

func TestEditingOldRootDoesNotImplicitlyAttach(t *testing.T) {
	g, _ := editTestGateway(t)
	g.rememberThread("old", "COLD/111.111")
	g.rememberThread("new", "CNEW/222.222")
	if err := g.editMessage(context.Background(), gatewaysdk.EditMessageRequest{ThreadID: "new", MessageID: "COLD/111.111", Payload: `{"text":"Status changed"}`}); err != nil {
		t.Fatal(err)
	}
	if g.threadForMissionThread("new") != "CNEW/222.222" {
		t.Fatal("edit silently changed conversation routing")
	}
}
