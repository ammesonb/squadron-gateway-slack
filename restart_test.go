package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	gatewaysdk "github.com/mlund01/squadron-gateway-sdk"
	"github.com/slack-go/slack"
)

type restartMock struct {
	mu        sync.Mutex
	runs      map[string]runDetails
	requests  []map[string]any
	failStart bool
}

func restartTestGateway(t *testing.T) (*slackGateway, *restartMock, func() []recordedCall) {
	t.Helper()
	g, calls := editTestGateway(t)
	state := &restartMock{runs: map[string]runDetails{
		"old":    {ID: "old", ThreadID: "case", MissionName: "fix", Status: "completed", StartedAt: time.Unix(1, 0), Inputs: map[string]any{"issue": "DEV-1", "states": "[\"WA\"]", "secret": "private-value"}},
		"latest": {ID: "latest", ThreadID: "case", MissionName: "finalize", Status: "failed", StartedAt: time.Unix(2, 0), Inputs: map[string]any{"issue": "DEV-1", "states": "[\"CA\"]", "secret": "private-value"}},
	}}
	svc := server.NewMCPServer("restart-test", "1", server.WithToolCapabilities(true))
	svc.AddTool(mcp.NewTool("list_runs"), func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		state.mu.Lock()
		defer state.mu.Unlock()
		var runs []runDetails
		for _, run := range state.runs {
			runs = append(runs, run)
		}
		sort.Slice(runs, func(i, j int) bool {
			if runs[i].StartedAt.Equal(runs[j].StartedAt) {
				return runs[i].ID < runs[j].ID
			}
			return runs[i].StartedAt.After(runs[j].StartedAt)
		})
		limit := int(req.GetArguments()["limit"].(float64))
		offset := int(req.GetArguments()["offset"].(float64))
		total := len(runs)
		if offset > total {
			offset = total
		}
		end := offset + limit
		if end > total {
			end = total
		}
		data, _ := json.Marshal(map[string]any{"runs": runs[offset:end], "total": total})
		return mcp.NewToolResultText(string(data)), nil
	})
	svc.AddTool(mcp.NewTool("get_mission_config"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText(`{"inputs":[{"name":"issue","type":"string","required":true},{"name":"states","type":"list"},{"name":"secret","type":"string","protected":true}]}`), nil
	})
	svc.AddTool(mcp.NewTool("run_mission"), func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		state.mu.Lock()
		defer state.mu.Unlock()
		args := req.GetArguments()
		state.requests = append(state.requests, args)
		if state.failStart {
			return mcp.NewToolResultError("start failed"), nil
		}
		id := fmt.Sprintf("new-%d", len(state.requests))
		name, _ := args["name"].(string)
		thread, _ := args["thread_id"].(string)
		state.runs[id] = runDetails{ID: id, ThreadID: thread, MissionName: name, Status: "running"}
		return mcp.NewToolResultText(fmt.Sprintf(`{"missionId":%q,"runUrl":"https://cc.example/runs/%s","threadId":%q}`, id, id, thread)), nil
	})
	api := httptest.NewServer(server.NewStreamableHTTPServer(svc))
	t.Cleanup(api.Close)
	g.mcp = &squadronMCP{url: api.URL + "/mcp"}
	g.checkpointPath = filepath.Join(t.TempDir(), "checkpoint.json")
	g.rememberRequest("case", "CTEST/111.111", "UOWNER")
	g.rememberRootContent("CTEST/111.111", "Cause: Existing case\nStatus: Reviewing", nil)
	g.rememberMission("case", "old", "fix", "https://cc.example/runs/old")
	g.rememberMission("case", "latest", "finalize", "https://cc.example/runs/latest")
	return g, state, calls
}

func addRestartForm(g *slackGateway, token string) restartSession {
	g.mu.Lock()
	defer g.mu.Unlock()
	session := restartSession{ThreadID: "case", Root: "CTEST/111.111", UserID: "U1", Expires: time.Now().Add(time.Hour)}
	g.restartSessions[token] = session
	return session
}

func restartSubmission(token, run string) slack.InteractionCallback {
	form := startForm{RestartToken: token, SelectedRun: run, Mission: "untrusted-name"}
	data, _ := json.Marshal(form)
	return slack.InteractionCallback{User: slack.User{ID: "U1"}, View: slack.View{CallbackID: restartCallback, PrivateMetadata: string(data), State: &slack.ViewState{Values: map[string]map[string]slack.BlockAction{
		run + "::" + startInputPrefix + "string::issue":    {"value": {Value: "DEV-1 updated"}},
		run + "::" + startInputPrefix + "list::states":     {"value": {Value: `["WA","CA"]`}},
		run + "::" + startInputPrefix + "string::injected": {"value": {Value: "not-an-input"}},
	}}}}
}

