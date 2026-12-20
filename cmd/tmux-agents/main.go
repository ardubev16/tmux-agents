// Agent dashboard: agents on the left, the highlighted agent's chat on the right.
//
// The chat is rendered from the agent's session file, so it reflows to any width and stays visible while
// the agent's pane shows something else (e.g. $EDITOR on a prompt). Agents that serve a socket (omp) also
// stream their in-progress reply and share their prompt draft. Everything touching tmux goes through
// main.sh callbacks, so this program stays tmux-free.
package main

import (
	"fmt"
	"image/color"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/ardubev16/tmux-agents/internal/agentsocket"
	"github.com/ardubev16/tmux-agents/internal/chat"
	"github.com/ardubev16/tmux-agents/internal/term"
	"github.com/ardubev16/tmux-agents/internal/theme"
	"github.com/ardubev16/tmux-agents/internal/transcript"
	"github.com/charmbracelet/x/ansi"
)

const (
	chatBlocks = 40 // newest blocks rendered when opening an agent's chat, and added per scroll to the top
	fps        = 12
)

var spinner = []rune("⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏")

// Same glyphs and colors as the status bar counters, in the theme's colors.
var stateStyles = map[string]struct {
	icon  string
	color color.Color
}{
	"done":    {"○", lipgloss.Color(theme.Current.Done)},
	"working": {"⦿", lipgloss.Color(theme.Current.Working)},
	"blocked": {"●", lipgloss.Color(theme.Current.Blocked)},
}

var (
	dim     = lipgloss.NewStyle().Faint(true)
	bold    = lipgloss.NewStyle().Bold(true)
	border  = lipgloss.NewStyle().Foreground(lipgloss.Color(theme.Current.Border))
	warning = lipgloss.NewStyle().Foreground(lipgloss.Color(theme.Current.Blocked))
	busy    = lipgloss.NewStyle().Foreground(lipgloss.Color(theme.Current.Working))
	// The context card's: muted labels, your note in the working color, needs in the code color (they differ in
	// every theme), the branch in the link color.
	branchStyle = lipgloss.NewStyle().Foreground(lipgloss.Color(theme.Current.Link))
	muted       = lipgloss.NewStyle().Foreground(lipgloss.Color(theme.Current.Muted))
	noteStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color(theme.Current.Working)).Bold(true)
	needsStyle  = lipgloss.NewStyle().Foreground(lipgloss.Color(theme.Current.Code))
)

// Agent list sections, in list_agents' order; empty ones are not shown. No state: a session opened but not prompted.
var groups = map[string]string{"blocked": "Waiting", "done": "Idle", "": "Idle", "working": "Running"}

// Distinct 256-color hues for project names.
var palette = []color.Color{lipgloss.Color("39"), lipgloss.Color("208"), lipgloss.Color("170"), lipgloss.Color("43"), lipgloss.Color("148"), lipgloss.Color("141")}

// Each project (a repo and its worktrees) keeps the color it got first, saved in a file so it stays the same in
// every dashboard and across restarts.
var projectColors struct {
	sync.Mutex
	byProject map[string]int // index into palette; nil until read from the file
}

var projectColorsFile = func() string {
	dir, _ := os.UserCacheDir()
	return filepath.Join(dir, "tmux-agents", "project-colors")
}()

// readProjectColors is the saved project colors; for a project saved twice (by two dashboards at once), the last.
func readProjectColors() map[string]int {
	colors := map[string]int{}
	data, _ := os.ReadFile(projectColorsFile) // missing: no project has a color yet
	for _, line := range strings.Split(string(data), "\n") {
		if p, i, ok := strings.Cut(line, "\t"); ok {
			if n, err := strconv.Atoi(i); err == nil && n >= 0 && n < len(palette) {
				colors[p] = n
			}
		}
	}
	return colors
}

// assignColors sets each agent's color: its project's, or for a new project the one fewest listed projects have.
func assignColors(agents []agent) {
	pc := &projectColors
	pc.Lock()
	defer pc.Unlock()
	// Another dashboard may have saved a color for a project this one has not seen: read the file again first.
	if pc.byProject == nil || slices.ContainsFunc(agents, func(a agent) bool { _, ok := pc.byProject[a.project]; return !ok }) {
		pc.byProject = readProjectColors()
	}
	used, counted := make([]int, len(palette)), map[string]bool{}
	for _, a := range agents {
		if c, ok := pc.byProject[a.project]; ok && !counted[a.project] {
			used[c]++
			counted[a.project] = true
		}
	}
	var added strings.Builder
	for i := range agents {
		p := agents[i].project
		c, ok := pc.byProject[p]
		if !ok {
			c = slices.Index(used, slices.Min(used))
			used[c]++
			pc.byProject[p] = c
			fmt.Fprintf(&added, "%s\t%d\n", p, c)
		}
		agents[i].color = palette[c]
	}
	if added.Len() > 0 {
		// Unsaved, a new project just gets a color again next time.
		path := projectColorsFile
		if os.MkdirAll(filepath.Dir(path), 0o755) == nil {
			if f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
				_, _ = f.WriteString(added.String())
				_ = f.Close()
			}
		}
	}
}

var projects sync.Map // folder -> its project, so git runs once per folder

// project is the main checkout of the repo dir is in, the same for all its worktrees (as main.sh's repo_root),
// else dir itself.
func project(dir string) string {
	if p, ok := projects.Load(dir); ok {
		return p.(string)
	}
	p := dir
	if out, err := exec.Command("git", "-C", dir, "rev-parse", "--path-format=absolute", "--git-common-dir").Output(); err == nil {
		p = filepath.Dir(strings.TrimSpace(string(out)))
	}
	projects.Store(dir, p)
	return p
}

// idleColor goes from the theme's done color through its working color to its blocked one as an agent sits idle.
func idleColor(idle time.Duration) color.Color {
	switch {
	case idle < 15*time.Minute:
		return lipgloss.Color(theme.Current.Done)
	case idle < time.Hour:
		return lipgloss.Color(theme.Current.Working)
	}
	return lipgloss.Color(theme.Current.Blocked)
}

type agent struct {
	pane, state, target, command, path, transcript, socket, unread, title, project, note string
	doing, needs                                                                         string      // the agent's own status
	since                                                                                int64       // epoch seconds the state began, 0 = unknown
	statusAt                                                                             int64       // epoch seconds of its status, 0 = none
	color                                                                                color.Color // its project's
}

// A blocked agent shows a dialog, so a reply answers it instead of touching the draft.
func (a agent) sharesDraft() bool { return a.socket != "" && a.state != "blocked" }

