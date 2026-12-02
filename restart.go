package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/slack-go/slack"
	"github.com/slack-go/slack/socketmode"
)

const (
	restartAction        = "sq-restart"
	restartCallback      = "sq-restart-submit"
	restartRunAction     = "sq-restart-run"
	restartRunBlock      = "sq-restart-run-block"
	restartEarlierAction = "sq-restart-earlier"
	restartLaterAction   = "sq-restart-later"
)

// A restart form is single-use and bound to its opener. Keep run inputs on the
// server rather than putting potentially protected values in Slack metadata.
type restartSession struct {
	ThreadID  string
	Root      string
	UserID    string
	Expires   time.Time
	Submitted bool
}

type runDetails struct {
	ID          string         `json:"id"`
	ThreadID    string         `json:"threadId"`
	MissionName string         `json:"missionName"`
	Status      string         `json:"status"`
	Inputs      map[string]any `json:"inputs"`
	StartedAt   time.Time      `json:"startedAt"`
}

// threadRuns reads every history page because list_runs has no thread filter.
// The gateway's observed mission list cannot reveal runs that never posted here.
func (s *squadronMCP) threadRuns(ctx context.Context, threadID string) ([]runDetails, error) {
	const pageSize = 100
	var runs []runDetails
	seen := make(map[string]bool)
	for offset := 0; ; offset += pageSize {
		text, err := s.callTool(ctx, "list_runs", map[string]any{"limit": pageSize, "offset": offset})
		if err != nil {
			return nil, err
		}
		var page struct {
			Runs  []runDetails `json:"runs"`
			Total int          `json:"total"`
		}
		if err := json.Unmarshal([]byte(text), &page); err != nil {
			return nil, fmt.Errorf("list_runs result: %w", err)
		}
		for _, run := range page.Runs {
			if run.ThreadID != threadID || seen[run.ID] {
				continue
			}
			if run.ID == "" || run.MissionName == "" {
				return nil, fmt.Errorf("incomplete run history for thread %s", threadID)
			}
			seen[run.ID] = true
			runs = append(runs, run)
		}
		if offset+pageSize >= page.Total {
			break
		}
		if len(page.Runs) == 0 {
			return nil, fmt.Errorf("incomplete run history; reopen Restart mission")
		}
	}
	return runs, nil
}

// restartableRuns checks the entire mission thread, including runs started
// elsewhere, both when opening the picker and immediately before a restart.
func (g *slackGateway) restartableRuns(ctx context.Context, threadID string) ([]runDetails, error) {
	runs, err := g.mcp.threadRuns(ctx, threadID)
	if err != nil {
		return nil, err
	}
	for _, run := range runs {
		if !run.ended() {
			return nil, fmt.Errorf("%s (%s) is still %s. No restart was started; wait for it to end or stop it first.", run.MissionName, run.ID, run.Status)
		}
	}
	sort.Slice(runs, func(i, j int) bool {
		if runs[i].StartedAt.Equal(runs[j].StartedAt) {
			return runs[i].ID < runs[j].ID
		}
		return runs[i].StartedAt.Before(runs[j].StartedAt)
	})
	return runs, nil
}

// Only terminal runs can be restarted. Unknown statuses fail closed so a new
// Squadron status cannot accidentally allow a duplicate active run.
func (r runDetails) ended() bool {
	return r.Status == "completed" || r.Status == "failed" || r.Status == "stopped"
}

func restartLoadingView(text string) slack.ModalViewRequest {
	return slack.ModalViewRequest{Type: slack.VTModal, Title: slack.NewTextBlockObject(slack.PlainTextType, "Restart mission", false, false), Close: slack.NewTextBlockObject(slack.PlainTextType, "Close", false, false), Blocks: slack.Blocks{BlockSet: []slack.Block{slack.NewSectionBlock(slack.NewTextBlockObject(slack.PlainTextType, text, false, false), nil, nil)}}}
}

func (g *slackGateway) onRestartClicked(ctx context.Context, cb slack.InteractionCallback, threadID string) {
	if g.mcp == nil {
		return
	}
	root := slackThreadRef(cb.Channel.ID, cb.Message.Timestamp)
	g.mu.Lock()
	c := g.conversations[threadID]
	if c == nil || c.Root != root {
		g.mu.Unlock()
		g.ephemeral(ctx, cb.Channel.ID, cb.User.ID, "This Slack conversation is no longer in the gateway checkpoint.")
		return
	}
	session := restartSession{ThreadID: threadID, Root: root, UserID: cb.User.ID, Expires: time.Now().Add(30 * time.Minute)}
	token := uuid.NewString()
	for id, saved := range g.restartSessions {
		if time.Now().After(saved.Expires) {
			delete(g.restartSessions, id)
		}
	}
	g.restartSessions[token] = session
	g.mu.Unlock()
	// Open immediately: Slack trigger IDs expire while MCP history is loading.
	view, err := g.client.OpenViewContext(ctx, cb.TriggerID, restartLoadingView("Loading previous runs…"))
	if err != nil {
		log.Printf("open restart modal: %v", err)
		return
	}
	go g.loadRestartView(ctx, cb.User.ID, token, "", view.View.ID, view.View.Hash, 0)
}