func TestRestartModalDefaultsEarliestAndAllowsLaterRun(t *testing.T) {
	g, _, _ := restartTestGateway(t)
	session := addRestartForm(g, "token")
	for _, test := range []struct{ selected, want, states string }{{"", "old", `["WA"]`}, {"latest", "latest", `["CA"]`}} {
		view, err := g.restartModal(context.Background(), "token", session, test.selected, 0)
		if err != nil {
			t.Fatal(err)
		}
		if readStartForm(view.PrivateMetadata).SelectedRun != test.want {
			t.Fatal("wrong selected run")
		}
		raw, _ := json.Marshal(view)
		if strings.Contains(string(raw), "private-value") || strings.Contains(string(raw), "::secret") {
			t.Fatal("protected input exposed")
		}
		found := false
		for _, block := range view.Blocks.BlockSet {
			if field, ok := block.(*slack.InputBlock); ok && strings.HasSuffix(field.BlockID, "::states") {
				found = true
				if field.Element.(*slack.PlainTextInputBlockElement).InitialValue != test.states {
					t.Fatal("prior list input not prefilled")
				}
			}
		}
		if !found {
			t.Fatal("missing input")
		}
	}
}

func TestRestartUsesSameThreadPreservesRootAndContinuesReplies(t *testing.T) {
	g, state, calls := restartTestGateway(t)
	addRestartForm(g, "token")
	if err := g.restartFromSubmission(context.Background(), restartSubmission("token", "old")); err != nil {
		t.Fatal(err)
	}
	state.mu.Lock()
	req := state.requests[0]
	state.mu.Unlock()
	if req["thread_id"] != "case" || req["name"] != "fix" {
		t.Fatalf("wrong restart: %+v", req)
	}
	inputs := req["inputs"].(map[string]any)
	if inputs["issue"] != "DEV-1 updated" || inputs["secret"] != nil || inputs["injected"] != nil {
		t.Fatalf("wrong inputs: %+v", inputs)
	}
	if len(inputs["states"].([]any)) != 2 {
		t.Fatal("list lost typing")
	}
	if len(calls()) != 1 || calls()[0].method != "chat.update" || calls()[0].ts != "111.111" {
		t.Fatalf("restart created another root: %+v", calls())
	}
	if !strings.Contains(calls()[0].text, "Cause: Existing case") || !strings.Contains(calls()[0].text, "new-1") || !strings.Contains(calls()[0].blocks, restartAction) {
		t.Fatal("root body, new link or control lost")
	}
	if err := g.postQuestion(context.Background(), gatewaysdk.HumanInputRecord{ThreadID: "case", MissionID: "new-1", ToolCallID: "question", Question: "What's next?"}); err != nil {
		t.Fatal(err)
	}
	last := calls()[len(calls())-1]
	if last.threadTS != "111.111" || last.channel != "CTEST" {
		t.Fatal("question escaped existing thread")
	}
	if err := g.restartFromSubmission(context.Background(), restartSubmission("token", "old")); err == nil {
		t.Fatal("duplicate submission accepted")
	}
	restored := newSlackGateway()
	restored.checkpointPath = g.checkpointPath
	restored.loadCheckpoint()
	if restored.threadForMissionThread("case") != "CTEST/111.111" || len(restored.conversations["case"].Missions) != 3 {
		t.Fatal("restart history not persisted")
	}
}

func TestRestartRejectsActiveRunsAndConcurrentForms(t *testing.T) {
	g, state, _ := restartTestGateway(t)
	addRestartForm(g, "one")
	addRestartForm(g, "two")
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, token := range []string{"one", "two"} {
		wg.Add(1)
		go func(token string) {
			defer wg.Done()
			results <- g.restartFromSubmission(context.Background(), restartSubmission(token, "latest"))
		}(token)
	}
	wg.Wait()
	close(results)
	successes := 0
	for err := range results {
		if err == nil {
			successes++
		}
	}
	state.mu.Lock()
	count := len(state.requests)
	state.mu.Unlock()
	if successes != 1 || count != 1 {
		t.Fatalf("duplicate active run: successes=%d starts=%d", successes, count)
	}
	session := addRestartForm(g, "three")
	if _, err := g.restartModal(context.Background(), "three", session, "", 0); err == nil {
		t.Fatal("active run not flagged")
	}
}