type (
	tickMsg   struct{}
	termMsg   struct{} // lazygit's screen changed or it exited
	agentsMsg struct {
		gen    int // listGen when it started loading
		agents []agent
	}
	changesMsg struct{ dir, git string }
	liveMsg    struct {
		gen  int
		live *agentsocket.Live // nil: the subscription ended
	}
)

type model struct {
	mainSh string
	send   func(tea.Msg)
	focus  string // the pane the dashboard was opened over: highlighted on open when it runs an agent

	all       []agent // as list_agents reports them; agents is what the filter lets through
	agents    []agent
	selected  int
	listTop   int // first visible row of the agent list
	frame     int
	closing   string     // pane waiting for a second x to confirm closing it
	git       string     // the highlighted agent's branch and changes, for its context card (gitLine)
	subagents []subagent // the highlighted agent's, newest first, for its context card
	notice    string     // an error to show until the next key

	// The per-second agent list and the git summary run in the background, so keys never wait for them.
	loading    bool   // an agentsMsg is on its way
	listGen    int    // bumped by reload, so a list that started loading before it is dropped
	fetching   bool   // a changesMsg is on its way
	changesDir string // folder whose git summary to fetch once the current update is done

	filtering bool
	filter    textinput.Model

	noting bool // editing the highlighted agent's note, in its context card
	note   textinput.Model

	cardOpen bool // the context card in full in place of the agent list (tab)
	cardTop  int  // its first visible line

	lazygit *term.Term // shown in place of the chat while it runs; gets every key

	chat        chat.Chat
	transcripts map[string]*transcript.Transcript // by path, so polls only parse appended lines
	wanted      int                               // newest blocks the chat shows; grows on scrolling up
	shown       string                            // what the chat shows, to skip identical re-renders

	live    agentsocket.Live // latest snapshot from the highlighted agent's socket
	liveGen int
	stop    chan struct{}

	replying bool
	reply    textarea.Model

	menu *menu // shown in place of the chat: the keybindings (?) or the session's prompts (p)

	width, height int
}

func run(mainSh string, args ...string) string {
	out, _ := exec.Command(mainSh, args...).Output()
	return string(out)
}

func (m *model) main(args ...string) string { return run(m.mainSh, args...) }

func (m *model) agent() *agent {
	if m.selected < len(m.agents) {
		return &m.agents[m.selected]
	}
	return nil
}

func tick() tea.Cmd {
	return tea.Tick(time.Second/fps, func(time.Time) tea.Msg { return tickMsg{} })
}

func (m *model) Init() tea.Cmd {
	m.reload()
	if i := slices.IndexFunc(m.agents, func(a agent) bool { return a.pane == m.focus }); i > 0 {
		m.selected = i
		m.agentChanged()
	}
	return tea.Batch(tick(), m.fetchChanges(), tea.RequestBackgroundColor)
}

// loadAgents reads list_agents and each agent's session name; safe to run in the background.
func loadAgents(mainSh string) []agent {
	var agents []agent
	for _, line := range strings.Split(strings.TrimRight(run(mainSh, "list_agents"), "\n"), "\n") {
		if line == "" {
			continue
		}
		f := append(strings.Split(line, "\t"), make([]string, 13)...)
		a := agent{pane: f[0], state: f[1], target: f[2], command: f[3], path: f[4], transcript: f[5], socket: f[6], unread: f[7],
			note: f[9], doing: f[10], needs: f[11]}
		a.statusAt, _ = strconv.ParseInt(f[12], 10, 64)
		a.since, _ = strconv.ParseInt(f[8], 10, 64)
		a.project = project(a.path)
		if a.transcript != "" {
			a.title = transcript.Title(a.transcript)
		}
		agents = append(agents, a)
	}
	assignColors(agents)
	return agents
}

// reload reads the agent list right away, after something the user did changed it.
func (m *model) reload() {
	m.listGen++
	m.all = loadAgents(m.mainSh)
	m.applyFilter()
	m.wantChanges()
}

// wantChanges asks for the highlighted agent's git summary, fetched in the background after this update.
func (m *model) wantChanges() {
	if a := m.agent(); a != nil {
		m.changesDir = a.path
	}
}

// fetchChanges fetches the git summary asked for, one at a time, so slow git runs neither pile up nor arrive out
// of order.
func (m *model) fetchChanges() tea.Cmd {
	dir := m.changesDir
	if dir == "" || m.fetching {
		return nil
	}
	m.changesDir, m.fetching = "", true
	return func() tea.Msg { return changesMsg{dir, gitLine(dir)} }
}

// applyFilter lists the agents matching the filter, keeping the highlighted one when it still matches.
func (m *model) applyFilter() {
	var prevPane, prevSocket string
	if previous := m.agent(); previous != nil {
		prevPane, prevSocket = previous.pane, previous.socket
	}
	m.agents, m.selected = nil, 0
	for _, a := range m.all {
		if fuzzy(name(a)+" "+a.target+" "+a.command, m.filter.Value()) {
			m.agents = append(m.agents, a)
		}
	}
	for i, a := range m.agents {
		if a.pane == prevPane {
			m.selected = i
		}
	}
	if a := m.agent(); a == nil || a.pane != prevPane || a.socket != prevSocket {
		m.agentChanged()
	}
}

// fuzzy reports whether the query's characters appear in s in order, ignoring case and spaces, like fzf.
func fuzzy(s, query string) bool {
	s = strings.ToLower(s)
	for _, r := range strings.ToLower(query) {
		if r == ' ' {
			continue
		}
		i := strings.IndexRune(s, r)
		if i < 0 {
			return false
		}
		s = s[i+utf8.RuneLen(r):]
	}
	return true
}

// gitLine is where the work in dir stands, for the context card: the branch checked out, then its changes; "" when
// dir is not in a git repo.
func gitLine(dir string) string {
	out, err := exec.Command("git", "-C", dir, "branch", "--show-current").Output()
	if err != nil {
		return ""
	}
	branch := strings.TrimSpace(string(out))
	if branch == "" {
		branch = "detached HEAD"
	}
	line := branchStyle.Render(branch)
	if c := changes(dir); c != "" {
		line += dim.Render(" · ") + busy.Render(c)
	}
	return line
}

