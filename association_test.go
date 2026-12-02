package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	gatewaysdk "github.com/mlund01/squadron-gateway-sdk"
	"github.com/slack-go/slack"
)

func replyToRoot(root string) string {
	return fmt.Sprintf(`{"root_message_id":%q,"text":"Ready for review."}`, root)
}

func TestPostToSavedRootRoutesLaterCommunicationAfterRestart(t *testing.T) {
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
		id, err := g.postMessage(ctx, gatewaysdk.PostMessageRequest{ThreadID: "new", MissionID: "new-run", Payload: replyToRoot(root)})
		if err != nil || id == root || id == "" {
			t.Fatalf("post should return reply ID: %q %v", id, err)
		}
	}
	if g.conversations["new"].Root != starter {
		t.Fatal("starter changed")
	}
	restored := newSlackGateway()
	restored.checkpointPath = g.checkpointPath
	restored.client, restored.channelID = g.client, g.channelID
	restored.loadCheckpoint()
	if restored.threadForMissionThread("new") != root {
		t.Fatal("association lost after restart")
	}
	if _, err := restored.postMessage(ctx, gatewaysdk.PostMessageRequest{ThreadID: "new", MissionID: "followup-run", Payload: `{"text":"Follow-up"}`}); err != nil {
		t.Fatal(err)
	}
	if err := restored.postQuestion(ctx, gatewaysdk.HumanInputRecord{ThreadID: "new", MissionID: "followup-run", ToolCallID: "q", Question: "What's next?"}); err != nil {
		t.Fatal(err)
	}
	if err := restored.postNotification(ctx, gatewaysdk.NotificationRecord{ThreadID: "new", MissionID: "followup-run", Event: "mission_completed"}); err != nil {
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
			t.Fatalf("updated starter: %+v", c)
		}
	}
	if posts != 5 {
		t.Fatalf("got %d replies; want two explicit-root posts, followup, ask and notification", posts)
	}
	footer := restored.requestLines(root)
	for _, want := range []string{"old-run", "new-run", "followup-run", "UOWNER"} {
		if !strings.Contains(footer, want) {
			t.Fatalf("missing %s in %s", want, footer)
		}
	}
	if strings.Count(footer, "new-run") != 1 {
		t.Fatal("duplicated run attribution")
	}
	if restored.conversations["old"].RootText != "Saved case" {
		t.Fatal("root body lost")
	}
}

func TestRootAssociationFlattensJoinedThreads(t *testing.T) {
	g, _ := editTestGateway(t)
	g.checkpointPath = filepath.Join(t.TempDir(), "gateway.json")
	ctx := context.Background()
	g.rememberThread("original", "COLD/111.111")
	g.rememberThread("other", "COTHER/222.222")
	post := func(id, root string) {
		t.Helper()
		if _, err := g.postMessage(ctx, gatewaysdk.PostMessageRequest{ThreadID: id, MissionID: id, Payload: replyToRoot(root)}); err != nil {
			t.Fatal(err)
		}
	}
	post("joined", "COLD/111.111")
	if err := g.postQuestion(ctx, gatewaysdk.HumanInputRecord{ThreadID: "original", MissionID: "original", ToolCallID: "pending", Question: "Continue?"}); err != nil {
		t.Fatal(err)
	}
	pending := g.messages["pending"]
	post("original", "COTHER/222.222")
	if g.conversationAliases["joined"] != "other" || g.conversationAliases["original"] != "other" {
		t.Fatalf("aliases were not flattened: %v", g.conversationAliases)
	}
	if g.threadForMissionThread("original") != "COTHER/222.222" || g.threadForMissionThread("joined") != "COTHER/222.222" {
		t.Fatal("joined threads did not follow the canonical destination")
	}
	if g.messages["pending"] != pending {
		t.Fatal("moved existing question")
	}
	g.rememberThread("third", "CTHIRD/333.333")
	if _, err := g.postMessage(ctx, gatewaysdk.PostMessageRequest{ThreadID: "joined", Payload: replyToRoot("CTHIRD/333.333")}); err == nil {
		t.Fatal("silently reassociated an already joined thread")
	}
	restored := newSlackGateway()
	restored.checkpointPath = g.checkpointPath
	restored.loadCheckpoint()
	if restored.threadForMissionThread("original") != "COTHER/222.222" || restored.threadForMissionThread("joined") != "COTHER/222.222" {
		t.Fatal("restart lost canonical associations")
	}
}