func TestRestartRejectsExpiredForeignAndMismatchedRuns(t *testing.T) {
	for _, scenario := range []string{"expired", "user", "run", "thread"} {
		t.Run(scenario, func(t *testing.T) {
			g, state, _ := restartTestGateway(t)
			session := addRestartForm(g, "token")
			cb := restartSubmission("token", "old")
			switch scenario {
			case "expired":
				session.Expires = time.Now().Add(-time.Second)
				g.restartSessions["token"] = session
			case "user":
				cb.User.ID = "UOTHER"
			case "run":
				cb = restartSubmission("token", "unknown")
			case "thread":
				state.mu.Lock()
				r := state.runs["old"]
				r.ThreadID = "other"
				state.runs["old"] = r
				state.mu.Unlock()
			}
			if err := g.restartFromSubmission(context.Background(), cb); err == nil {
				t.Fatal("invalid restart accepted")
			}
			if len(state.requests) != 0 {
				t.Fatal("started despite invalid context")
			}
		})
	}
}

func TestRestartControlsSurviveEditsAndRestore(t *testing.T) {
	g, _, calls := restartTestGateway(t)
	restored := newSlackGateway()
	restored.client = g.client
	restored.mcp = g.mcp
	restored.checkpointPath = g.checkpointPath
	restored.loadCheckpoint()
	restored.refreshRestartControls(context.Background())
	if len(calls()) != 1 || !strings.Contains(calls()[0].blocks, restartAction) {
		t.Fatal("saved root missing restart control")
	}
	if err := restored.editMessage(context.Background(), gatewaysdk.EditMessageRequest{ThreadID: "case", MessageID: "CTEST/111.111", Payload: `{"text":"Updated summary"}`}); err != nil {
		t.Fatal(err)
	}
	last := calls()[len(calls())-1]
	if !strings.Contains(last.blocks, restartAction) || !strings.Contains(last.text, "Updated summary") {
		t.Fatal("edit removed restart control or summary")
	}
	if _, err := restored.postMessage(context.Background(), gatewaysdk.PostMessageRequest{ThreadID: "case", Payload: `{"text":"Reply"}`}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(calls()[len(calls())-1].blocks, restartAction) {
		t.Fatal("reply gained root restart control")
	}
}

func TestRestartButtonOpensAndRedrawsModalThroughHandlers(t *testing.T) {
	g, _, _ := restartTestGateway(t)
	views := make(chan slack.ModalViewRequest, 4)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			View slack.ModalViewRequest `json:"view"`
		}
		if strings.Contains(r.Header.Get("Content-Type"), "application/json") {
			_ = json.NewDecoder(r.Body).Decode(&payload)
		} else {
			_ = r.ParseForm()
			_ = json.Unmarshal([]byte(r.Form.Get("view")), &payload.View)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"view":{"id":"V1","hash":"h1"}}`))
		views <- payload.View
	}))
	defer api.Close()
	g.client = slack.New("xoxb-test", slack.OptionAPIURL(api.URL+"/"))
	cb := slack.InteractionCallback{Type: slack.InteractionTypeBlockActions, TriggerID: "trigger", User: slack.User{ID: "U1"}, ActionCallback: slack.ActionCallbacks{BlockActions: []*slack.BlockAction{{ActionID: restartAction, Value: "case"}}}}
	cb.Channel.ID = "CTEST"
	cb.Message.Timestamp = "111.111"
	g.onInteraction(context.Background(), cb)
	waitView := func() slack.ModalViewRequest {
		t.Helper()
		select {
		case view := <-views:
			return view
		case <-time.After(3 * time.Second):
			t.Fatal("modal not delivered")
			return slack.ModalViewRequest{}
		}
	}
	loading := waitView()
	if loading.Submit != nil {
		t.Fatal("loading view can submit")
	}
	ready := waitView()
	if ready.Submit == nil || readStartForm(ready.PrivateMetadata).SelectedRun != "old" {
		t.Fatal("ready view did not select earliest")
	}
	cb.View = slack.View{ID: "V1", Hash: "h1", PrivateMetadata: ready.PrivateMetadata}
	cb.ActionCallback.BlockActions = []*slack.BlockAction{{ActionID: restartRunAction, SelectedOption: slack.OptionBlockObject{Value: "latest"}}}
	g.onInteraction(context.Background(), cb)
	earlier := waitView()
	if readStartForm(earlier.PrivateMetadata).SelectedRun != "latest" {
		t.Fatal("picker did not redraw selected run")
	}
}

func TestFailedRestartIsNotAutomaticallyRetried(t *testing.T) {
	g, state, calls := restartTestGateway(t)
	state.failStart = true
	addRestartForm(g, "token")
	cb := restartSubmission("token", "old")
	if err := g.restartFromSubmission(context.Background(), cb); err == nil {
		t.Fatal("missing start error")
	}
	if err := g.restartFromSubmission(context.Background(), cb); err == nil {
		t.Fatal("same form retried")
	}
	if len(state.requests) != 1 || len(calls()) != 0 {
		t.Fatal("failed start retried or posted")
	}
}

func TestEveryRootCreationPathIncludesRestartControl(t *testing.T) {
	for _, kind := range []string{"post", "notification", "question"} {
		t.Run(kind, func(t *testing.T) {
			g, calls := editTestGateway(t)
			g.mcp = &squadronMCP{}
			var err error
			switch kind {
			case "post":
				_, err = g.postMessage(context.Background(), gatewaysdk.PostMessageRequest{ThreadID: "new", MissionID: "run", Payload: `{"text":"Summary"}`})
			case "notification":
				err = g.postNotification(context.Background(), gatewaysdk.NotificationRecord{ThreadID: "new", MissionID: "run", Event: "mission_completed"})
			case "question":
				err = g.postQuestion(context.Background(), gatewaysdk.HumanInputRecord{ThreadID: "new", MissionID: "run", ToolCallID: "q", Question: "Continue?"})
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(calls()) == 0 || !strings.Contains(calls()[0].blocks, restartAction) {
				t.Fatal("root omitted restart control")
			}
			for _, call := range calls()[1:] {
				if call.threadTS != "" && strings.Contains(call.blocks, restartAction) {
					t.Fatal("reply includes restart control")
				}
			}
		})
	}
}

func TestRestartChecksUnobservedRunsAcrossHistoryPages(t *testing.T) {
	g, state, calls := restartTestGateway(t)
	session := addRestartForm(g, "token")
	state.mu.Lock()
	for i := 0; i < 105; i++ {
		id := fmt.Sprintf("unrelated-%03d", i)
		state.runs[id] = runDetails{ID: id, ThreadID: "another-case", MissionName: "other", Status: "running", StartedAt: time.Unix(int64(1000+i), 0)}
	}
	state.mu.Unlock()
	// Active runs in another thread do not prevent opening this restart form.
	if _, err := g.restartModal(context.Background(), "token", session, "", 0); err != nil {
		t.Fatal(err)
	}
	state.mu.Lock()
	state.runs["unseen-active"] = runDetails{ID: "unseen-active", ThreadID: "case", MissionName: "fix", Status: "running", StartedAt: time.Unix(3, 0)}
	state.mu.Unlock()
	if _, err := g.restartModal(context.Background(), "token", session, "", 0); err == nil || !strings.Contains(err.Error(), "unseen-active") {
		t.Fatalf("missed active run beyond the first history page: %v", err)
	}
	// The form was valid before the external start; submission must check again.
	if err := g.restartFromSubmission(context.Background(), restartSubmission("token", "old")); err == nil || !strings.Contains(err.Error(), "unseen-active") {
		t.Fatalf("stale form started another run: %v", err)
	}
	if len(state.requests) != 0 || len(calls()) != 0 {
		t.Fatal("blocked restart started or posted")
	}
}

func TestRestartPickerIncludesUnobservedRunsAndPagesEntireThread(t *testing.T) {
	g, state, _ := restartTestGateway(t)
	session := addRestartForm(g, "token")
	state.mu.Lock()
	for i := 0; i < 105; i++ {
		id := fmt.Sprintf("followup-%03d", i)
		state.runs[id] = runDetails{ID: id, ThreadID: "case", MissionName: "fix", Status: "completed", StartedAt: time.Unix(int64(10+i), 0), Inputs: map[string]any{"issue": "DEV-1"}}
	}
	state.mu.Unlock()
	first, err := g.restartModal(context.Background(), "token", session, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if readStartForm(first.PrivateMetadata).SelectedRun != "old" {
		t.Fatal("earliest run not default")
	}
	last, err := g.restartModal(context.Background(), "token", session, "followup-104", 1)
	if err != nil {
		t.Fatal(err)
	}
	form := readStartForm(last.PrivateMetadata)
	if form.RestartPage != 1 || form.SelectedRun != "followup-104" {
		t.Fatal("later page selection lost")
	}
	for _, view := range []slack.ModalViewRequest{first, last} {
		count := 0
		for _, block := range view.Blocks.BlockSet {
			if actions, ok := block.(*slack.ActionBlock); ok && actions.BlockID == restartRunBlock {
				count = len(actions.Elements.ElementSet[0].(*slack.SelectBlockElement).Options)
			}
		}
		if count == 0 || count > 100 {
			t.Fatalf("invalid Slack option count: %d", count)
		}
	}
	// This run has never appeared in gateway metadata, but belongs to the thread.
	if err := g.restartFromSubmission(context.Background(), restartSubmission("token", "followup-104")); err != nil {
		t.Fatal(err)
	}
	if len(state.requests) != 1 || state.requests[0]["thread_id"] != "case" {
		t.Fatal("selected run did not restart in the existing thread")
	}
}