// changes sums up dir's uncommitted changes to tracked files and the commits its upstream lacks, e.g.
// "3 files +40 −12 · ⇡2"; "" when there are neither or dir is not in a git repo.
func changes(dir string) string {
	git := func(args ...string) (string, error) {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "LC_ALL=C") // the output is parsed, so not translated
		out, err := cmd.Output()
		return strings.TrimSpace(string(out)), err
	}
	var parts []string
	if stat, err := git("diff", "--shortstat", "HEAD"); err == nil && stat != "" {
		var files, added, deleted int
		for _, part := range strings.Split(stat, ", ") {
			var n int
			var what string
			_, _ = fmt.Sscanf(part, "%d %s", &n, &what) // unknown parts leave n at 0
			switch {
			case strings.HasPrefix(what, "file"):
				files = n
			case strings.HasPrefix(what, "insertion"):
				added = n
			case strings.HasPrefix(what, "deletion"):
				deleted = n
			}
		}
		noun := "files"
		if files == 1 {
			noun = "file"
		}
		parts = append(parts, fmt.Sprintf("%d %s +%d −%d", files, noun, added, deleted))
	}
	// A branch without an upstream has nothing to compare with.
	if n, err := git("rev-list", "--count", "@{upstream}..HEAD"); err == nil && n != "0" {
		parts = append(parts, "⇡"+n)
	}
	return strings.Join(parts, " · ")
}

func (m *model) agentChanged() {
	a := m.agent()
	if a == nil || a.pane != m.closing {
		m.closing = ""
	}
	m.git = ""
	m.pollSubagents()
	m.wantChanges()
	if m.stop != nil {
		close(m.stop)
		m.stop = nil
	}
	m.live, m.wanted, m.menu, m.noting, m.cardTop = agentsocket.Live{}, chatBlocks, nil, false, 0
	m.liveGen++
	if a != nil && a.socket != "" {
		m.stop = make(chan struct{})
		gen, stop, socket, send := m.liveGen, m.stop, a.socket, m.send
		go func() {
			// Errors mean the agent is gone or the socket is stale: the session file still shows the chat.
			_ = agentsocket.Subscribe(socket, stop, func(live agentsocket.Live) { send(liveMsg{gen, &live}) })
			send(liveMsg{gen, nil})
		}()
	}
	m.pollChat(true)
	m.chat.ScrollEnd()
}

func (m *model) pollChat(force bool) {
	a := m.agent()
	key, exists := "", false
	if a != nil {
		key = a.pane
		// omp creates the session file with the first message; until then the chat is just the live reply.
		if info, err := os.Stat(a.transcript); err == nil && a.transcript != "" {
			key, exists = fmt.Sprint(a.pane, info.ModTime().UnixNano(), info.Size(), m.wanted), true
		}
	}
	if key == m.shown && !force {
		return
	}
	m.shown = key
	// Not nil: nil would keep the blocks shown before, i.e. the previously selected agent's chat.
	blocks, more := []transcript.Block{}, false
	if exists {
		blocks, more = m.transcript(a.transcript).Blocks(m.wanted)
	}
	m.chat.Update(blocks, m.liveBlocks(), m.writing(), more)
}

// subagent is where one of the highlighted agent's subagents stands.
type subagent struct {
	name     string
	running  bool
	step     string // its newest step (tool call or thinking) while it runs
	modified time.Time
}

// pollSubagents reads the highlighted agent's subagents from their session files.
func (m *model) pollSubagents() {
	m.subagents = nil
	a := m.agent()
	if a == nil || a.transcript == "" {
		return
	}
	for _, s := range transcript.Subagents(a.transcript) {
		sub := subagent{name: s.Name, modified: s.Modified, running: true}
		if blocks, _ := m.transcript(s.Path).Blocks(1); len(blocks) > 0 {
			last := blocks[len(blocks)-1]
			// omp's subagents end on their yield call, Claude Code's on their answer.
			sub.running = last.Name != "yield" && (last.Markdown == "" || last.Prompt)
			if sub.running && last.Icon != "" {
				sub.step = strings.Join(strings.Fields(last.Icon+" "+last.Name+" "+last.Summary), " ")
			}
		}
		// shortcut: a subagent killed before it finished shows as running until its file is 10 minutes old; read its
		// state from the agent socket when that matters.
		if time.Since(s.Modified) > 10*time.Minute {
			sub.running, sub.step = false, ""
		}
		m.subagents = append(m.subagents, sub)
	}
}

// liveBlocks is the in-progress reply (its thoughts as a step, then its text), then prompts the agent has queued
// but not received yet.
func (m *model) liveBlocks() []transcript.Block {
	var out []transcript.Block
	if m.live.Streaming && m.live.Thoughts != "" {
		out = append(out, transcript.ThinkingStep(m.live.Thoughts))
	}
	if m.live.Streaming && m.live.Text != "" {
		out = append(out, transcript.Block{Markdown: m.live.Text})
	}
	for _, prompt := range m.live.Queued {
		out = append(out, transcript.Block{Markdown: prompt + "\n\n(queued)", Prompt: true})
	}
	return out
}

// writing reports whether the agent is still on the chat's last step (writing its thoughts, running its tool),
// which then shows expanded. omp says so on its socket; for Claude Code, whatever it does while working.
func (m *model) writing() bool {
	a := m.agent()
	return a != nil && a.state == "working" && (a.socket == "" || m.live.Streaming || m.live.Tool != "")
}

// transcript is the session file at path, kept so each poll parses only what was appended.
func (m *model) transcript(path string) *transcript.Transcript {
	t, ok := m.transcripts[path]
	if !ok {
		t = transcript.New(path)
		m.transcripts[path] = t
	}
	return t
}

func (m *model) scrollChat(delta int) {
	m.chat.ScrollBy(delta)
	if delta < 0 && m.chat.AtTop() && m.chat.More {
		m.wanted += chatBlocks
		m.pollChat(false)
	}
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	return m, tea.Batch(m.update(msg), m.fetchChanges())
}

func (m *model) update(msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.layout()
	case tea.BackgroundColorMsg:
		// The inputs' default styles depend on it (e.g. the reply's cursor line).
		dark := msg.IsDark()
		m.reply.SetStyles(textarea.DefaultStyles(dark))
		m.filter.SetStyles(textinput.DefaultStyles(dark))
		m.note.SetStyles(textinput.DefaultStyles(dark))
	case tickMsg:
		m.frame++
		if m.frame%3 == 0 {
			m.pollChat(false)
		}
		if m.frame%fps == 0 {
			m.pollSubagents()
		}
		// Not while replying or in lazygit: a reload could move the selection to another agent, which the reply
		// would then go to.
		if m.frame%fps == 0 && !m.replying && m.lazygit == nil && !m.loading {
			m.loading = true
			mainSh, gen := m.mainSh, m.listGen
			return tea.Batch(tick(), func() tea.Msg { return agentsMsg{gen, loadAgents(mainSh)} })
		}
		return tick()
	case agentsMsg:
		m.loading = false
		// Not while replying or in lazygit, which may have started while the list was loading; nor a list older
		// than a reload.
		if !m.replying && m.lazygit == nil && msg.gen == m.listGen {
			m.all = msg.agents
			m.applyFilter()
			m.wantChanges()
		}
	case changesMsg:
		m.fetching = false
		if a := m.agent(); a != nil && a.path == msg.dir {
			m.git = msg.git
		}
	case liveMsg:
		if msg.gen != m.liveGen {
			return nil // from an agent no longer highlighted
		}
		if msg.live == nil {
			// The agent hung up (e.g. it was killed mid-reply): drop what it was streaming.
			m.live = agentsocket.Live{}
			m.pollChat(true)
			return nil
		}
		finished := m.live.Streaming && !msg.live.Streaming
		m.live = *msg.live
		if finished {
			m.pollChat(true) // the finished reply is in the session file now
		} else {
			m.chat.Update(nil, m.liveBlocks(), m.writing(), m.chat.More)
		}
	case termMsg:
		if m.lazygit != nil && m.lazygit.Exited() {
			m.lazygit.Close()
			m.lazygit = nil
			m.reload()
		}
	case tea.MouseMsg:
		return m.mouse(msg)
	case tea.PasteMsg:
		if m.lazygit != nil {
			m.lazygit.Paste(msg.Content)
			return nil
		}
		return m.edit(msg)
	case tea.KeyPressMsg:
		m.notice = ""
		switch {
		case m.lazygit != nil:
			m.lazygit.Key(msg)
			return nil
		case m.replying:
			return m.replyKey(msg)
		case m.filtering:
			return m.filterKey(msg)
		case m.noting:
			return m.noteKey(msg)
		}
		return m.key(msg)
	}
	return nil
}