func TestInvalidRootAssociationDoesNotPost(t *testing.T) {
	g, calls := editTestGateway(t)
	g.rememberThread("old", "CROOT/123.456")
	for _, req := range []gatewaysdk.PostMessageRequest{
		{Payload: replyToRoot("CROOT/123.456")},
		{ThreadID: "new", Payload: replyToRoot("bad")},
		{ThreadID: "new", Payload: replyToRoot("CROOT/999.999")},
		{ThreadID: "new", Payload: replyToRoot("CROOT/123/456")},
	} {
		if _, err := g.postMessage(context.Background(), req); err == nil {
			t.Fatalf("accepted %+v", req)
		}
	}
	if err := g.editMessage(context.Background(), gatewaysdk.EditMessageRequest{ThreadID: "new", MessageID: "CROOT/123.456", Payload: replyToRoot("CROOT/123.456")}); err == nil {
		t.Fatal("edit accepted root_message_id")
	}
	if len(calls()) != 0 || g.threadForMissionThread("new") != "" {
		t.Fatal("invalid association published or changed destination")
	}
}

func TestAssociationPersistenceFailurePreventsPost(t *testing.T) {
	g, calls := editTestGateway(t)
	g.rememberThread("old", "CROOT/123.456")
	g.rememberThread("new", "CSTART/456.789")
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	g.checkpointPath = filepath.Join(path, "checkpoint.json")
	if _, err := g.postMessage(context.Background(), gatewaysdk.PostMessageRequest{ThreadID: "new", MissionID: "new-run", Payload: replyToRoot("CROOT/123.456")}); err == nil {
		t.Fatal("reported success without persistence")
	}
	if g.threadForMissionThread("new") != "CSTART/456.789" || len(calls()) != 0 {
		t.Fatal("failed persistence changed destination or published")
	}
}

func TestConcurrentRootAssociationsShareDestinationLock(t *testing.T) {
	g, calls := editTestGateway(t)
	g.checkpointPath = filepath.Join(t.TempDir(), "gateway.json")
	g.rememberThread("original", "CROOT/123.456")
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprintf("chain-%d", i)
			if _, err := g.postMessage(context.Background(), gatewaysdk.PostMessageRequest{ThreadID: id, MissionID: id, Payload: replyToRoot("CROOT/123.456")}); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	if len(g.conversations["original"].Missions) != 8 {
		t.Fatal("lost run attribution")
	}
	for _, c := range calls() {
		if c.method == "chat.postMessage" && (c.channel != "CROOT" || c.threadTS != "123.456") {
			t.Fatalf("escaped shared root: %+v", c)
		}
	}
}

func TestRootMessageIDPreservesRootUpdateAndChannelBehavior(t *testing.T) {
	g, calls := editTestGateway(t)
	g.rememberThread("old", "COLD/123.456")
	id, err := g.postMessage(context.Background(), gatewaysdk.PostMessageRequest{ThreadID: "new", Payload: `{"root_message_id":"COLD/123.456","root":true,"channel":"CIGNORED","text":"Updated status"}`})
	if err != nil || id != "COLD/123.456" {
		t.Fatalf("root update: %s %v", id, err)
	}
	for _, c := range calls() {
		if c.method != "chat.update" || c.channel != "COLD" || c.ts != "123.456" {
			t.Fatalf("unexpected destination: %+v", c)
		}
	}
}

