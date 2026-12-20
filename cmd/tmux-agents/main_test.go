package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// TestMain keeps the project colors file out of the user's cache.
func TestMain(m *testing.M) {
	dir, _ := os.MkdirTemp("", "ta-cache")
	projectColorsFile = filepath.Join(dir, "project-colors")
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func TestProjectsKeepTheirColor(t *testing.T) {
	agents := []agent{{project: "/r/a"}, {project: "/r/b"}, {project: "/r/a"}}
	assignColors(agents)
	if agents[0].color == agents[1].color || agents[0].color != agents[2].color {
		t.Fatalf("colors %q, want a and b apart, both a agents alike", []any{agents[0].color, agents[1].color, agents[2].color})
	}
	projectColors.byProject = nil // a new dashboard, with a alone in the list: b still keeps its color
	again := []agent{{project: "/r/b"}}
	assignColors(again)
	if again[0].color != agents[1].color {
		t.Errorf("b got %q, before %q", again[0].color, agents[1].color)
	}
	// Another dashboard saved a color for a project this one has not seen yet: it is used, not picked again.
	f, _ := os.OpenFile(projectColorsFile, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("/r/c\t5\n")
	f.Close()
	other := []agent{{project: "/r/c"}}
	assignColors(other)
	if other[0].color != palette[5] {
		t.Errorf("c got %q, the other dashboard saved %q", other[0].color, palette[5])
	}
}

func TestCardShowsYourNoteAndTheAgentsStatusAndEditsTheNote(t *testing.T) {
	m, _, calls := newModel(t, "")
	press(m, "2") // the agent with a note and a status
	view := ansi.Strip(m.View().Content)
	for _, want := range []string{"note   remember this", "doing  fixing the bug", "needs  pick a name"} {
		if !strings.Contains(view, want) {
			t.Fatalf("the card lacks %q:\n%s", want, view)
		}
	}
	if line := view[strings.Index(view, "doing  fixing the bug"):]; !strings.Contains(line[:strings.Index(line, "\n")], " 2m") {
		t.Errorf("the status line does not say how old it is:\n%s", view)
	}
	press(m, "e", "!", "enter")
	if !contains(calls(), "set_note %2 remember this!") || m.noting {
		t.Errorf("enter did not save the edited note: %q", calls())
	}
}

func TestTabShowsTheCardInFullInPlaceOfTheList(t *testing.T) {
	m, _, _ := newModel(t, "")
	press(m, "2", "tab")
	view := ansi.Strip(m.View().Content)
	if !strings.Contains(view, "Needs from you") || !strings.Contains(view, "remember this") || strings.Contains(view, "Waiting") {
		t.Fatalf("tab did not replace the list with the full card:\n%s", view)
	}
	press(m, "j", "tab")
	if view := ansi.Strip(m.View().Content); !strings.Contains(view, "Waiting") || m.selected != 1 {
		t.Errorf("tab did not go back to the list with the same agent highlighted:\n%s", view)
	}
}

func TestCardCountsSubagentsAndTabListsThem(t *testing.T) {
	m, _, _ := newModel(t, "")
	press(m, "2")
	if view := ansi.Strip(m.View().Content); !strings.Contains(view, "agents ⦿ 1 running · 1 done") {
		t.Fatalf("the card does not count the subagents:\n%s", view)
	}
	press(m, "tab")
	view := ansi.Strip(m.View().Content)
	for _, want := range []string{"⦿ Busy · ⚙ bash Running tests", "○ Find the bug"} {
		if !strings.Contains(view, want) {
			t.Errorf("the full card lacks %q:\n%s", want, view)
		}
	}
}

func TestNumbersHighlightAgents(t *testing.T) {
	m, _, _ := newModel(t, "")
	press(m, "3")
	if a := m.agent(); a == nil || a.pane != "%3" {
		t.Errorf("3 highlighted %+v, want the third agent", a)
	}
	press(m, "9") // past the end: stays
	if a := m.agent(); a == nil || a.pane != "%3" {
		t.Errorf("9 highlighted %+v", a)
	}
}

func TestQuestionMarkListsKeybindingsInAFixedBoxWithTooltips(t *testing.T) {
	m, _, _ := newModel(t, "")
	press(m, "?")
	titleRow := func() int {
		for i, line := range strings.Split(ansi.Strip(m.View().Content), "\n") {
			if strings.Contains(line, "Keybindings") {
				return i
			}
		}
		t.Fatalf("? shows no keybindings:\n%s", ansi.Strip(m.View().Content))
		return -1
	}
	row := titleRow()
	// No tooltip for an obvious key: the box ends right after the list.
	if view := ansi.Strip(m.View().Content); !strings.Contains(view, "close") || !strings.Contains(strings.SplitAfter(view, "q/esc")[1], "╰") ||
		strings.Count(strings.Split(strings.SplitAfter(view, "q/esc")[1], "╰")[0], "\n") != 1 {
		t.Errorf("an empty tooltip still shows:\n%s", view)
	}
	press(m, "j") // moves through the keys, not the agents
	if !strings.Contains(ansi.Strip(m.View().Content), "Numbers follow the visible list") || titleRow() != row {
		t.Errorf("1-9's tooltip missing or the box moved:\n%s", ansi.Strip(m.View().Content))
	}
	press(m, "j", "j", "j") // ctrl+r, the longest tooltip
	if titleRow() != row {
		t.Errorf("the box moved with a longer tooltip:\n%s", ansi.Strip(m.View().Content))
	}

	m.Update(tea.WindowSizeMsg{Width: 100, Height: 14}) // too short for every key at once
	for m.menu.sel < len(keybindings)-1 {
		press(m, "j")
	}
	if view := ansi.Strip(m.View().Content); !strings.Contains(view, "q/esc") || strings.Contains(view, "↑/k ↓/j") {
		t.Errorf("not scrolled to the last key:\n%s", view)
	}
	if cmd := m.key(tea.KeyPressMsg{Code: tea.KeyEscape}); cmd != nil || m.menu != nil || m.selected != 0 {
		t.Errorf("esc should close the panel, not the dashboard; selected %d", m.selected)
	}
}

func TestTheWheelLeavesTheChatAloneUnderAMenu(t *testing.T) {
	m, _, _ := newModel(t, "")
	press(m, "down", "?") // the agent with a long chat, then the keybindings over it
	offset, wanted := m.chat.Offset(), m.wanted
	m.Update(tea.MouseWheelMsg{X: 60, Y: 5, Button: tea.MouseWheelUp})
	if m.chat.Offset() != offset || m.wanted != wanted {
		t.Errorf("the hidden chat scrolled: offset %d → %d, wanted %d → %d", offset, m.chat.Offset(), wanted, m.wanted)
	}
	press(m, "esc")
	m.Update(tea.MouseWheelMsg{X: 60, Y: 5, Button: tea.MouseWheelUp})
	if m.chat.Offset() >= offset {
		t.Errorf("without the menu the wheel should scroll the chat: offset %d → %d", offset, m.chat.Offset())
	}
}

func TestOneGitSummaryAtATime(t *testing.T) {
	m, _, _ := newModel(t, "")
	m.fetching = false // newModel dropped what Init started
	m.changesDir = "/a"
	first := m.fetchChanges()
	m.changesDir = "/b" // another agent highlighted while /a's summary runs
	if first == nil || m.fetchChanges() != nil {
		t.Fatal("a second git summary started while the first ran")
	}
	m.Update(changesMsg{"/a", ""}) // once it arrives, the one asked for since starts
	if !m.fetching || m.changesDir != "" {
		t.Errorf("/b's summary did not start after /a's: fetching=%v pending=%q", m.fetching, m.changesDir)
	}
}

func TestPromptsListsTasksAndJumpsToOne(t *testing.T) {
	m, _, _ := newModel(t, "")
	t0 := time.Now().Add(-2 * time.Hour).UTC()
	var b strings.Builder
	line := func(id, parent, role string, at time.Duration, part map[string]any) {
		e, _ := json.Marshal(map[string]any{"type": "message", "id": id, "parentId": parent, "timestamp": t0.Add(at).Format(time.RFC3339Nano),
			"message": map[string]any{"role": role, "content": []any{part}}})
		b.Write(append(e, '\n'))
	}
	text := func(s string) map[string]any { return map[string]any{"type": "text", "text": s} }
	line("p1", "", "user", 0, text("first task\nwith details"))
	line("c1", "p1", "assistant", time.Minute, map[string]any{"type": "toolCall", "id": "c1", "name": "bash", "arguments": map[string]any{"command": "ls"}})
	line("s1", "c1", "user", 2*time.Minute, text("steering it mid-run")) // follows a step: part of the first task
	parent := "s1"
	for i := range 2 * chatBlocks { // pushes the first prompt out of what the chat loads at first
		id := fmt.Sprint("a", i)
		line(id, parent, "assistant", 3*time.Minute, text(fmt.Sprint("answer ", i)))
		parent = id
	}
	line("p2", parent, "user", 10*time.Minute, text("second task"))
	line("r2", "p2", "assistant", 25*time.Minute, text("done"))
	line("q2", "r2", "user", 25*time.Minute+time.Second/2, text("queued while it worked")) // delivered as it ended
	line("r3", "q2", "assistant", 30*time.Minute, text("done too"))
	session := filepath.Join(t.TempDir(), "s.jsonl")
	os.WriteFile(session, []byte(b.String()), 0o644)
	m.agents[2].transcript, m.agents[2].state = session, "done"
	press(m, "3", "p")

	view := ansi.Strip(m.View().Content)
	for _, want := range []string{"Prompts  2/2", "2h ago  first task", "1h ago  second task"} {
		if !strings.Contains(view, want) {
			t.Fatalf("prompts list lacks %q:\n%s", want, view)
		}
	}
	for _, row := range []string{"first task", "second task"} { // how long each took, at the right edge
		took := map[string]string{"first task": "10m", "second task": "20m"}[row]
		if line := view[strings.Index(view, row):]; !strings.HasSuffix(strings.TrimRight(line[:strings.Index(line, "\n")], " │"), took) {
			t.Errorf("the %s row does not end with %s:\n%s", row, took, view)
		}
	}
	press(m, "k", "enter")
	if m.menu != nil || !strings.HasPrefix(strings.TrimSpace(ansi.Strip(m.chat.View())), "first task") {
		t.Errorf("enter did not put the first prompt at the top of the chat:\n%s", ansi.Strip(m.chat.View()))
	}
}

// fakeAgent is the omp integration's socket: it serves a draft and pushes live snapshots.
type fakeAgent struct {
	draft string
	subs  chan net.Conn
}

func serveAgent(t *testing.T, draft string) (*fakeAgent, string) {
	dir, _ := os.MkdirTemp("/tmp", "ta") // unix socket paths are capped at ~100 bytes
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "a.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	agent := &fakeAgent{draft: draft, subs: make(chan net.Conn, 1)}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			var req struct{ Op, Text string }
			line, _ := bufio.NewReader(conn).ReadBytes('\n')
			json.Unmarshal(line, &req)
			switch req.Op {
			case "get_draft":
				json.NewEncoder(conn).Encode(map[string]string{"draft": agent.draft})
			case "set_draft":
				agent.draft = req.Text
				conn.Write([]byte(`{"ok":true}` + "\n"))
			case "subscribe":
				agent.subs <- conn
				continue
			}
			conn.Close()
		}
	}()
	return agent, path
}