func (m *model) mouse(msg tea.MouseMsg) tea.Cmd {
	mouse := msg.Mouse()
	if m.lazygit != nil {
		// lazygit sits right of the list, separator and a space, below the header and its rule.
		x, y := mouse.X-m.listWidth()-2, mouse.Y-2
		if x >= 0 && y >= 0 && x < m.rightWidth() && y < m.chatHeight() {
			m.lazygit.Mouse(msg, x, y)
		}
		return nil
	}
	if m.menu != nil {
		return nil // it covers the chat
	}
	switch msg.(type) {
	case tea.MouseWheelMsg:
		switch mouse.Button {
		case tea.MouseWheelUp:
			m.scrollChat(-3)
		case tea.MouseWheelDown:
			m.scrollChat(3)
		}
	case tea.MouseClickMsg:
		if mouse.Button != tea.MouseLeft || m.replying {
			return nil
		}
		if mouse.X < m.listWidth() && !m.cardOpen {
			if _, owners := m.listRows(); mouse.Y < m.listHeight() && m.listTop+mouse.Y < len(owners) && owners[m.listTop+mouse.Y] >= 0 {
				m.selected = owners[m.listTop+mouse.Y]
				m.agentChanged()
			}
		} else if mouse.X >= m.listWidth()+2 {
			m.chat.Toggle(mouse.Y - 2) // the chat sits below the header and its rule
		}
	}
	return nil
}

// menuRow is one row of a menu: a right-aligned left column, a short description, a gray note at the right edge,
// and a tooltip shown below the rows while the row is highlighted.
type menuRow struct{ left, right, note, tooltip string }

// menu is a box in place of the chat, browsed with j/k: the keybindings, or a session's prompts.
type menu struct {
	title    string
	rows     []menuRow
	sel, top int
	pick     func(i int) // enter on row i; nil: enter does nothing
}

// keybindings is what ? lists, with a tooltip for the keys that need more than their short description; the bar at
// the bottom shows only the keys a vim user would not guess.
var keybindings = []menuRow{
	{"↑/k ↓/j", "previous/next agent", "", ""},
	{"1-9", "agent by number", "", "Numbers follow the visible list: with a filter, they count the matching agents."},
	{"n", "next needing you", "", "Highlights the next agent waiting for your input or finished while you were away, wrapping around. Each section lists the one waiting longest first."},
	{"tab", "context card", "", "Shows the highlighted agent's context card in full in place of the list: your note, what the agent says it is doing and needs from you, its subagents and what each is on, and where its branch stands. j/k scroll it, tab or esc go back to the list."},
	{"click", "highlight/expand", "", "In the list, highlights the agent. In the chat, expands or folds a thought or tool call to show all of it."},
	{"enter", "switch to agent", "", ""},
	{"ctrl+r", "reply", "", "Opens a reply box below the chat: enter sends it, ctrl+j adds a newline. For omp agents it starts from your half-typed prompt, and esc keeps what you wrote as that draft."},
	{"p", "prompts", "", "Lists the tasks you gave the agent in this session, oldest first: when you sent each and how long the agent worked on it. Prompts sent while it worked count toward the task it was on. enter scrolls the chat to it."},
	{"e", "note", "", "Edits your own line about the agent, shown in its context card at the bottom left. It belongs to the pane, so it stays through /clear and new tasks; empty removes it."},
	{"/", "filter", "", "Fuzzy-filters the agents by name, pane or command. enter keeps the filter, esc clears it."},
	{"g", "lazygit", "", "Runs lazygit in the agent's folder in place of the chat. Keys and mouse go to it until you quit it."},
	{"pgup/pgdn", "scroll chat", "", "The mouse wheel scrolls too. Scrolling to the top loads older messages."},
	{"x x", "close agent", "", "Stops the agent like a normal exit (SIGTERM, so it saves its session) and closes its pane. The first x asks to confirm."},
	{"?", "keybindings", "", ""},
	{"q/esc", "close", "", ""},
}

const maxTooltip = 6 // rows; a longer tooltip (a long prompt) is cut, so the menu keeps room for its rows