func TestEditingOldRootDoesNotImplicitlyAssociate(t *testing.T) {
	g, _ := editTestGateway(t)
	g.rememberThread("old", "COLD/111.111")
	g.rememberThread("new", "CNEW/222.222")
	if err := g.editMessage(context.Background(), gatewaysdk.EditMessageRequest{ThreadID: "new", MessageID: "COLD/111.111", Payload: `{"text":"Status changed"}`}); err != nil {
		t.Fatal(err)
	}
	if g.threadForMissionThread("new") != "CNEW/222.222" {
		t.Fatal("edit changed routing")
	}
}

func TestRootLookupRestoredForAnotherNewThread(t *testing.T) {
	g, _ := editTestGateway(t)
	g.checkpointPath = filepath.Join(t.TempDir(), "checkpoint.json")
	g.rememberRequest("owner", "CROOT/123.456", "UOWNER")
	restarted := newSlackGateway()
	restarted.checkpointPath = g.checkpointPath
	restarted.client, restarted.channelID = g.client, g.channelID
	restarted.loadCheckpoint()
	if _, err := restarted.postMessage(context.Background(), gatewaysdk.PostMessageRequest{ThreadID: "new-after-restart", Payload: replyToRoot("CROOT/123.456")}); err != nil {
		t.Fatal(err)
	}
	if restarted.threadForMissionThread("new-after-restart") != "CROOT/123.456" {
		t.Fatal("restored root lookup did not associate new thread")
	}
}

func TestReplacedRootDoesNotLeaveStaleLookup(t *testing.T) {
	g, _ := editTestGateway(t)
	g.rememberThread("owner", "COLD/111.111")
	g.rememberRequest("owner", "CNEW/222.222", "UOWNER")
	if _, err := g.postMessage(context.Background(), gatewaysdk.PostMessageRequest{ThreadID: "new-thread", Payload: replyToRoot("COLD/111.111")}); err == nil {
		t.Fatal("stale root still resolves")
	}
	if _, err := g.postMessage(context.Background(), gatewaysdk.PostMessageRequest{ThreadID: "new-thread", Payload: replyToRoot("CNEW/222.222")}); err != nil {
		t.Fatal(err)
	}
}

