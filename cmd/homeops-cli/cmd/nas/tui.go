package nas

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"time"

	"charm.land/bubbles/v2/progress"
	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textinput"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/spf13/cobra"

	"homeops-cli/internal/common"
	"homeops-cli/internal/ui"
)

// Shared Lipgloss palette matching homeops-cli's Charm theme (purple/magenta/green/amber/red).
var (
	styleTitle    = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("212"))
	styleSubtle   = lipgloss.NewStyle().Faint(true)
	styleOK       = lipgloss.NewStyle().Foreground(lipgloss.Color("42"))
	styleWarn     = lipgloss.NewStyle().Foreground(lipgloss.Color("214"))
	styleErr      = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("196"))
	styleInfo     = lipgloss.NewStyle().Foreground(lipgloss.Color("75"))
	styleSelected = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("229")).Background(lipgloss.Color("57"))
	styleHeader   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("99"))
	stylePanel    = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(lipgloss.Color("63")).
			Padding(0, 1)
	styleErrorBox = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(lipgloss.Color("196")).
			Padding(0, 2)
)

// isInteractiveFn reports whether interactive TUI / prompts should run. Swappable in tests.
var isInteractiveFn = ui.IsInteractive

// ---------------------------------------------------------------------------
// 1. Live Bubbletea stream runner (spinner + progress bar + colorized events)