// menuView renders m.menu: its rows scrolled to keep the highlighted one in view, and that row's tooltip below
// them. The box keeps its top in place whichever row is highlighted.
func (m *model) menuView() string {
	u := m.menu
	leftWidth, noteWidth, inner := 0, 0, 0
	for _, r := range u.rows {
		leftWidth, noteWidth = max(leftWidth, ansi.StringWidth(r.left)), max(noteWidth, ansi.StringWidth(r.note))
	}
	if noteWidth > 0 {
		noteWidth += 2 // its gap to the description
	}
	for _, r := range u.rows {
		inner = max(inner, leftWidth+2+ansi.StringWidth(r.right)+noteWidth)
	}
	inner = max(1, min(m.rightWidth()-4, max(inner, 50))) // inside the border and padding
	tip := func(text string) string {
		lines := strings.Split(lipgloss.NewStyle().Width(inner).Render(text), "\n")
		if len(lines) > maxTooltip {
			lines = append(lines[:maxTooltip-1], dim.Render("…"))
		}
		return strings.Join(lines, "\n")
	}
	tooltipHeight := 0
	for _, r := range u.rows {
		if r.tooltip != "" {
			tooltipHeight = max(tooltipHeight, lipgloss.Height(tip(r.tooltip)))
		}
	}
	// Border, title and separator take 4 rows; the tooltip as many as the longest one.
	visible := max(1, min(len(u.rows), m.chatHeight()-4-tooltipHeight))
	u.top = max(min(u.top, u.sel), u.sel-visible+1)
	lines := []string{bold.Render(u.title) + dim.Render(fmt.Sprintf("  %d/%d", u.sel+1, len(u.rows)))}
	for i := u.top; i < min(len(u.rows), u.top+visible); i++ {
		r, style := u.rows[i], lipgloss.NewStyle()
		if i == u.sel {
			style = style.Background(lipgloss.Color(theme.Current.Selected))
		}
		line := style.Foreground(lipgloss.Color(theme.Current.Working)).Render(strings.Repeat(" ", leftWidth-ansi.StringWidth(r.left))+r.left) +
			style.Render("  "+r.right)
		line = ansi.Truncate(line, max(0, inner-noteWidth), "…")
		line += style.Render(strings.Repeat(" ", max(0, inner-noteWidth-ansi.StringWidth(line))))
		lines = append(lines, line+style.Faint(true).Render(fmt.Sprintf("%*s", noteWidth, r.note)))
	}
	if t := u.rows[u.sel].tooltip; t != "" {
		lines = append(lines, border.Render(strings.Repeat("─", inner)), tip(t))
	}
	box := lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color(theme.Current.Border)).
		Padding(0, 1).Render(strings.Join(lines, "\n"))
	// Placed as if every row had the longest tooltip, so the box stays put when one shows or hides.
	top := max(0, (m.chatHeight()-(visible+4+tooltipHeight))/2)
	return lipgloss.Place(m.rightWidth(), m.chatHeight(), lipgloss.Center, lipgloss.Top, lipgloss.NewStyle().MarginTop(top).Render(box))
}

// queuedGap: a prompt this soon after the agent's last reply was queued while it worked, not typed after it ended.
const queuedGap = 2 * time.Second

// openPrompts lists the tasks you gave the highlighted agent in its session; enter scrolls the chat to one.
func (m *model) openPrompts() {
	a := m.agent()
	if a == nil || a.transcript == "" {
		m.notice = "no session file to list prompts from"
		return
	}
	// shortcut: parses the whole session file (not rendered); fine at tens of MB, page it if that gets slow.
	all, _ := m.transcript(a.transcript).Blocks(1 << 30)
	// A prompt starts a task unless it was sent while the agent worked: steering it mid-run (it follows a step), or
	// queued and delivered as the run ended.
	var tasks []int // indexes into all
	for i, b := range all {
		if !b.Prompt {
			continue
		}
		if len(tasks) > 0 {
			prev := all[i-1]
			if prev.Icon != "" || (!prev.Time.IsZero() && !b.Time.IsZero() && b.Time.Sub(prev.Time) < queuedGap) {
				continue
			}
		}
		tasks = append(tasks, i)
	}
	if len(tasks) == 0 {
		m.notice = "no prompts in this session yet"
		return
	}
	now, rows := time.Now(), make([]menuRow, len(tasks))
	for n, i := range tasks {
		start, took := all[i].Time, ""
		switch {
		case n+1 < len(tasks):
			took = span(all[tasks[n+1]].Time.Sub(start))
		case a.state == "working":
			took = "running"
		default:
			took = span(all[len(all)-1].Time.Sub(start))
		}
		when := "?"
		if !start.IsZero() {
			when = span(now.Sub(start)) + " ago"
		}
		text := strings.TrimSpace(all[i].Markdown)
		first, _, _ := strings.Cut(text, "\n")
		rows[n] = menuRow{when, first, took, text}
	}
	pane := a.pane
	m.menu = &menu{title: "Prompts", rows: rows, sel: len(rows) - 1, pick: func(n int) {
		// Load blocks back to the prompt (counted from the end when the menu opened; more if the session grew since),
		// then put it at the top of the chat.
		m.wanted = max(m.wanted, len(all)-tasks[n])
		for m.agent() != nil && m.agent().pane == pane {
			m.pollChat(true)
			if m.chat.ScrollTo(all[tasks[n]].Key) || !m.chat.More {
				return
			}
			m.wanted += chatBlocks
		}
	}}
}

func (m *model) key(msg tea.KeyPressMsg) tea.Cmd {
	if u := m.menu; u != nil {
		switch msg.String() {
		case "up", "k":
			u.sel = (u.sel - 1 + len(u.rows)) % max(1, len(u.rows))
		case "down", "j":
			u.sel = (u.sel + 1) % max(1, len(u.rows))
		case "enter":
			if u.pick != nil {
				m.menu = nil
				u.pick(u.sel)
			}
		case "?", "esc", "q":
			m.menu = nil
		}
		return nil
	}
	if m.cardOpen {
		switch msg.String() {
		case "tab", "esc":
			m.cardOpen = false
			return nil
		case "up", "k":
			m.cardTop = max(0, m.cardTop-1)
			return nil
		case "down", "j":
			m.cardTop++ // View keeps it within the card
			return nil
		}
	}
	switch msg.String() {
	case "?":
		m.menu = &menu{title: "Keybindings", rows: keybindings}
	case "tab":
		if m.agent() != nil {
			m.cardOpen, m.cardTop = true, 0
		}
	case "p":
		m.openPrompts()
	case "e":
		if a := m.agent(); a != nil {
			m.noting = true
			m.note.SetValue(a.note)
			m.note.CursorEnd()
			m.note.SetWidth(max(1, m.listWidth()-cardLabel-1))
			return m.note.Focus()
		}
	case "up", "k":
		if n := len(m.agents); n > 1 {
			m.selected = (m.selected - 1 + n) % n
			m.agentChanged()
		}
	case "down", "j":
		if n := len(m.agents); n > 1 {
			m.selected = (m.selected + 1) % n
			m.agentChanged()
		}
	case "1", "2", "3", "4", "5", "6", "7", "8", "9":
		if i := int(msg.String()[0] - '1'); i < len(m.agents) {
			m.selected = i
			m.agentChanged()
		}
	case "pgup":
		m.scrollChat(-max(1, m.chatHeight()/2))
	case "pgdown":
		m.scrollChat(max(1, m.chatHeight()/2))
	case "n":
		for step := 1; step <= len(m.agents); step++ {
			i := (m.selected + step) % len(m.agents)
			if a := m.agents[i]; a.state == "blocked" || (a.state == "done" && a.unread != "") {
				m.selected = i
				m.agentChanged()
				return nil
			}
		}
		m.notice = "no agent needs you"
	case "enter":
		if a := m.agent(); a != nil {
			m.main("switch_agent", a.pane)
			return tea.Quit
		}
	case "ctrl+r":
		if a := m.agent(); a != nil {
			draft := ""
			if a.sharesDraft() {
				// Unread, the draft would be replaced by whatever is typed here.
				var reply struct{ Draft string }
				if agentsocket.Request(a.socket, map[string]string{"op": "get_draft"}, &reply) != nil {
					m.notice = "could not read the agent's prompt: try again"
					return nil
				}
				draft = reply.Draft
			}
			m.replying = true
			m.reply.SetValue(draft)
			m.reply.CursorEnd()
			m.layout()
			return m.reply.Focus()
		}
	case "x":
		if a := m.agent(); a != nil {
			if m.closing != a.pane {
				m.closing = a.pane // the status line asks for confirmation
				return nil
			}
			m.closing = ""
			// Detached: stopping the agent takes up to 5 s and must finish even if the popup closes meanwhile.
			cmd := exec.Command(m.mainSh, "close_agent", a.pane)
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			if cmd.Start() == nil {
				go func() { _ = cmd.Wait() }()
			}
		}
	case "/":
		m.filtering = true
		return m.filter.Focus()
	case "g":
		if a := m.agent(); a != nil {
			cmd := exec.Command("lazygit")
			cmd.Dir = a.path
			send := m.send
			t, err := term.Start(cmd, m.rightWidth(), m.chatHeight(), func() { send(termMsg{}) })
			if err != nil {
				m.notice = "lazygit: " + err.Error()
				return nil
			}
			m.lazygit = t
		}
	case "esc":
		switch {
		case m.closing != "":
			m.closing = ""
		case m.filter.Value() != "":
			m.filter.SetValue("")
			m.applyFilter()
		default:
			return tea.Quit
		}
		return nil
	case "q", "ctrl+c":
		return tea.Quit
	}
	return nil
}