func (g *slackGateway) restartSession(token, user string) (restartSession, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	session, ok := g.restartSessions[token]
	if !ok || session.UserID != user || time.Now().After(session.Expires) {
		return session, fmt.Errorf("This restart form expired. Open Restart mission again.")
	}
	if session.Submitted {
		return session, fmt.Errorf("This restart was already submitted. Check the run links before starting another.")
	}
	return session, nil
}

func (g *slackGateway) loadRestartView(ctx context.Context, user, token, selected, viewID, hash string, page int) {
	session, err := g.restartSession(token, user)
	var view slack.ModalViewRequest
	if err == nil {
		view, err = g.restartModal(ctx, token, session, selected, page)
	}
	if err != nil {
		view = restartLoadingView(err.Error())
	}
	if _, err := g.client.UpdateViewContext(ctx, view, "", hash, viewID); err != nil {
		log.Printf("update restart modal: %v", err)
	}
}

func (g *slackGateway) restartModal(ctx context.Context, token string, session restartSession, selected string, page int) (slack.ModalViewRequest, error) {
	runs, err := g.restartableRuns(ctx, session.ThreadID)
	if err != nil {
		return slack.ModalViewRequest{}, err
	}
	if len(runs) == 0 {
		return slack.ModalViewRequest{}, fmt.Errorf("No saved runs are available.")
	}
	const pageSize = 100
	if page < 0 {
		page = 0
	}
	lastPage := (len(runs) - 1) / pageSize
	if page > lastPage {
		page = lastPage
	}
	start := page * pageSize
	end := start + pageSize
	if end > len(runs) {
		end = len(runs)
	}
	total := len(runs)
	runs = runs[start:end]
	if selected == "" {
		selected = runs[0].ID
	}
	var chosen *runDetails
	var options []*slack.OptionBlockObject
	var initial *slack.OptionBlockObject
	for i := range runs {
		run := &runs[i]
		opt := slack.NewOptionBlockObject(run.ID, slack.NewTextBlockObject(slack.PlainTextType, truncate(run.MissionName+" · "+run.ID, maxSelectOptionText), false, false), nil)
		options = append(options, opt)
		if run.ID == selected {
			chosen, initial = run, opt
		}
	}
	if chosen == nil {
		return slack.ModalViewRequest{}, fmt.Errorf("The selected run is not available in this conversation.")
	}
	inputs, err := g.mcp.missionInputs(ctx, chosen.MissionName)
	if err != nil {
		return slack.ModalViewRequest{}, err
	}
	for i := range inputs {
		if value, ok := chosen.Inputs[inputs[i].Name]; ok && !inputs[i].Protected {
			inputs[i].Default, _ = json.Marshal(value)
		}
	}
	channel, _ := splitSlackThreadRef(session.Root)
	form := startForm{Mission: chosen.MissionName, RestartToken: token, SelectedRun: selected, Channel: channel, RestartPage: page}
	view := startModal(nil, form, inputs)
	view.CallbackID = restartCallback
	view.Title = slack.NewTextBlockObject(slack.PlainTextType, "Restart mission", false, false)
	selectRun := slack.NewOptionsSelectBlockElement(slack.OptTypeStatic, slack.NewTextBlockObject(slack.PlainTextType, "Select a previous run", false, false), restartRunAction, options...)
	selectRun.InitialOption = initial
	view.Blocks.BlockSet[0] = slack.NewActionBlock(restartRunBlock, selectRun)
	if total > pageSize {
		var navigation []slack.BlockElement
		if page > 0 {
			navigation = append(navigation, slack.NewButtonBlockElement(restartEarlierAction, fmt.Sprint(page-1), slack.NewTextBlockObject(slack.PlainTextType, "Earlier runs", false, false)))
		}
		if end < total {
			navigation = append(navigation, slack.NewButtonBlockElement(restartLaterAction, fmt.Sprint(page+1), slack.NewTextBlockObject(slack.PlainTextType, "Later runs", false, false)))
		}
		view.Blocks.BlockSet = append(view.Blocks.BlockSet, slack.NewActionBlock("sq-restart-pages", navigation...))
	}
	intro := slack.NewSectionBlock(slack.NewTextBlockObject(slack.PlainTextType, "Starts a new run in this thread using the selected inputs. Choose a previous run and edit its inputs below.", false, false), nil, nil)
	view.Blocks.BlockSet = append([]slack.Block{intro}, view.Blocks.BlockSet...)
	// New block IDs keep values from the previously selected run from sticking
	// when Slack redraws a modal with another run's initial values.
	for _, block := range view.Blocks.BlockSet {
		if input, ok := block.(*slack.InputBlock); ok {
			input.BlockID = selected + "::" + input.BlockID
		}
	}
	return view, nil
}