func (a *fakeAgent) push(t *testing.T, live map[string]any) {
	conn := <-a.subs
	defer func() { a.subs <- conn }()
	if err := json.NewEncoder(conn).Encode(live); err != nil {
		t.Fatal(err)
	}
}

// fakeMain stands in for main.sh: a blocked agent without a session, a working titled one with a long
// transcript, and a finished one nobody has looked at yet. Calls are logged.
func fakeMain(t *testing.T, socket string) (string, func() []string) {
	dir := t.TempDir()
	var b strings.Builder
	b.WriteString(`{"type":"title","title":"Fix the bug"}` + "\n")
	for i := range 100 {
		parent := any(nil)
		if i > 0 {
			parent = fmt.Sprint(i - 1)
		}
		line, _ := json.Marshal(map[string]any{"type": "message", "id": fmt.Sprint(i), "parentId": parent,
			"message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": fmt.Sprintf("answer %d", i)}}}})
		b.Write(append(line, '\n'))
	}
	session := filepath.Join(dir, "t.jsonl")
	os.WriteFile(session, []byte(b.String()), 0o644)
	// Its subagents: an omp one still on a tool call, a Claude Code one that answered.
	os.MkdirAll(filepath.Join(dir, "t", "subagents"), 0o755)
	os.WriteFile(filepath.Join(dir, "t", "Busy.jsonl"), []byte(`{"type":"message","id":"1","parentId":null,"message":{"role":"assistant","content":[{"type":"toolCall","id":"c","name":"bash","arguments":{"i":"Running tests"}}]}}`+"\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "t", "subagents", "agent-a.jsonl"), []byte(`{"uuid":"1","parentUuid":null,"isSidechain":true,"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"found it"}]}}`+"\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "t", "subagents", "agent-a.meta.json"), []byte(`{"description":"Find the bug"}`), 0o644)
	log := filepath.Join(dir, "calls")
	script := filepath.Join(dir, "main.sh")
	os.WriteFile(script, []byte(fmt.Sprintf(`#!/usr/bin/env bash