func TestAssociationWhileSameThreadPosts(t *testing.T) {
	g, calls := editTestGateway(t)
	g.rememberThread("owner", "CROOT/123.456")
	g.rememberThread("resumed", "CSTART/456.789")
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			payload := `{"text":"In flight"}`
			if i%2 == 0 {
				payload = replyToRoot("CROOT/123.456")
			}
			if _, err := g.postMessage(context.Background(), gatewaysdk.PostMessageRequest{ThreadID: "resumed", MissionID: fmt.Sprintf("run-%d", i), Payload: payload}); err != nil {
				t.Error(err)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	before := len(calls())
	if err := g.postQuestion(context.Background(), gatewaysdk.HumanInputRecord{ThreadID: "resumed", ToolCallID: "after", Question: "Continue?"}); err != nil {
		t.Fatal(err)
	}
	for _, c := range calls()[before:] {
		if c.method == "chat.postMessage" && (c.channel != "CROOT" || c.threadTS != "123.456") {
			t.Fatalf("post-association question used stale conversation: %+v", c)
		}
	}
}

func TestConversationLockGatesAssociationThroughPostCompletion(t *testing.T) {
	for _, postingThread := range []string{"resumed", "joined"} {
		t.Run(postingThread, func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = r.ParseForm()
				if r.URL.Path == "/chat.postMessage" && r.Form.Get("channel") == "CSTART" {
					close(entered)
					<-release
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "channel": r.Form.Get("channel"), "ts": "789.123"})
			}))
			defer func() { releaseOnce.Do(func() { close(release) }); api.Close() }()
			g := newSlackGateway()
			g.client = slack.New("xoxb-test", slack.OptionAPIURL(api.URL+"/"))
			g.rememberThread("resumed", "CSTART/111.111")
			g.rememberThread("owner", "CROOT/222.222")
			g.conversationAliases["joined"] = "resumed"
			g.rememberThread("unrelated", "COTHER/333.333")
			post := func(thread, payload string) <-chan error {
				done := make(chan error, 1)
				go func() {
					_, err := g.postMessage(context.Background(), gatewaysdk.PostMessageRequest{ThreadID: thread, Payload: payload})
					done <- err
				}()
				return done
			}
			first := post(postingThread, `{"text":"In flight"}`)
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("first post did not reach Slack")
			}
			g.mu.Lock()
			current := g.conversations[g.resolveThreadLocked("resumed")]
			g.mu.Unlock()
			if current.mu.TryLock() {
				current.mu.Unlock()
				t.Fatal("conversation lock released before Slack completed")
			}
			second := post("resumed", replyToRoot("CROOT/222.222"))
			unrelated := post("unrelated", `{"text":"Independent"}`)
			select {
			case err := <-unrelated:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("unrelated thread blocked")
			}
			select {
			case err := <-second:
				t.Fatalf("association escaped in-flight operation: %v", err)
			default:
			}
			if g.threadForMissionThread("resumed") != "CSTART/111.111" {
				t.Fatal("in-flight destination changed")
			}
			releaseOnce.Do(func() { close(release) })
			for _, done := range []<-chan error{first, second} {
				select {
				case err := <-done:
					if err != nil {
						t.Fatal(err)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("conversation operation deadlocked")
				}
			}
			if g.threadForMissionThread("resumed") != "CROOT/222.222" {
				t.Fatal("association was not applied after the first post completed")
			}

		})
	}
}

func TestAttachToRootWhoseOriginalThreadNowUsesAnotherRoot(t *testing.T) {
	g, calls := editTestGateway(t)
	g.checkpointPath = filepath.Join(t.TempDir(), "gateway.json")
	g.rememberThread("original", "COLD/111.111")
	g.rememberThread("other", "COTHER/222.222")
	ctx := context.Background()
	if _, err := g.postMessage(ctx, gatewaysdk.PostMessageRequest{ThreadID: "original", Payload: replyToRoot("COTHER/222.222")}); err != nil {
		t.Fatal(err)
	}
	before := len(calls())
	for _, restart := range []bool{false, true} {
		if restart {
			restored := newSlackGateway()
			restored.checkpointPath = g.checkpointPath
			restored.client, restored.channelID = g.client, g.channelID
			restored.loadCheckpoint()
			g = restored
		}
		id := fmt.Sprintf("joined-after-restart-%t", restart)
		if _, err := g.postMessage(ctx, gatewaysdk.PostMessageRequest{ThreadID: id, Payload: replyToRoot("COLD/111.111")}); err != nil {
			t.Fatal(err)
		}
		if g.threadForMissionThread(id) != "COTHER/222.222" {
			t.Fatal("attachment did not resolve to the canonical thread")
		}
	}
	for _, call := range calls()[before:] {
		if call.method == "chat.postMessage" && (call.channel != "COTHER" || call.threadTS != "222.222") {
			t.Fatalf("post did not use the canonical destination: %+v", call)
		}
	}
}