func (g *slackGateway) onRestartSubmitted(ctx context.Context, req *socketmode.Request, cb slack.InteractionCallback) {
	g.ack(req)
	go func() {
		if err := g.restartFromSubmission(ctx, cb); err != nil {
			form := readStartForm(cb.View.PrivateMetadata)
			g.mu.Lock()
			session := g.restartSessions[form.RestartToken]
			g.mu.Unlock()
			channel, _ := splitSlackThreadRef(session.Root)
			if channel == "" {
				channel = form.Channel
			}
			if channel != "" {
				g.ephemeral(ctx, channel, cb.User.ID, err.Error())
			}
		}
	}()
}

func (g *slackGateway) restartFromSubmission(ctx context.Context, cb slack.InteractionCallback) error {
	form := readStartForm(cb.View.PrivateMetadata)
	session, err := g.restartSession(form.RestartToken, cb.User.ID)
	if err != nil {
		return err
	}
	// Serialize retries with normal messages and with other restart forms for
	// this thread. A second form will see the newly recorded run as active.
	unlock := g.lockConversation(session.ThreadID)
	defer unlock()
	g.mu.Lock()
	saved, exists := g.restartSessions[form.RestartToken]
	if !exists || saved.UserID != cb.User.ID || time.Now().After(saved.Expires) {
		g.mu.Unlock()
		return fmt.Errorf("This restart form expired. Open Restart mission again.")
	}
	if saved.Submitted {
		g.mu.Unlock()
		return fmt.Errorf("This restart was already submitted.")
	}
	saved.Submitted = true
	g.restartSessions[form.RestartToken] = saved
	c := g.conversations[session.ThreadID]
	if c == nil || c.Root != session.Root {
		g.mu.Unlock()
		return fmt.Errorf("The saved Slack conversation is no longer available.")
	}
	g.mu.Unlock()
	runs, err := g.restartableRuns(ctx, session.ThreadID)
	if err != nil {
		return err
	}
	var selected runDetails
	for _, run := range runs {
		if run.ID == form.SelectedRun {
			selected = run
			break
		}
	}
	if selected.ID == "" {
		return fmt.Errorf("The selected run is no longer available.")
	}
	schema, err := g.mcp.missionInputs(ctx, selected.MissionName)
	if err != nil {
		return err
	}
	inputs, err := restartInputs(cb, form, selected, schema)
	if err != nil {
		return err
	}
	started, err := g.mcp.startMission(ctx, selected.MissionName, inputs, session.ThreadID)
	if err != nil {
		return fmt.Errorf("Couldn't confirm the restart: %w. Check run history before retrying.", err)
	}
	g.rememberMission(session.ThreadID, started.MissionID, selected.MissionName, started.RunURL)
	if err := g.refreshRoot(ctx, session.ThreadID); err != nil {
		return fmt.Errorf("Run %s started, but its Slack link could not be updated: %w", started.MissionID, err)
	}
	return nil
}

// restartInputs accepts only editable fields from the current definition.
// Squadron resolves protected values from its config for the new run.
func restartInputs(cb slack.InteractionCallback, form startForm, selected runDetails, schema []missionInput) (map[string]any, error) {
	// Decode fields with the shared start-form parser, then allow only inputs
	// from the current definition. Protected values stay out of the modal.
	form.Mission = selected.MissionName
	metadata, _ := json.Marshal(form)
	cb.View.CallbackID = startCallbackID
	cb.View.PrivateMetadata = string(metadata)
	if cb.View.State == nil {
		return nil, fmt.Errorf("Restart inputs are missing.")
	}
	values := make(map[string]map[string]slack.BlockAction)
	for id, actions := range cb.View.State.Values {
		prefix := form.SelectedRun + "::"
		if len(id) > len(prefix) && id[:len(prefix)] == prefix {
			values[id[len(prefix):]] = actions
		}
	}
	cb.View.State = &slack.ViewState{Values: values}
	_, parsed, ok := startInputsFromSubmission(cb)
	if !ok {
		return nil, fmt.Errorf("Restart inputs are invalid.")
	}
	inputs := make(map[string]any)
	for _, input := range schema {
		if input.Protected {
			continue
		}
		if value, ok := parsed[input.Name]; ok {
			inputs[input.Name] = value
		}
	}
	return inputs, nil
}