var (
	reReconcileAppLine = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}[+-]\d{4}\s+([a-z0-9][a-z0-9_-]*):\s+(.+)$`)
	reRunSummaryLine   = regexp.MustCompile(`run:\s+(OK|FAILED)\s+\((\d+)/(\d+)\s+converged`)
)

type streamLineMsg string
type streamDoneMsg struct{ err error }
type streamTickMsg time.Time

type streamModel struct {
	title      string
	totalApps  int
	spin       spinner.Model
	prog       progress.Model
	start      time.Time
	doneApps   map[string]bool
	current    string
	highlights []string
	recent     []string
	summary    string
	finished   bool
	err        error
}

func newStreamModel(title string, totalApps int) streamModel {
	s := spinner.New()
	s.Spinner = spinner.Dot
	s.Style = lipgloss.NewStyle().Foreground(lipgloss.Color("212"))
	p := progress.New(progress.WithDefaultBlend(), progress.WithWidth(42))
	return streamModel{
		title:     title,
		totalApps: totalApps,
		spin:      s,
		prog:      p,
		start:     time.Now(),
		doneApps:  make(map[string]bool),
	}
}

func (m streamModel) Init() tea.Cmd {
	return tea.Batch(m.spin.Tick, streamTick())
}

func streamTick() tea.Cmd {
	return tea.Tick(time.Second, func(t time.Time) tea.Msg { return streamTickMsg(t) })
}

func isNotableLine(line string) bool {
	for _, tok := range []string{
		"differs", "would deploy", "would update", "would start",
		"compose updated", "compose created", "redeployed", "reloaded in-place",
		"DRIFT", "SUSPENDED", "circuit breaker", "PREFLIGHT FAILED",
		"FAILED", "rolling back", "ROLLBACK", "docker-gc:", "validate (",
		"host: updated", "ci-gate:", "github-status:", "backup:", "run: ",
	} {
		if strings.Contains(line, tok) {
			return true
		}
	}
	return false
}

func isAppCompletionDetail(detail string) bool {
	for _, tok := range []string{
		"in sync", "converged", "would deploy", "SUSPENDED",
		"circuit breaker OPEN", "not deployed", "deploy FAILED", "start/health FAILED",
		"skipped (",
	} {
		if strings.Contains(detail, tok) {
			return true
		}
	}
	return false
}

func colorizeLogLine(line string) string {
	switch {
	case strings.Contains(line, "FAILED") || strings.Contains(line, "ROLLBACK") || strings.Contains(line, "rolling back") || strings.Contains(line, "ERROR"):
		return styleErr.Render(line)
	case strings.Contains(line, "DRIFT") || strings.Contains(line, "SUSPENDED") || strings.Contains(line, "circuit breaker") || strings.Contains(line, "held"):
		return styleWarn.Render(line)
	case strings.Contains(line, "converged") || strings.Contains(line, "reloaded in-place") || strings.Contains(line, "validate (") || strings.Contains(line, "docker-gc:") || strings.Contains(line, "run: OK"):
		return styleOK.Render(line)
	case strings.Contains(line, "differs") || strings.Contains(line, "would deploy") || strings.Contains(line, "would update") || strings.Contains(line, "compose updated") || strings.Contains(line, "redeployed"):
		return styleInfo.Render(line)
	default:
		return styleSubtle.Render(line)
	}
}

func (m streamModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case streamLineMsg:
		line := strings.TrimSpace(string(msg))
		if line == "" {
			return m, nil
		}
		m.recent = append(m.recent, line)
		if len(m.recent) > 8 {
			m.recent = m.recent[len(m.recent)-8:]
		}
		if sub := reReconcileAppLine.FindStringSubmatch(line); len(sub) == 3 {
			app, detail := sub[1], sub[2]
			switch app {
			case "ci-gate", "git", "backup", "docker-gc", "github-status", "run", "host":
			default:
				m.current = fmt.Sprintf("%s: %s", app, truncate(detail, 56))
				if isAppCompletionDetail(detail) {
					m.doneApps[app] = true
				}
			}
		} else {
			m.current = truncate(line, 64)
		}
		if reRunSummaryLine.MatchString(line) {
			m.summary = line
		}
		if isNotableLine(line) {
			m.highlights = append(m.highlights, line)
		}
		var cmd tea.Cmd
		if m.totalApps > 0 {
			pct := float64(len(m.doneApps)) / float64(m.totalApps)
			if pct > 1.0 {
				pct = 1.0
			}
			cmd = m.prog.SetPercent(pct)
		}
		return m, cmd

	case streamDoneMsg:
		m.finished = true
		m.err = msg.err
		return m, tea.Quit

	case streamTickMsg:
		return m, streamTick()

	case progress.FrameMsg:
		pm, cmd := m.prog.Update(msg)
		m.prog = pm
		return m, cmd

	case tea.KeyPressMsg:
		if msg.String() == "ctrl+c" {
			return m, tea.Quit
		}
		return m, nil

	default:
		var cmd tea.Cmd
		m.spin, cmd = m.spin.Update(msg)
		return m, cmd
	}
}

func (m streamModel) View() tea.View {
	if m.finished {
		return tea.NewView("")
	}
	elapsed := time.Since(m.start).Round(time.Second)
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s %s\n", m.spin.View(), styleTitle.Render(m.title), styleSubtle.Render(fmt.Sprintf("(%s)", elapsed)))
	if m.totalApps > 0 {
		pct := float64(len(m.doneApps)) / float64(m.totalApps)
		if pct > 1.0 {
			pct = 1.0
		}
		fmt.Fprintf(&b, "  %s %s\n", m.prog.ViewAs(pct), styleSubtle.Render(fmt.Sprintf("%d/%d apps", len(m.doneApps), m.totalApps)))
	}
	if m.current != "" {
		fmt.Fprintf(&b, "  %s\n", styleInfo.Render("▸ "+m.current))
	}
	if len(m.recent) > 0 {
		b.WriteString("\n")
		for _, ln := range m.recent {
			fmt.Fprintf(&b, "  %s\n", colorizeLogLine(truncate(ln, 96)))
		}
	}
	return tea.NewView(b.String())
}

// runStreamCommand runs an SSH command that streams line-oriented reconciler output.
// On an interactive terminal it renders a live Bubbletea spinner + progress bar and
// prints a colorized event recap + summary panel; off-terminal it streams raw bytes.
func runStreamCommand(ctx context.Context, title string, expectedApps int, spec sshRunSpec, out, errOut io.Writer) error {
	if !isInteractiveFn() {
		spec.Stdout = out
		spec.Stderr = errOut
		_, err := runSSHFn(ctx, spec)
		return err
	}

	pr, pw := io.Pipe()
	spec.Stdout = pw
	spec.Stderr = pw

	model := newStreamModel(title, expectedApps)
	prog := tea.NewProgram(model)

	errCh := make(chan error, 1)
	go func() {
		_, runErr := runSSHFn(ctx, spec)
		_ = pw.Close()
		errCh <- runErr
	}()

	go func() {
		scanner := bufio.NewScanner(pr)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for scanner.Scan() {
			prog.Send(streamLineMsg(scanner.Text()))
		}
		_ = pr.Close()
		prog.Send(streamDoneMsg{err: <-errCh})
	}()

	finalModel, uiErr := prog.Run()
	if uiErr != nil {
		// Ensure work finishes even if Bubbletea failed to initialize.
		return fmt.Errorf("TUI error: %w", uiErr)
	}

	fm, ok := finalModel.(streamModel)
	if !ok {
		return nil
	}

	// Print colorized notable events so the operator keeps the diff/action recap in scrollback.
	for _, ln := range fm.highlights {
		_, _ = fmt.Fprintln(out, colorizeLogLine(ln))
	}
	if fm.err != nil {
		box := styleErrorBox.Render(
			styleErr.Render(title+" — FAILED") + "\n" + styleSubtle.Render(fm.err.Error()),
		)
		_, _ = fmt.Fprintln(out, box)
		return fm.err
	}
	detail := fm.summary
	if detail == "" {
		detail = fmt.Sprintf("Completed in %s", time.Since(fm.start).Round(time.Second))
	}
	if box := ui.SuccessBox(title+" — OK", detail); box != "" {
		_, _ = fmt.Fprintln(out, box)
	} else {
		_, _ = fmt.Fprintln(out, detail)
	}
	return nil
}

// ---------------------------------------------------------------------------
// 2. Full interactive Bubbletea v2 TUI Dashboard (`homeops-cli nas dashboard`)

type dashMode int

const (
	modeList dashMode = iota
	modeFilter
	modeOutput
	modeConfirm
)

type dashStatusMsg struct {
	st  *nasStatus
	err error
}

type dashActionMsg struct {
	title  string
	output string
	err    error
	reload bool
}

type dashAppRow struct {
	Name    string
	State   string
	Version string
	Status  string
	Alert   int // 0=ok, 1=warn(suspended/unmanaged), 2=error(circuit/crashed/rollback_failed)
}

type dashboardModel struct {
	target targetOpts
	ctx    context.Context

	mode       dashMode
	width      int
	height     int
	spin       spinner.Model
	filter     textinput.Model
	vp         viewport.Model
	loading    bool
	busyTitle  string
	statusLine string

	st          *nasStatus
	rows        []dashAppRow
	filtered    []dashAppRow
	cursor      int
	offset      int
	outputTitle string

	confirmPrompt string
	confirmAction func(*dashboardModel) tea.Cmd
}

func newDashboardModel(ctx context.Context, target targetOpts) dashboardModel {
	s := spinner.New()
	s.Spinner = spinner.Dot
	s.Style = lipgloss.NewStyle().Foreground(lipgloss.Color("212"))

	ti := textinput.New()
	ti.Placeholder = "filter apps..."
	ti.SetWidth(32)

	vp := viewport.New(viewport.WithWidth(90), viewport.WithHeight(18))

	return dashboardModel{
		target:    target,
		ctx:       ctx,
		mode:      modeList,
		width:     100,
		height:    30,
		spin:      s,
		filter:    ti,
		vp:        vp,
		loading:   true,
		busyTitle: fmt.Sprintf("Fetching status from %s...", target.Host),
	}
}

func (m dashboardModel) Init() tea.Cmd {
	return tea.Batch(m.spin.Tick, m.cmdFetchStatus())
}

func (m dashboardModel) cmdFetchStatus() tea.Cmd {
	return func() tea.Msg {
		st, err := fetchNASStatus(m.ctx, m.target)
		return dashStatusMsg{st: st, err: err}
	}
}

func (m dashboardModel) cmdRunRemote(title, remoteCmd string, reload bool) tea.Cmd {
	return func() tea.Msg {
		var buf strings.Builder
		_, err := runSSHFn(m.ctx, sshRunSpec{
			Target:  m.target,
			Command: remoteCmd,
			Stdout:  &buf,
			Stderr:  &buf,
			Timeout: 10 * time.Minute,
		})
		return dashActionMsg{title: title, output: buf.String(), err: err, reload: reload}
	}
}

func buildDashRows(st *nasStatus) []dashAppRow {
	if st == nil {
		return nil
	}
	appliedSet := make(map[string]bool, len(st.AppliedApps))
	nameSet := make(map[string]bool, len(st.AppliedApps)+len(st.LiveApps))
	for _, a := range st.AppliedApps {
		appliedSet[a] = true
		nameSet[a] = true
	}
	for a := range st.LiveApps {
		if !strings.HasPrefix(a, "_") {
			nameSet[a] = true
		}
	}
	names := make([]string, 0, len(nameSet))
	for n := range nameSet {
		names = append(names, n)
	}
	sort.Strings(names)

	rows := make([]dashAppRow, 0, len(names))
	for _, n := range names {
		live, ok := st.LiveApps[n]
		state, ver := "ABSENT", "-"
		alert := 0
		if ok {
			state = live.State
			if live.Version != "" {
				ver = live.Version
			}
			if state != "RUNNING" {
				alert = 2
			}
		} else {
			alert = 2
		}
		var flags []string
		if !appliedSet[n] && ok {
			flags = append(flags, "UNMANAGED")
			if alert < 1 {
				alert = 1
			}
		}
		if s, ok := st.Suspended[n]; ok {
			if s.Until != nil {
				flags = append(flags, fmt.Sprintf("SUSPENDED until %s", time.Unix(*s.Until, 0).UTC().Format("15:04Z")))
			} else {
				flags = append(flags, "SUSPENDED (indefinite)")
			}
			if alert < 1 {
				alert = 1
			}
		}
		if f, ok := st.FailedDeploys[n]; ok {
			flags = append(flags, fmt.Sprintf("CIRCUIT OPEN (%dx: %s)", f.Count, truncate(f.Error, 40)))
			alert = 2
		}
		if st.RollbackFailed[n] > 0 {
			flags = append(flags, "ROLLBACK FAILED")
			alert = 2
		}
		status := "ok"
		if len(flags) > 0 {
			status = strings.Join(flags, "; ")
		}
		rows = append(rows, dashAppRow{Name: n, State: state, Version: ver, Status: status, Alert: alert})
	}
	return rows
}

func (m *dashboardModel) applyFilter() {
	q := strings.ToLower(strings.TrimSpace(m.filter.Value()))
	if q == "" {
		m.filtered = m.rows
	} else {
		out := make([]dashAppRow, 0, len(m.rows))
		for _, r := range m.rows {
			if strings.Contains(strings.ToLower(r.Name), q) ||
				strings.Contains(strings.ToLower(r.State), q) ||
				strings.Contains(strings.ToLower(r.Status), q) {
				out = append(out, r)
			}
		}
		m.filtered = out
	}
	if m.cursor >= len(m.filtered) {
		m.cursor = max(0, len(m.filtered)-1)
	}
	m.clampOffset()
}

func (m dashboardModel) listHeight() int {
	h := m.height - 11
	if h < 5 {
		return 5
	}
	return h
}

func (m *dashboardModel) clampOffset() {
	lh := m.listHeight()
	if m.cursor < m.offset {
		m.offset = m.cursor
	}
	if m.cursor >= m.offset+lh {
		m.offset = m.cursor - lh + 1
	}
	if m.offset < 0 {
		m.offset = 0
	}
}

func (m dashboardModel) selectedRow() (dashAppRow, bool) {
	if len(m.filtered) == 0 || m.cursor < 0 || m.cursor >= len(m.filtered) {
		return dashAppRow{}, false
	}
	return m.filtered[m.cursor], true
}

func (m dashboardModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		vpW := max(40, m.width-6)
		vpH := max(8, m.height-9)
		m.vp.SetWidth(vpW)
		m.vp.SetHeight(vpH)
		m.clampOffset()
		return m, nil

	case dashStatusMsg:
		m.loading = false
		m.busyTitle = ""
		if msg.err != nil {
			m.statusLine = styleErr.Render("Refresh failed: " + msg.err.Error())
			return m, nil
		}
		m.st = msg.st
		m.rows = buildDashRows(msg.st)
		m.applyFilter()
		m.statusLine = styleOK.Render(fmt.Sprintf("Loaded %d apps at %s", len(m.rows), time.Now().Format("15:04:05")))
		return m, nil

	case dashActionMsg:
		m.loading = false
		m.busyTitle = ""
		m.outputTitle = msg.title
		content := strings.TrimSpace(msg.output)
		if msg.err != nil {
			if content != "" {
				content += "\n\n"
			}
			content += "ERROR: " + msg.err.Error()
		}
		if content == "" {
			content = "(no output)"
		}
		var colored []string
		for _, ln := range strings.Split(content, "\n") {
			colored = append(colored, colorizeLogLine(ln))
		}
		m.vp.SetContent(strings.Join(colored, "\n"))
		m.vp.GotoTop()
		m.mode = modeOutput
		if msg.reload {
			return m, m.cmdFetchStatus()
		}
		return m, nil

	case tea.KeyPressMsg:
		key := msg.String()
		if key == "ctrl+c" {
			return m, tea.Quit
		}

		// Filter input mode
		if m.mode == modeFilter {
			switch key {
			case "esc":
				m.filter.SetValue("")
				m.filter.Blur()
				m.applyFilter()
				m.mode = modeList
				return m, nil
			case "enter":
				m.filter.Blur()
				m.mode = modeList
				return m, nil
			}
			var cmd tea.Cmd
			m.filter, cmd = m.filter.Update(msg)
			m.applyFilter()
			return m, cmd
		}

		// Output viewport drawer mode
		if m.mode == modeOutput {
			switch key {
			case "esc", "q", "enter":
				m.mode = modeList
				return m, nil
			}
			var cmd tea.Cmd
			m.vp, cmd = m.vp.Update(msg)
			return m, cmd
		}

		// Confirmation prompt mode
		if m.mode == modeConfirm {
			switch key {
			case "y", "Y":
				act := m.confirmAction
				m.confirmAction = nil
				m.confirmPrompt = ""
				m.mode = modeList
				if act != nil {
					cmd := act(&m)
					return m, cmd
				}
				return m, nil
			case "n", "N", "esc", "q":
				m.confirmAction = nil
				m.confirmPrompt = ""
				m.mode = modeList
				m.statusLine = styleSubtle.Render("Cancelled")
				return m, nil
			}
			return m, nil
		}

		// Ignore action keys while a remote command is in flight (except quit)
		if m.loading {
			if key == "q" {
				return m, tea.Quit
			}
			return m, nil
		}

		// List navigation & actions
		switch key {
		case "q":
			return m, tea.Quit
		case "up", "k":
			if m.cursor > 0 {
				m.cursor--
				m.clampOffset()
			}
		case "down", "j":
			if m.cursor < len(m.filtered)-1 {
				m.cursor++
				m.clampOffset()
			}
		case "g":
			m.confirmPrompt = "Run Docker image & anonymous-volume GC on " + m.target.Host + "? [y/N]"
			m.confirmAction = func(dm *dashboardModel) tea.Cmd {
				dm.loading = true
				dm.busyTitle = "Running Docker GC on " + dm.target.Host + "..."
				cmd := joinShell([]string{"sudo", "-n", "python3", remoteReconciler, "--gc"})
				return tea.Batch(dm.spin.Tick, dm.cmdRunRemote("Docker GC", cmd, true))
			}
			m.mode = modeConfirm
		case "/":
			m.mode = modeFilter
			m.filter.Focus()
			return m, textinput.Blink
		case "esc":
			if m.filter.Value() != "" {
				m.filter.SetValue("")
				m.applyFilter()
			}
		case "r":
			m.loading = true
			m.busyTitle = fmt.Sprintf("Refreshing status from %s...", m.target.Host)
			return m, tea.Batch(m.spin.Tick, m.cmdFetchStatus())
		case "d":
			if row, ok := m.selectedRow(); ok {
				m.loading = true
				m.busyTitle = fmt.Sprintf("Dry-running %s on %s...", row.Name, m.target.Host)
				cmd := joinShell([]string{"sudo", "-n", "python3", remoteReconciler, "--dry-run", "--no-pull", "--app", row.Name})
				return m, tea.Batch(m.spin.Tick, m.cmdRunRemote("Dry-run diff: "+row.Name, cmd, false))
			}
		case "D":
			m.loading = true
			m.busyTitle = fmt.Sprintf("Dry-running all apps on %s...", m.target.Host)
			cmd := joinShell([]string{"sudo", "-n", "python3", remoteReconciler, "--dry-run", "--no-pull"})
			return m, tea.Batch(m.spin.Tick, m.cmdRunRemote("Dry-run diff: all apps", cmd, false))
		case "a":
			if row, ok := m.selectedRow(); ok {
				appName := row.Name
				m.confirmPrompt = fmt.Sprintf("Reconcile/apply %s live on %s? [y/N]", appName, m.target.Host)
				m.confirmAction = func(dm *dashboardModel) tea.Cmd {
					dm.loading = true
					dm.busyTitle = fmt.Sprintf("Reconciling %s on %s...", appName, dm.target.Host)
					cmd := joinShell([]string{"sudo", "-n", "python3", remoteLauncher, "--wait-lock", "300", "--if-locked", "fail", "--app", appName})
					return tea.Batch(dm.spin.Tick, dm.cmdRunRemote("Apply: "+appName, cmd, true))
				}
				m.mode = modeConfirm
			}
		case "l":
			if row, ok := m.selectedRow(); ok {
				m.loading = true
				m.busyTitle = fmt.Sprintf("Fetching logs for %s...", row.Name)
				cmd := buildContainerLogsCmd(row.Name, "", 120, false)
				return m, tea.Batch(m.spin.Tick, m.cmdRunRemote("Container logs: "+row.Name, cmd, false))
			}
		case "L":
			m.loading = true
			m.busyTitle = "Fetching reconcile.log..."
			cmd := joinShell([]string{"sudo", "-n", "tail", "-n", "120", remoteLogFile})
			return m, tea.Batch(m.spin.Tick, m.cmdRunRemote("Reconciler log (last 120 lines)", cmd, false))
		case "s":
			if row, ok := m.selectedRow(); ok {
				appName := row.Name
				isSuspended := m.st != nil && m.st.Suspended[appName].At > 0 || strings.Contains(row.Status, "SUSPENDED")
				if isSuspended {
					m.loading = true
					m.busyTitle = fmt.Sprintf("Resuming %s...", appName)
					cmd := joinShell([]string{"sudo", "-n", "python3", remoteReconciler, "--resume", appName})
					return m, tea.Batch(m.spin.Tick, m.cmdRunRemote("Resume: "+appName, cmd, true))
				}
				m.confirmPrompt = fmt.Sprintf("Suspend %s for 2h on %s? [y/N]", appName, m.target.Host)
				m.confirmAction = func(dm *dashboardModel) tea.Cmd {
					dm.loading = true
					dm.busyTitle = fmt.Sprintf("Suspending %s (2h)...", appName)
					cmd := joinShell([]string{"sudo", "-n", "python3", remoteReconciler, "--suspend", appName, "--for", "2h", "--reason", "tui pause"})
					return tea.Batch(dm.spin.Tick, dm.cmdRunRemote("Suspend: "+appName, cmd, true))
				}
				m.mode = modeConfirm
			}
		}
		return m, nil

	default:
		var cmd tea.Cmd
		m.spin, cmd = m.spin.Update(msg)
		return m, cmd
	}
}

func (m dashboardModel) View() tea.View {
	var b strings.Builder

	// Top header panel
	headerText := styleTitle.Render("homeops nas — TrueNAS GitOps Dashboard") + "  " + styleSubtle.Render(m.target.User+"@"+m.target.Host)
	if m.st != nil {
		gcStr := "never"
		if m.st.LastDockerGC != nil && *m.st.LastDockerGC > 0 {
			gcStr = time.Unix(*m.st.LastDockerGC, 0).UTC().Format("2006-01-02 15:04Z")
		}
		running := 0
		for _, r := range m.rows {
			if r.State == "RUNNING" {
				running++
			}
		}
		meta := fmt.Sprintf("Converged: %s  LKG: %s  Running: %d/%d  Suspended: %d  CircuitOpen: %d  Last GC: %s",
			shortSHA(m.st.ConvergedCommit), shortSHA(m.st.LastGoodReconciler),
			running, len(m.rows), len(m.st.Suspended), len(m.st.FailedDeploys), gcStr)
		headerText += "\n" + styleSubtle.Render(meta)
	}
	b.WriteString(stylePanel.Render(headerText))
	b.WriteString("\n")

	if m.loading {
		fmt.Fprintf(&b, "\n  %s %s\n", m.spin.View(), styleInfo.Render(m.busyTitle))
	} else if m.mode == modeOutput {
		b.WriteString(styleHeader.Render("  "+m.outputTitle) + "  " + styleSubtle.Render("(↑/↓ scroll · esc/q back)") + "\n")
		b.WriteString(stylePanel.Render(m.vp.View()) + "\n")
	} else {
		if m.mode == modeFilter || m.filter.Value() != "" {
			fmt.Fprintf(&b, "  Filter: %s\n", m.filter.View())
		}
		if m.mode == modeConfirm {
			fmt.Fprintf(&b, "  %s\n", styleWarn.Render("⚠ "+m.confirmPrompt))
		}
		b.WriteString("\n")
		fmt.Fprintf(&b, "  %s\n", styleHeader.Render(fmt.Sprintf("%-22s %-10s %-24s %s", "APP", "STATE", "VERSION", "STATUS")))
		lh := m.listHeight()
		end := min(len(m.filtered), m.offset+lh)
		for i := m.offset; i < end; i++ {
			r := m.filtered[i]
			line := fmt.Sprintf("%-22s %-10s %-24s %s",
				truncate(r.Name, 22), truncate(r.State, 10), truncate(r.Version, 24), truncate(r.Status, max(20, m.width-64)))
			if i == m.cursor {
				fmt.Fprintf(&b, "▸ %s\n", styleSelected.Render(line))
			} else {
				switch r.Alert {
				case 2:
					fmt.Fprintf(&b, "  %s\n", styleErr.Render(line))
				case 1:
					fmt.Fprintf(&b, "  %s\n", styleWarn.Render(line))
				default:
					fmt.Fprintf(&b, "  %s\n", line)
				}
			}
		}
		if len(m.filtered) == 0 {
			b.WriteString(styleSubtle.Render("  (no matching apps)") + "\n")
		}
	}

	b.WriteString("\n")
	if m.statusLine != "" {
		fmt.Fprintf(&b, "  %s\n", m.statusLine)
	}
	b.WriteString("  " + styleSubtle.Render("↑/↓ move · / filter · d diff · D diff-all · a apply · l app-logs · L rec-log · s suspend/resume · g gc · r refresh · q quit"))

	v := tea.NewView(b.String())
	v.AltScreen = true
	v.WindowTitle = "homeops nas — TrueNAS GitOps"
	return v
}

func newDashboardCommand(opts *targetOpts) *cobra.Command {
	return &cobra.Command{
		Use:     "dashboard",
		Aliases: []string{"tui", "watch"},
		Short:   "Launch interactive Bubbletea TUI dashboard for nas01 GitOps apps",
		RunE: func(cmd *cobra.Command, _ []string) error {
			target := resolveTarget(*opts)
			if !isInteractiveFn() {
				// Non-TTY fallback prints standard table status cleanly.
				st, err := fetchNASStatus(cmd.Context(), target)
				if err != nil {
					return err
				}
				return renderStatus(cmd.OutOrStdout(), st)
			}
			prog := tea.NewProgram(newDashboardModel(cmd.Context(), target))
			_, err := prog.Run()
			return err
		},
	}
}

func buildContainerLogsCmd(app, service string, lines int, follow bool) string {
	svc := service
	if svc == "" {
		svc = app
	}
	fFlag := ""
	if follow {
		fFlag = " -f"
	}
	return fmt.Sprintf(
		`cid=$(sudo -n docker ps -aq --filter %s --filter %s | head -n1); [ -n "$cid" ] || cid=$(sudo -n docker ps -aq --filter %s | head -n1); [ -n "$cid" ] || { echo "no container found for app %s" >&2; exit 1; }; sudo -n docker logs --tail %d%s "$cid"`,
		common.ShellQuote("label=com.docker.compose.project=ix-"+app),
		common.ShellQuote("label=com.docker.compose.service="+svc),
		common.ShellQuote("label=com.docker.compose.project=ix-"+app),
		app,
		lines,
		fFlag,
	)
}