func TestAttachedPostsWaitForDestinationConversation(t *testing.T) {
	g, calls := editTestGateway(t)
	g.rememberThread("source", "CSOURCE/111.111")
	g.rememberThread("target", "CTARGET/222.222")
	target := g.conversations["target"]
	target.mu.Lock()
	var release sync.Once
	defer release.Do(target.mu.Unlock)
	post := func(payload string) <-chan error {
		done := make(chan error, 1)
		go func() {
			_, err := g.postMessage(context.Background(), gatewaysdk.PostMessageRequest{ThreadID: "source", Payload: payload})
			done <- err
		}()
		return done
	}
	attachment := post(replyToRoot("CTARGET/222.222"))
	deadline := time.After(3 * time.Second)
	for g.threadForMissionThread("source") != "CTARGET/222.222" {
		select {
		case <-deadline:
			t.Fatal("attachment did not select destination")
		case <-time.After(time.Millisecond):
		}
	}
	queued := post(`{"text":"Follow-up"}`)
	select {
	case err := <-attachment:
		t.Fatalf("attachment posted without destination lock: %v", err)
	case err := <-queued:
		t.Fatalf("follow-up posted without destination lock: %v", err)
	default:
	}
	release.Do(target.mu.Unlock)
	for _, done := range []<-chan error{attachment, queued} {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("destination lock handoff deadlocked")
		}
	}
	if len(calls()) != 2 {
		t.Fatalf("wanted two posts, got %d calls", len(calls()))
	}
	for _, call := range calls() {
		if call.channel != "CTARGET" || call.threadTS != "222.222" {
			t.Fatalf("post escaped destination: %+v", call)
		}
	}
}

func TestCheckpointFlattensThreadChainsWithoutIntermediateRecords(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gateway.json")
	data := `{"conversation_aliases":{"A":"B","B":"C","cycle1":"cycle2","cycle2":"cycle1"},"conversations":{"C":{"root":"CROOT/123.456"}}}`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	g := newSlackGateway()
	g.checkpointPath = path
	g.loadCheckpoint()
	if len(g.conversationAliases) != 2 || g.conversationAliases["A"] != "C" || g.conversationAliases["B"] != "C" {
		t.Fatalf("expected flattened A -> C, B -> C without cycles: %v", g.conversationAliases)
	}
	g.mu.Lock()
	err := g.writeCheckpointLocked()
	g.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	saved := g.readCheckpoint()
	if saved.Aliases["A"] != "C" || saved.Aliases["B"] != "C" {
		t.Fatalf("saved unflattened aliases: %v", saved.Aliases)
	}
}

func TestFlatteningPersistenceFailureRestoresAllThreadAssociations(t *testing.T) {
	g, calls := editTestGateway(t)
	g.rememberThread("B", "CB/111.111")
	g.rememberThread("C", "CC/222.222")
	if _, err := g.postMessage(context.Background(), gatewaysdk.PostMessageRequest{ThreadID: "A", Payload: replyToRoot("CB/111.111")}); err != nil {
		t.Fatal(err)
	}
	before := len(calls())
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	g.checkpointPath = filepath.Join(path, "gateway.json")
	if _, err := g.postMessage(context.Background(), gatewaysdk.PostMessageRequest{ThreadID: "B", Payload: replyToRoot("CC/222.222")}); err == nil {
		t.Fatal("accepted attachment despite persistence failure")
	}
	if g.conversationAliases["A"] != "B" || g.conversationAliases["B"] != "" || len(calls()) != before {
		t.Fatalf("failed attachment changed routing or posted: %v", g.conversationAliases)
	}
}

func TestIncomingThreadJoinsRootWithoutRedirectingExistingMembers(t *testing.T) {
	g, calls := editTestGateway(t)
	g.rememberThread("C", "CROOT/123.456")
	ctx := context.Background()
	for _, incomingThread := range []string{"A", "D"} {
		if _, err := g.postMessage(ctx, gatewaysdk.PostMessageRequest{ThreadID: incomingThread, Payload: replyToRoot("CROOT/123.456")}); err != nil {
			t.Fatal(err)
		}
	}
	if g.conversationAliases["A"] != "C" || g.conversationAliases["D"] != "C" || g.conversationAliases["C"] != "" {
		t.Fatalf("joining D should preserve C as the destination: %v", g.conversationAliases)
	}
	for _, call := range calls() {
		if call.method == "chat.postMessage" && (call.channel != "CROOT" || call.threadTS != "123.456") {
			t.Fatalf("post did not use C's root: %+v", call)
		}
	}
}