printf '%%s\n' "$*" >>'%[1]s'
[[ $1 == "${FAKE_FAIL:-}" ]] && exit 1
case "$1" in
list_agents)
    printf '%%%%1\tblocked\ts:1.0\tclaude\t~/a\t\t\t\t%%s\n' "$(( $(date +%%s) - 180 ))"
    printf '%%%%2\tworking\ts:2.0\tomp\t%[4]s\t%[2]s\t%[3]s\t\t%%s\tremember this\tfixing the bug\tpick a name\t%%s\n' "$(( $(date +%%s) - 180 ))" "$(( $(date +%%s) - 120 ))"
    grep -q '^close_agent %%3' '%[1]s' || printf '%%%%3\tdone\ts:3.0\tomp\t~/c\t\t\t1\t%%s\n' "$(( $(date +%%s) - 7200 ))" ;;
esac
`, log, session, socket, dir)), 0o755)
	return script, func() []string {
		out, _ := os.ReadFile(log)
		return strings.Split(strings.TrimSpace(string(out)), "\n")
	}
}

func newModel(t *testing.T, socket string) (*model, chan tea.Msg, func() []string) {
	script, calls := fakeMain(t, socket)
	msgs := make(chan tea.Msg, 100)
	m := newDashboard(script)
	m.send = func(msg tea.Msg) { msgs <- msg }
	m.Init()
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	return m, msgs, calls
}

func press(m *model, keys ...string) {
	for _, k := range keys {
		var msg tea.KeyPressMsg
		switch k {
		case "enter":
			msg = tea.KeyPressMsg{Code: tea.KeyEnter}
		case "tab":
			msg = tea.KeyPressMsg{Code: tea.KeyTab}
		case "esc":
			msg = tea.KeyPressMsg{Code: tea.KeyEscape}
		case "down":
			msg = tea.KeyPressMsg{Code: tea.KeyDown}
		case "pgup":
			msg = tea.KeyPressMsg{Code: tea.KeyPgUp}
		case "ctrl+r":
			msg = tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl}
		case "ctrl+j":
			msg = tea.KeyPressMsg{Code: 'j', Mod: tea.ModCtrl}
		default:
			msg = tea.KeyPressMsg{Code: []rune(k)[0], Text: k}
		}
		m.Update(msg)
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func TestListIsGroupedAndShowsNamesAndWhatNeedsYou(t *testing.T) {
	m, _, _ := newModel(t, "")
	rows, owners := m.listRows()
	var lines []string
	for i, row := range rows {
		if owners[i] < 0 || i == 0 || owners[i] != owners[i-1] { // headers, spacers and each agent's first line
			lines = append(lines, strings.TrimSpace(ansi.Strip(row)))
		}
	}
	want := []string{"Waiting", "● s:1.0 needs input", "", "Running", "Fix the bug", "", "Idle", "● s:3.0 finished"}
	for i := range want {
		if i >= len(lines) || !strings.Contains(lines[i], want[i]) || (want[i] == "") != (lines[i] == "") {
			t.Fatalf("rows %q, want %q", lines, want)
		}
	}
	if !strings.HasSuffix(lines[1], " 3m") || !strings.HasSuffix(lines[4], " 3m") || !strings.HasSuffix(lines[7], " 2h") {
		t.Errorf("every agent shows how long it has been in its state: %q", lines)
	}
	m.agents = m.agents[:1] // no running or idle agents: no empty sections
	if rows, _ := m.listRows(); len(rows) != 3 {
		t.Errorf("rows %q", rows)
	}
}

func TestNJumpsToTheNextAgentNeedingYou(t *testing.T) {
	m, _, _ := newModel(t, "") // %1 blocked, %2 working, %3 finished unread
	press(m, "n")
	if a := m.agent(); a == nil || a.pane != "%3" {
		t.Fatalf("n highlighted %+v, want %%3 (skipping the running %%2)", a)
	}
	press(m, "n") // wraps around
	if a := m.agent(); a == nil || a.pane != "%1" {
		t.Errorf("n highlighted %+v, want %%1", a)
	}
}

func TestOpensOnTheFocusedAgent(t *testing.T) {
	script, _ := fakeMain(t, "")
	m := newDashboard(script)
	m.send = func(tea.Msg) {}
	m.focus = "%3"
	m.Init()
	if a := m.agent(); a == nil || a.pane != "%3" {
		t.Errorf("highlighted %+v, want the focused pane %%3", a)
	}
}

func TestUpDownWrapAround(t *testing.T) {
	m, _, _ := newModel(t, "")
	press(m, "up")
	if last := len(m.agents) - 1; m.selected != last {
		t.Errorf("up from the top selected %d, want the last agent %d", m.selected, last)
	}
	press(m, "down")
	if m.selected != 0 {
		t.Errorf("down from the bottom selected %d, want 0", m.selected)
	}
}

func TestChatShowsTheNewestAndLoadsOlderOnScroll(t *testing.T) {
	m, _, _ := newModel(t, "")
	press(m, "down")
	if got := len(m.chat.Blocks); got != chatBlocks || !m.chat.More {
		t.Fatalf("blocks=%d more=%v", got, m.chat.More)
	}
	for range 40 {
		press(m, "pgup")
	}
	if got := len(m.chat.Blocks); got <= chatBlocks {
		t.Errorf("scrolling to the top did not load older blocks: %d", got)
	}
}

func TestNewSessionShowsAnEmptyChatNotThePreviousOne(t *testing.T) {
	m, _, _ := newModel(t, "")
	press(m, "down") // the agent with a long transcript
	// Reported, but omp writes it with the first message.
	m.agents[2].transcript = filepath.Join(t.TempDir(), "new.jsonl")
	press(m, "down")
	if len(m.chat.Blocks) != 0 {
		t.Errorf("chat shows %d blocks of another session", len(m.chat.Blocks))
	}
}

func TestReplyContinuesTheAgentsDraft(t *testing.T) {
	agent, socket := serveAgent(t, "half typed")
	m, _, calls := newModel(t, socket)
	press(m, "down", "ctrl+r")
	if got := m.reply.Value(); got != "half typed" {
		t.Fatalf("reply starts with %q", got)
	}
	press(m, " ", "o", "k", "ctrl+j", "x", "esc")
	if agent.draft != "half typed ok\nx" {
		t.Errorf("cancelling should keep the edits in the agent: %q", agent.draft)
	}
	press(m, "ctrl+r", "!", "enter")
	if agent.draft != "half typed ok\nx!" || !contains(calls(), "reply_agent %2 ") {
		t.Errorf("draft %q, calls %q", agent.draft, calls())
	}
}

func TestReplyDoesNotOpenWithoutTheAgentsDraft(t *testing.T) {
	m, _, _ := newModel(t, filepath.Join(t.TempDir(), "gone.sock"))
	press(m, "down", "ctrl+r")
	if m.replying || m.notice == "" {
		t.Errorf("replying=%v notice=%q: typing here would replace the draft the agent could not report", m.replying, m.notice)
	}
}

func TestAReplyThatCouldNotBeTypedIsKept(t *testing.T) {
	t.Setenv("FAKE_FAIL", "reply_agent") // e.g. the pane closed while the reply was typed
	m, _, _ := newModel(t, "")
	press(m, "ctrl+r", "h", "i", "enter")
	if !m.replying || m.reply.Value() != "hi" || m.notice == "" {
		t.Errorf("replying=%v value=%q notice=%q", m.replying, m.reply.Value(), m.notice)
	}
}

func TestAListOlderThanAReloadIsDropped(t *testing.T) {
	m, _, _ := newModel(t, "")
	m.Update(agentsMsg{m.listGen - 1, nil})
	if len(m.agents) != 3 {
		t.Errorf("a list loaded before the last reload replaced it: %d agents", len(m.agents))
	}
}

func TestPeriodicRefreshRunsOutsideUpdate(t *testing.T) {
	m, _, calls := newModel(t, "")
	before := len(calls())
	var cmd tea.Cmd
	for range fps {
		_, cmd = m.Update(tickMsg{})
	}
	if len(calls()) != before || !m.loading {
		t.Fatalf("list_agents ran inside Update: %q", calls()[before:])
	}
	// Run what Update handed back, as Bubble Tea would, and deliver the agent list.
	var pending []tea.Cmd
	for pending = append(pending, cmd); len(pending) > 0; pending = pending[1:] {
		if pending[0] == nil {
			continue
		}
		switch msg := pending[0]().(type) {
		case tea.BatchMsg:
			pending = append(pending, msg...)
		case agentsMsg:
			m.Update(msg)
		}
	}
	if m.loading || len(calls()) != before+1 || len(m.agents) != 3 {
		t.Errorf("loading=%v agents=%d calls %q", m.loading, len(m.agents), calls()[before:])
	}
}

func TestBlockedAgentReplyTypesIntoThePane(t *testing.T) {
	m, _, calls := newModel(t, "")
	press(m, "ctrl+r", "y", "e", "s", "enter")
	if !contains(calls(), "reply_agent %1 yes") {
		t.Errorf("calls %q", calls())
	}
}

func TestFilterNarrowsTheList(t *testing.T) {
	m, _, _ := newModel(t, "")
	press(m, "/", "o", "m", "p")
	if len(m.agents) != 2 || m.agents[0].command != "omp" {
		t.Fatalf("filtered to %+v", m.agents)
	}
	press(m, "enter", "esc") // keep it, then clear it outside the input
	if len(m.agents) != 3 || m.filtering {
		t.Errorf("after esc: %d agents, filtering=%v", len(m.agents), m.filtering)
	}
}

func TestChangesSummarizesTheDiff(t *testing.T) {
	dir := t.TempDir()
	git := func(args ...string) {
		if out, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	git("init", "-q")
	os.WriteFile(filepath.Join(dir, "a"), []byte("1\n2\n"), 0o644)
	git("add", "a")
	git("commit", "-qm", "init")
	if got := changes(dir); got != "" {
		t.Errorf("clean tree: %q", got)
	}
	os.WriteFile(filepath.Join(dir, "a"), []byte("1\nchanged\nadded\n"), 0o644)
	if got := changes(dir); got != "1 file +2 −1" {
		t.Errorf("got %q", got)
	}
	git("branch", "base")
	git("branch", "--set-upstream-to=base")
	git("commit", "-qam", "ahead")
	if got := changes(dir); got != "⇡1" {
		t.Errorf("got %q", got)
	}
}

func TestReplyGoesToTheAgentItWasOpenedFor(t *testing.T) {
	m, _, calls := newModel(t, "")
	press(m, "down", "down", "ctrl+r", "h", "i")
	m.main("close_agent", "%3") // the agent exits while the reply is being typed
	for range fps {
		m.Update(tickMsg{})
	}
	m.Update(tea.MouseClickMsg{X: 1, Y: 1, Button: tea.MouseLeft})
	press(m, "enter")
	if got := calls(); !contains(got, "reply_agent %3 hi") || contains(got, "reply_agent %1 hi") {
		t.Errorf("calls %q", got)
	}
}

func TestTabRunsLazygitInPlaceOfTheChat(t *testing.T) {
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "lazygit"), []byte("#!/bin/sh\necho stub-lazygit\nread answer\n"), 0o755)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	m, msgs, _ := newModel(t, "")
	waitFor := func(what string, done func() bool) {
		t.Helper()
		for !done() {
			select {
			case msg := <-msgs:
				m.Update(msg)
			case <-time.After(5 * time.Second):
				t.Fatalf("no %s; view:\n%s", what, ansi.Strip(m.View().Content))
			}
		}
	}
	press(m, "down", "g")
	waitFor("lazygit", func() bool { return strings.Contains(m.View().Content, "stub-lazygit") })
	if view := ansi.Strip(m.View().Content); !strings.Contains(view, "Waiting") {
		t.Errorf("the agent list should stay next to lazygit:\n%s", view)
	}
	press(m, "enter") // goes to lazygit, which exits
	waitFor("the chat back", func() bool { return m.lazygit == nil })
}

func TestLiveReplyAndQueuedPromptsStream(t *testing.T) {
	agent, socket := serveAgent(t, "")
	m, msgs, _ := newModel(t, socket)
	press(m, "down")
	agent.push(t, map[string]any{"text": "streaming **now**", "streaming": true, "queued": []string{"also do this"}})
	select {
	case msg := <-msgs:
		m.Update(msg)
	case <-time.After(2 * time.Second):
		t.Fatal("no live update")
	}
	var lines []string
	for _, l := range m.chat.Lines() {
		if s := strings.TrimSpace(ansi.Strip(l)); s != "" {
			lines = append(lines, s)
		}
	}
	tail := strings.Join(lines[len(lines)-5:], "\n") // reply, then the quoted prompt with its marker
	if !strings.Contains(tail, "streaming now") || !strings.Contains(tail, "also do this") || !strings.Contains(tail, "queued") {
		t.Errorf("tail:\n%s", tail)
	}
	if !strings.Contains(ansi.Strip(m.status()), "writing") {
		t.Errorf("status %q", ansi.Strip(m.status()))
	}
	// The agent hangs up mid-reply (killed): what it was streaming goes.
	conn := <-agent.subs
	conn.Close()
	for m.live.Streaming {
		select {
		case msg := <-msgs:
			m.Update(msg)
		case <-time.After(2 * time.Second):
			t.Fatal("no end of the subscription")
		}
	}
	if got := ansi.Strip(strings.Join(m.chat.Lines(), "\n")); strings.Contains(got, "streaming now") || strings.Contains(got, "also do this") {
		t.Errorf("the dead reply is still shown:\n%s", got)
	}
}

func TestEnterSwitchesAndCloses(t *testing.T) {
	m, _, calls := newModel(t, "")
	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd == nil || cmd() != tea.Quit() || !contains(calls(), "switch_agent %1") {
		t.Errorf("calls %q", calls())
	}
}

func TestQClosesButTypesInAReply(t *testing.T) {
	m, _, calls := newModel(t, "")
	press(m, "ctrl+r", "q", "enter")
	_, cmd := m.Update(tea.KeyPressMsg{Code: 'q', Text: "q"})
	if !contains(calls(), "reply_agent %1 q") || cmd == nil || cmd() != tea.Quit() {
		t.Errorf("calls %q", calls())
	}
}

func TestCloseNeedsConfirmation(t *testing.T) {
	m, _, calls := newModel(t, "")
	press(m, "down", "down", "x", "esc", "x")
	if contains(calls(), "close_agent %3") {
		t.Fatal("closed without confirmation")
	}
	press(m, "x")
	time.Sleep(300 * time.Millisecond) // close runs detached
	if !contains(calls(), "close_agent %3") {
		t.Errorf("calls %q", calls())
	}
}

func TestCtrlArrowsMoveByWordInTheReply(t *testing.T) {
	m, _, _ := newModel(t, "")
	press(m, "ctrl+r", "one two three")
	m.Update(tea.KeyPressMsg{Code: tea.KeyLeft, Mod: tea.ModCtrl})
	m.Update(tea.KeyPressMsg{Code: tea.KeyLeft, Mod: tea.ModCtrl})
	press(m, "X")
	m.Update(tea.KeyPressMsg{Code: tea.KeyRight, Mod: tea.ModCtrl})
	press(m, "Y")
	if got := m.reply.Value(); got != "one Xtwo threeY" && got != "one XtwoY three" {
		t.Errorf("reply %q", got)
	}
}