// filterKey edits the filter while it has focus: enter keeps it, esc clears it, up/down still move.
func (m *model) filterKey(msg tea.KeyPressMsg) tea.Cmd {
	switch msg.String() {
	case "esc":
		m.filter.SetValue("")
		fallthrough
	case "enter":
		m.filtering = false
		m.filter.Blur()
		m.applyFilter()
		return nil
	case "up", "down":
		return m.key(msg)
	}
	return m.edit(msg)
}

// noteKey edits the highlighted agent's note: enter saves it (empty removes it), esc leaves it as it was.
func (m *model) noteKey(msg tea.KeyPressMsg) tea.Cmd {
	switch msg.String() {
	case "enter":
		if a := m.agent(); a != nil {
			m.main("set_note", a.pane, m.note.Value())
			m.reload()
		}
		fallthrough
	case "esc":
		m.noting = false
		m.note.Blur()
		return nil
	}
	return m.edit(msg)
}

// edit passes a key or a paste to the input being edited: the reply, the filter or the note.
func (m *model) edit(msg tea.Msg) tea.Cmd {
	var cmd tea.Cmd
	switch {
	case m.replying:
		m.reply, cmd = m.reply.Update(msg)
	case m.filtering:
		m.filter, cmd = m.filter.Update(msg)
		m.applyFilter()
	case m.noting:
		m.note, cmd = m.note.Update(msg)
	}
	return cmd
}

func (m *model) setDraft(a *agent, text string) bool {
	var reply struct{ OK bool }
	return agentsocket.Request(a.socket, map[string]string{"op": "set_draft", "text": text}, &reply) == nil && reply.OK
}

func (m *model) replyKey(msg tea.KeyPressMsg) tea.Cmd {
	a := m.agent()
	switch msg.String() {
	case "enter":
		if a != nil {
			if a.sharesDraft() {
				if !m.setDraft(a, m.reply.Value()) {
					m.notice = "could not reach the agent's prompt: nothing was sent"
					return nil // keep the reply, so it is not lost
				}
				m.main("reply_agent", a.pane, "") // Enter submits the draft we just wrote
			} else if exec.Command(m.mainSh, "reply_agent", a.pane, m.reply.Value()).Run() != nil {
				m.notice = "could not type the reply into the agent's pane"
				return nil // keep the reply, so it is not lost
			}
		}
		m.closeReply()
		m.reload()
		return nil
	case "ctrl+j":
		m.reply.InsertString("\n")
		return nil
	case "esc":
		if a != nil && a.sharesDraft() && !m.setDraft(a, m.reply.Value()) {
			m.notice = "could not reach the agent's prompt: your edits were not kept"
		}
		m.closeReply()
		return nil
	}
	return m.edit(msg)
}

func (m *model) closeReply() {
	m.replying = false
	m.reply.Reset()
	m.reply.Blur()
	m.layout()
}

const cardLabel = 8 // the context card's label column

// card is the highlighted agent's context card, at the bottom of the agent list, to recall what the agent is about
// without reading its chat: your note, its own status (what it is doing, what it needs from you; it reports them at
// the end of each turn), and where its branch stands. tab shows it in full (cardDetails). Empty with nothing to show.
func (m *model) card() []string {
	a := m.agent()
	if a == nil {
		return nil
	}
	width := m.listWidth()
	label := func(name string) string { return muted.Render(fmt.Sprintf(" %-*s", cardLabel-1, name)) }
	var lines []string
	add := func(name, text, right string) {
		line := ansi.Truncate(label(name)+text, max(0, width-ansi.StringWidth(right)), "…")
		lines = append(lines, line+strings.Repeat(" ", max(0, width-ansi.StringWidth(line)-ansi.StringWidth(right)))+right)
	}
	// addWrapped wraps text over as many lines as it takes, beside its label; right ends the first line.
	addWrapped := func(name string, style lipgloss.Style, text, right string) {
		wrapped := lipgloss.NewStyle().Width(max(1, width-cardLabel-ansi.StringWidth(right))).Render(text)
		for i, line := range strings.Split(wrapped, "\n") {
			if i > 0 {
				name, right = "", ""
			}
			add(name, style.Render(strings.TrimRight(line, " ")), right)
		}
	}
	switch {
	case m.noting:
		lines = append(lines, label("note")+m.note.View())
	case a.note != "":
		addWrapped("note", noteStyle, a.note, "")
	}
	if a.doing != "" {
		addWrapped("doing", bold, a.doing, statusAge(a))
	}
	if a.needs != "" {
		addWrapped("needs", needsStyle, a.needs, "")
	}
	if len(m.subagents) > 0 {
		running := 0
		for _, s := range m.subagents {
			if s.running {
				running++
			}
		}
		working := stateStyles["working"]
		summary := dim.Render(fmt.Sprintf("%d done", len(m.subagents)-running))
		if running > 0 {
			summary = lipgloss.NewStyle().Foreground(working.color).Render(fmt.Sprintf("%s %d running", working.icon, running)) + dim.Render(" · ") + summary
		}
		add("agents", summary, "")
	}
	if m.git != "" {
		add("git", m.git, "")
	}
	if len(lines) == 0 {
		return nil
	}
	hint := "─ " + dim.Render("tab: more") + " "
	rule := border.Render("─ ") + dim.Render("tab: more") + border.Render(" "+strings.Repeat("─", max(0, width-ansi.StringWidth(hint))))
	lines = append([]string{rule}, lines...)
	return lines[:min(len(lines), max(0, m.bodyHeight()-3))] // the list keeps a few rows in a short popup
}

// statusAge is how long ago the agent reported its status, dimmed, for the end of its card line.
func statusAge(a *agent) string {
	if a.statusAt == 0 {
		return ""
	}
	return dim.Render(" " + ago(a.statusAt, time.Now()))
}

// cardDetails is the context card in full, shown in place of the agent list (tab): your note and the agent's status
// wrapped to the sidebar, and where its branch stands.
func (m *model) cardDetails() []string {
	a := m.agent()
	if a == nil {
		return nil
	}
	var lines []string
	section := func(title string, style lipgloss.Style, text string) {
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		lines = append(lines, bold.Render(" "+title))
		for _, line := range strings.Split(lipgloss.NewStyle().Width(max(1, m.listWidth()-1)).Render(text), "\n") {
			lines = append(lines, " "+style.Render(line))
		}
	}
	switch {
	case m.noting:
		lines = append(lines, bold.Render(" Note"), " "+m.note.View())
	case a.note != "":
		section("Note", noteStyle, a.note)
	}
	if a.doing != "" {
		section("Doing"+statusAge(a), bold, a.doing)
	}
	if a.needs != "" {
		section("Needs from you", needsStyle, a.needs)
	}
	if a.doing == "" && a.needs == "" {
		section("Status", dim, "none yet: the agent reports it at the end of its turn (omp's tmux_status tool; "+
			"Claude Code gets the instruction at session start)")
	}
	if len(m.subagents) > 0 {
		lines = append(lines, "", bold.Render(" Subagents"))
		width := m.listWidth()
		for _, s := range m.subagents {
			style := stateStyles["done"]
			if s.running {
				style = stateStyles["working"]
			}
			line := " " + lipgloss.NewStyle().Foreground(style.color).Render(style.icon) + " " + s.name
			if s.step != "" {
				line += dim.Render(" · " + s.step)
			}
			age := " " + span(time.Since(s.modified))
			line = ansi.Truncate(line, max(0, width-len(age)), "…")
			lines = append(lines, line+strings.Repeat(" ", max(0, width-ansi.StringWidth(line)-len(age)))+dim.Render(age))
		}
	}
	if m.git != "" {
		lines = append(lines, "", bold.Render(" Git"), " "+m.git)
	}
	return lines
}

// listHeight is the rows the agent list gets above the context card.
func (m *model) listHeight() int { return max(1, m.bodyHeight()-len(m.card())) }

// bodyHeight is the rows above the help bar and its rule.
func (m *model) bodyHeight() int { return max(1, m.height-2) }

func (m *model) listWidth() int  { return m.width * 35 / 100 }
func (m *model) rightWidth() int { return max(3, m.width-m.listWidth()-2) } // separator and a space
func (m *model) chatWidth() int  { return m.rightWidth() - 2 }              // a space and the scrollbar

func (m *model) chatHeight() int {
	h := m.height - 6 // header and its rule, a blank line, the status line, the help bar and its rule
	if m.replying {
		h -= m.reply.Height() + 1
	}
	return max(1, h)
}

func (m *model) layout() {
	m.reply.SetWidth(m.rightWidth())
	m.chat.SetSize(m.chatWidth(), m.chatHeight())
	if m.lazygit != nil {
		m.lazygit.Resize(m.rightWidth(), m.chatHeight())
	}
}

// name is the session name the harness gave the agent, else its pane; main.sh's agent_name follows the same rule.
func name(a agent) string {
	if a.title != "" {
		return a.title
	}
	return a.target
}

func details(a agent) string { return a.target + " · " + a.command }

// ago is how long ago since (epoch seconds) was, in its largest unit: 45s, 12m, 3h, 2d.
func ago(since int64, now time.Time) string { return span(now.Sub(time.Unix(since, 0))) }

// span is a duration in its largest unit: 45s, 12m, 3h, 2d.
func span(d time.Duration) string {
	d = max(0, d)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", d/time.Second)
	case d < time.Hour:
		return fmt.Sprintf("%dm", d/time.Minute)
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", d/time.Hour)
	}
	return fmt.Sprintf("%dd", d/(24*time.Hour))
}

// listRows renders the agent list: a header per non-empty section, two lines per agent, the selected one
// highlighted. owners maps each row to its agent, -1 for headers.
func (m *model) listRows() (rows []string, owners []int) {
	width, group := m.listWidth(), ""
	if m.filtering || m.filter.Value() != "" {
		rows, owners = append(rows, ansi.Truncate(" "+m.filter.View(), width, "…")), append(owners, -1)
	}
	now := time.Now()
	for i, a := range m.agents {
		if g := groups[a.state]; g != group {
			if group != "" { // a blank row between sections
				rows, owners = append(rows, ""), append(owners, -1)
			}
			group = g
			rows, owners = append(rows, bold.Render(ansi.Truncate(" "+g, width, "…"))), append(owners, -1)
		}
		base := lipgloss.NewStyle()
		if i == m.selected {
			base = base.Background(lipgloss.Color(theme.Current.Selected))
		}
		style, ok := stateStyles[a.state]
		if !ok {
			style.icon = " "
		}
		icon, note := style.icon, ""
		switch {
		case a.state == "working":
			icon = string(spinner[m.frame%len(spinner)])
		case a.state == "blocked":
			note = " needs input"
		case a.unread != "":
			icon, note = "●", " finished"
		}
		color := base.Foreground(style.color)
		// How long the agent has been running, or (colored by how long) waiting for you or idle, at the right edge.
		since := ""
		switch {
		case a.since == 0:
		case a.state == "working":
			since = base.Faint(true).Render(ago(a.since, now) + " ")
		default:
			since = base.Foreground(idleColor(now.Sub(time.Unix(a.since, 0)))).Render(ago(a.since, now) + " ")
		}
		number := " " // keys 1-9 highlight the first nine
		if i < 9 {
			number = fmt.Sprint(i + 1)
		}
		first := base.Faint(true).Render(number) + base.Render(" ") + color.Render(icon) + base.Render(" ") + base.Bold(true).Render(name(a)) + color.Render(note)
		first = ansi.Truncate(first, max(0, width-ansi.StringWidth(since)), base.Render("…"))
		first += base.Render(strings.Repeat(" ", max(0, width-ansi.StringWidth(first)-ansi.StringWidth(since)))) + since
		// The project name in its color picks out the agents working on the same one.
		second := base.Render("    ") + base.Foreground(a.color).Render(filepath.Base(a.project)) + base.Faint(true).Render(" · "+details(a))
		lines := []string{first, second}
		for _, line := range lines {
			line = ansi.Truncate(line, width, base.Render("…"))
			rows = append(rows, line+base.Render(strings.Repeat(" ", max(0, width-ansi.StringWidth(line)))))
			owners = append(owners, i)
		}
	}
	return rows, owners
}

func (m *model) scrollbar() string {
	height, lines := m.chatHeight(), len(m.chat.Lines())
	bar := make([]string, height)
	thumb, top := height, 0
	if lines > height {
		thumb = max(1, height*height/lines)
		top = (height - thumb) * m.chat.Offset() / max(1, lines-height)
	}
	for i := range bar {
		if lines > height && i >= top && i < top+thumb {
			bar[i] = border.Render("┃")
		} else {
			bar[i] = border.Faint(true).Render("│")
		}
	}
	return strings.Join(bar, "\n")
}

func (m *model) header() string {
	a := m.agent()
	if a == nil {
		return ""
	}
	width := m.rightWidth() - 1
	head := ansi.Truncate(bold.Render(name(*a))+"  "+dim.Render(details(*a)), width, "…")
	return head + strings.Repeat(" ", max(0, width-ansi.StringWidth(head)))
}

func (m *model) status() string {
	a := m.agent()
	switch {
	case m.notice != "":
		return warning.Render(m.notice)
	case a == nil:
		return ""
	case m.closing == a.pane:
		return warning.Render("press x again to stop this agent and close its pane, esc to cancel")
	case a.transcript == "":
		return dim.Render("no session reported: restart the agent after installing the hooks")
	case a.state == "blocked":
		return warning.Render("● waiting for you")
	case a.state != "working":
		return ""
	}
	doing := "working…"
	switch {
	case m.live.Tool != "":
		doing = "running " + m.live.Tool + "…"
	case m.live.Thinking:
		doing = "thinking…"
	case m.live.Streaming:
		doing = "writing…"
	}
	return busy.Render(string(spinner[m.frame%len(spinner)]) + " " + doing)
}

func (m *model) View() tea.View {
	v := tea.NewView(m.render())
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion
	return v
}

func (m *model) render() string {
	if m.width == 0 {
		return ""
	}
	body, card := m.bodyHeight(), m.card()
	listHeight := max(1, body-len(card))
	rows, owners := m.listRows()
	// Keep the selected agent (and its section header) in view when the list is taller than the popup.
	for i, owner := range owners {
		if owner != m.selected {
			continue
		}
		first := i
		if i > 0 && owners[i-1] < 0 {
			first = i - 1
		}
		m.listTop = min(m.listTop, first)
		m.listTop = max(m.listTop, i+2-listHeight)
		break
	}
	m.listTop = max(0, min(m.listTop, len(rows)-listHeight))
	rows = rows[min(m.listTop, len(rows)):]
	list := lipgloss.NewStyle().Width(m.listWidth()).Height(listHeight).MaxHeight(listHeight).Render(strings.Join(rows, "\n"))
	if len(card) > 0 {
		list += "\n" + strings.Join(card, "\n")
	}
	if m.cardOpen {
		details := m.cardDetails()
		m.cardTop = max(0, min(m.cardTop, len(details)-body))
		list = lipgloss.NewStyle().Width(m.listWidth()).Height(body).MaxHeight(body).Render(strings.Join(details[m.cardTop:], "\n"))
	}
	chatView := lipgloss.JoinHorizontal(lipgloss.Top,
		lipgloss.NewStyle().Width(m.chatWidth()).Render(m.chat.View()), " ", m.scrollbar())
	switch {
	case m.lazygit != nil:
		chatView = lipgloss.NewStyle().Width(m.rightWidth()).MaxWidth(m.rightWidth()).
			Height(m.chatHeight()).MaxHeight(m.chatHeight()).Render(m.lazygit.View())
	case m.menu != nil:
		chatView = m.menuView()
	}
	right := []string{m.header(), border.Render(strings.Repeat("─", m.rightWidth())), chatView, "", m.status()}
	if m.replying {
		right = append(right, border.Render(strings.Repeat("─", m.rightWidth())), m.reply.View())
	}
	sep := border.Render(strings.Repeat("│\n", body-1) + "│")
	main := lipgloss.JoinHorizontal(lipgloss.Top, list, sep, " ", strings.Join(right, "\n"))
	help := "⏎ switch · n next needing you · ^r reply · g lazygit · tab context · x close agent · ? keybindings"
	switch {
	case m.lazygit != nil:
		help = "keys go to lazygit · quit it (q) to return to the chat"
	case m.replying:
		help = "⏎ send · ^j newline · esc keep as draft"
	case m.filtering:
		help = "type to fuzzy filter by name, pane or command · ⏎ keep · esc clear"
	case m.noting:
		help = "⏎ save the note · esc cancel · empty removes it"
	case m.cardOpen:
		help = "j/k scroll · tab back to the list · e note · ⏎ switch"
	case m.menu != nil && m.menu.pick != nil:
		help = "j/k move · ⏎ show in the chat · esc close"
	case m.menu != nil:
		help = "j/k move · esc close"
	}
	return main + "\n" + border.Render(strings.Repeat("─", m.width)) + "\n" + dim.Render(ansi.Truncate(help, m.width, "…"))
}

func newDashboard(mainSh string) *model {
	reply := textarea.New()
	reply.ShowLineNumbers = false
	reply.Prompt = ""
	reply.SetHeight(4)
	reply.Placeholder = "reply (empty = just Enter)"
	// Ctrl+arrows jump by word too, like in shells and editors (the defaults only bind Alt).
	reply.KeyMap.WordBackward.SetKeys("alt+left", "alt+b", "ctrl+left")
	reply.KeyMap.WordForward.SetKeys("alt+right", "alt+f", "ctrl+right")
	filter := textinput.New()
	filter.Prompt = "/ "
	note := textinput.New()
	note.Prompt = ""
	note.Placeholder = "what you want to remember about this agent"
	return &model{mainSh: mainSh, transcripts: map[string]*transcript.Transcript{}, wanted: chatBlocks, reply: reply, filter: filter, note: note}
}

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "Usage: tmux-agents <path to main.sh>")
		os.Exit(1)
	}
	if theme.Current.Name == theme.Terminal.Name {
		if bg, ok := promptBackground(queryColors()); ok {
			theme.Current.Prompt = bg
		}
	}
	m := newDashboard(os.Args[1])
	m.focus = os.Getenv("TMUX_AGENTS_FOCUS")
	p := tea.NewProgram(m)
	m.send = p.Send
	if _, err := p.Run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
