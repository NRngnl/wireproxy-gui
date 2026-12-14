package tui

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/huh/v2"
	"charm.land/lipgloss/v2"

	"github.com/NRngnl/wireproxy-gui/internal/application"
	"github.com/NRngnl/wireproxy-gui/internal/profile"
	"github.com/NRngnl/wireproxy-gui/internal/svcinstall"
	"github.com/NRngnl/wireproxy-gui/internal/tui/screens"
)

type mode int

const (
	modeList mode = iota
	modeForm
	modeConfirm
	modeExitNode
	modeImportExport
	modeHelp
	modeService
	modeForwards
)

type importExportKind int

const (
	importExportImport importExportKind = iota
	importExportExport
)

type model struct {
	core    Application
	loadErr error

	program *tea.Program

	list list

	logView   viewport.Model
	altScreen bool
	logTails  map[string]bool

	lastActionErr error
	toast         string

	mode mode

	form              *screens.EditForm
	confirm           *screens.Confirm
	confirmKind       confirmKind
	exitNode          *screens.ExitNodePicker
	exitNodeProfileID string
	forwards          *screens.LocalForwardsPanel
	pathPrompt        *screens.PathPrompt
	importExport      importExportKind

	svc          svcinstall.Installer
	serviceModel *screens.ServicePanel
	serviceGen   int
	forwardGen   int

	width  int
	height int

	quitting bool
}

type confirmKind int

const (
	confirmDelete confirmKind = iota
)

type list struct {
	items      []screens.ProfileItem
	selected   int
	selectedID string
}

func newModel(core Application, loadErr error) *model {
	m := &model{
		core:     core,
		loadErr:  loadErr,
		logView:  viewport.New(viewport.WithWidth(80), viewport.WithHeight(20)),
		logTails: map[string]bool{},
		svc:      svcinstall.New(),
	}
	m.refreshList()
	m.refreshLogView(true)
	return m
}

func formatLogEntries(entries []application.LogEntry) string {
	lines := make([]string, 0, len(entries))
	for _, entry := range entries {
		if strings.TrimSpace(entry.Message) == "" {
			continue
		}
		lines = append(lines, entry.At.Format("15:04:05")+"  "+entry.Message)
	}
	return strings.Join(lines, "\n")
}

func (m *model) selectedLogTail() bool {
	if m.list.selectedID == "" {
		return true
	}
	tail, ok := m.logTails[m.list.selectedID]
	return !ok || tail
}

func (m *model) setSelectedLogTail(tail bool) {
	if m.list.selectedID == "" {
		return
	}
	if m.logTails == nil {
		m.logTails = map[string]bool{}
	}
	m.logTails[m.list.selectedID] = tail
}

func (m *model) refreshLogView(forceTail bool) {
	if m.list.selectedID == "" {
		m.logView.SetContent("")
		return
	}
	entries := m.core.Logs(m.list.selectedID)
	m.logView.SetContent(formatLogEntries(entries))
	if forceTail {
		m.setSelectedLogTail(true)
		m.logView.GotoBottom()
		return
	}
	if m.selectedLogTail() {
		m.logView.GotoBottom()
	}
}

func (m *model) handleLogChange() {
	wasAtBottom := m.logView.AtBottom()
	entries := m.core.Logs(m.list.selectedID)
	m.logView.SetContent(formatLogEntries(entries))
	if wasAtBottom {
		m.setSelectedLogTail(true)
		m.logView.GotoBottom()
	} else {
		m.setSelectedLogTail(false)
	}
}

func (m *model) selectProfileByID(id string) {
	m.list.selectedID = id
	if i := slices.IndexFunc(m.list.items, func(item screens.ProfileItem) bool { return item.ID() == id }); i >= 0 {
		m.list.selected = i
	}
}

func (m *model) selectedProfile() (profile.Profile, bool) {
	if m.list.selectedID == "" {
		return profile.Profile{}, false
	}
	item, ok := m.core.Profile(m.list.selectedID)
	if !ok {
		m.toast = "profile no longer exists"
		return profile.Profile{}, false
	}
	return item, true
}

func (m *model) refreshList() {
	profiles := m.core.Profiles()
	items := make([]screens.ProfileItem, 0, len(profiles))
	for _, p := range profiles {
		items = append(items, screens.ProfileItem{Profile: p, Status: m.core.Status(p.ID)})
	}
	m.list.items = items

	if len(items) == 0 {
		m.list.selected = 0
		m.list.selectedID = ""
		return
	}

	if i := slices.IndexFunc(items, func(item screens.ProfileItem) bool { return item.ID() == m.list.selectedID }); i >= 0 {
		m.list.selected = i
		return
	}

	m.list.selected = min(max(m.list.selected, 0), len(items)-1)
	m.list.selectedID = items[m.list.selected].ID()
}

// Init implements tea.Model.
func (m *model) Init() tea.Cmd {
	return nil
}

// Update implements tea.Model.
func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.applyLayout()
		return m, nil

	case forwardResultMsg:
		return m, m.applyForwardResult(msg)

	case changeMsg:
		m.refreshList()
		m.refreshForwards()
		if msg.change.ProfileID != "" && msg.change.ProfileID == m.list.selectedID {
			m.handleLogChange()
		}
		return m, nil

	case screens.ExitNodesLoadedMsg:
		if m.mode == modeExitNode && m.exitNode != nil && msg.ProfileID == m.exitNodeProfileID {
			m.exitNode.SetExitNodes(msg.Nodes)
		}
		return m, nil

	case screens.ExitNodesErrMsg:
		if m.mode == modeExitNode && msg.ProfileID == m.exitNodeProfileID {
			m.closeModal()
			m.lastActionErr = msg.Err
		}
		return m, nil

	case tea.KeyPressMsg:
		if m.mode != modeList {
			return m.updateActiveMode(msg)
		}

		switch {
		case key.Matches(msg, keys.Quit):
			m.quitting = true
			return m, tea.Quit
		case key.Matches(msg, keys.Up):
			m.moveSelection(-1)
			return m, nil
		case key.Matches(msg, keys.Down):
			m.moveSelection(1)
			return m, nil
		case key.Matches(msg, keys.GoTop):
			m.clearTransientMessages()
			m.logView.GotoTop()
			m.setSelectedLogTail(false)
			return m, nil
		case key.Matches(msg, keys.GoBottom):
			m.clearTransientMessages()
			m.logView.GotoBottom()
			m.setSelectedLogTail(true)
			return m, nil
		case key.Matches(msg, keys.Connect):
			m.doConnect()
			return m, nil
		case key.Matches(msg, keys.ConnectAll):
			m.doConnectAll()
			return m, nil
		case key.Matches(msg, keys.Disconnect):
			m.doDisconnect()
			return m, nil
		case key.Matches(msg, keys.DisconnectAll):
			m.clearTransientMessages()
			m.core.DisconnectAll()
			return m, nil
		case key.Matches(msg, keys.Add):
			return m.openAddForm()
		case key.Matches(msg, keys.Edit):
			return m.openEditForm()
		case key.Matches(msg, keys.Delete):
			return m.openDeleteConfirm()
		case key.Matches(msg, keys.New):
			return m.openExitNodePicker()
		case key.Matches(msg, keys.Login):
			m.doLogin()
			return m, nil
		case key.Matches(msg, keys.Logout):
			return m.doLogout()
		case key.Matches(msg, keys.Import):
			return m.openImportPrompt()
		case key.Matches(msg, keys.Export):
			return m.openExportPrompt()
		case key.Matches(msg, keys.Help):
			m.clearTransientMessages()
			m.mode = modeHelp
			return m, nil
		case key.Matches(msg, keys.Forwards):
			return m.openForwards()
		case key.Matches(msg, keys.Service):
			return m.openServicePanel()
		}

	case screens.StatusResultMsg:
		if m.mode == modeService && m.serviceModel != nil && msg.Gen == m.serviceGen {
			m.serviceModel.Loading = false
			m.serviceModel.Status = msg.Status
			m.serviceModel.Err = msg.Err
			m.serviceModel.LockErr = false
		}
		return m, nil

	case screens.ActionResultMsg:
		if m.mode == modeService && m.serviceModel != nil && msg.Gen == m.serviceGen {
			m.serviceModel.Busy = false
			if msg.Err != nil {
				m.serviceModel.Err = msg.Err
				m.serviceModel.LockErr = errors.Is(msg.Err, svcinstall.ErrLockHeld)
				return m, nil
			}
			if msg.Installed {
				m.toast = "Start on login enabled"
			} else {
				m.toast = "Start on login disabled"
			}
			m.closeModal()
		}
		return m, nil
	}

	if m.mode == modeForwards && m.forwards != nil {
		return m.runForwardAction(m.forwards.HandleMsg(msg))
	}
	return m, nil
}

func (m *model) updateActiveMode(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch m.mode {
	case modeForm:
		return m.updateForm(msg)
	case modeConfirm:
		return m.updateConfirm(msg)
	case modeExitNode:
		return m.updateExitNode(msg)
	case modeImportExport:
		return m.updateImportExport(msg)
	case modeHelp:
		return m.updateHelp(msg)
	case modeService:
		return m.updateService(msg)
	case modeForwards:
		return m.updateForwards(msg)
	}
	return m, nil
}

func (m *model) closeModal() {
	m.mode = modeList
	m.form = nil
	m.confirm = nil
	m.exitNode = nil
	m.exitNodeProfileID = ""
	m.pathPrompt = nil
	m.serviceModel = nil
	m.forwards = nil
}

func (m *model) openServicePanel() (tea.Model, tea.Cmd) {
	m.clearTransientMessages()
	supported := m.svc != nil && m.svc.Supported()
	m.serviceModel = screens.NewServicePanel(supported)
	m.mode = modeService
	m.serviceGen++
	if !supported {
		return m, nil
	}
	return m, screens.LoadStatusCmd(context.Background(), m.svc, m.serviceGen)
}

func (m *model) updateService(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	install, uninstall, forceInstall, closePanel := m.serviceModel.HandleKey(msg)

	if closePanel {
		m.closeModal()
		return m, nil
	}

	if install || forceInstall {
		m.serviceModel.Busy = true
		opts := svcinstall.Options{Force: forceInstall}
		return m, screens.InstallCmd(context.Background(), m.svc, opts, m.serviceGen)
	}
	if uninstall {
		m.serviceModel.Busy = true
		return m, screens.UninstallCmd(context.Background(), m.svc, m.serviceGen)
	}
	return m, nil
}

func (m *model) openAddForm() (tea.Model, tea.Cmd) {
	m.clearTransientMessages()
	newProfile, err := m.core.Add("New profile")
	if err != nil {
		m.lastActionErr = err
		return m, nil
	}
	m.refreshList()
	m.selectProfileByID(newProfile.ID)
	m.form = screens.NewEditForm(newProfile, true)
	m.mode = modeForm
	return m, m.form.Form().Init()
}

func (m *model) openEditForm() (tea.Model, tea.Cmd) {
	m.clearTransientMessages()
	existing, ok := m.selectedProfile()
	if !ok {
		return m, nil
	}
	m.form = screens.NewEditForm(existing, false)
	m.mode = modeForm
	return m, m.form.Form().Init()
}

func (m *model) updateForm(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if key.Matches(msg, keys.Escape) {
		m.closeModal()
		return m, nil
	}

	formModel, cmd := m.form.Form().Update(msg)
	form, ok := formModel.(*huh.Form)
	if ok {
		*m.form.Form() = *form
	}

	switch m.form.Form().State {
	case huh.StateCompleted:
		result := m.form.Result()
		_, err := m.core.Save(result)
		if err != nil {
			m.lastActionErr = err
			m.closeModal()
			return m, nil
		}
		m.closeModal()
		m.refreshList()
		m.selectProfileByID(result.ID)
		m.toast = "Saved"
		return m, nil
	case huh.StateAborted:
		m.closeModal()
		return m, nil
	}

	return m, cmd
}

func (m *model) openDeleteConfirm() (tea.Model, tea.Cmd) {
	m.clearTransientMessages()
	item, ok := m.selectedProfile()
	if !ok {
		return m, nil
	}
	m.confirm = screens.NewConfirm(fmt.Sprintf("Delete profile %q?", item.Name))
	m.confirmKind = confirmDelete
	m.mode = modeConfirm
	return m, nil
}

func (m *model) updateConfirm(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	resolved, confirmed := m.confirm.HandleKey(msg)
	if !resolved {
		return m, nil
	}

	kind := m.confirmKind
	selectedID := m.list.selectedID
	m.closeModal()

	if !confirmed {
		return m, nil
	}

	if kind == confirmDelete {
		err := m.core.Delete(selectedID)
		if err != nil {
			m.lastActionErr = err
			return m, nil
		}
		if m.list.selectedID == selectedID {
			m.list.selectedID = ""
		}
		m.refreshList()
		m.refreshLogView(true)
		m.toast = "Deleted"
	}

	return m, nil
}

func (m *model) openExitNodePicker() (tea.Model, tea.Cmd) {
	m.clearTransientMessages()
	item, ok := m.selectedProfile()
	if !ok {
		return m, nil
	}
	if !item.IsTailscale() {
		m.toast = "exit-node selection is Tailscale-only"
		return m, nil
	}

	m.exitNode = screens.NewExitNodePicker(m.width, m.height)
	m.exitNode.SetLoading(true)
	m.exitNodeProfileID = item.ID
	m.mode = modeExitNode
	return m, screens.LoadExitNodesCmd(context.Background(), m.core, item.ID)
}

func (m *model) updateExitNode(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if key.Matches(msg, keys.Escape) {
		m.closeModal()
		return m, nil
	}

	if m.exitNode.Loading {
		return m, nil
	}

	if msg.Code == tea.KeyEnter {
		selected, ok := m.exitNode.Selected()
		if !ok {
			m.closeModal()
			return m, nil
		}
		profileID := m.exitNodeProfileID
		existing, ok := m.core.Profile(profileID)
		m.closeModal()
		if !ok {
			m.toast = "profile no longer exists"
			return m, nil
		}
		existing.TailscaleConfig.ExitNode = selected.ID
		_, err := m.core.Save(existing)
		if err != nil {
			m.lastActionErr = err
			return m, nil
		}
		m.refreshList()
		m.toast = "Exit node updated"
		return m, nil
	}

	var cmd tea.Cmd
	m.exitNode.List, cmd = m.exitNode.List.Update(msg)
	return m, cmd
}

func (m *model) doLogin() {
	m.clearTransientMessages()
	if m.list.selectedID == "" {
		return
	}
	err := m.core.Login(m.list.selectedID)
	if err != nil {
		m.lastActionErr = err
		return
	}
	m.refreshList()
	m.toast = "Login started"
}

func (m *model) doLogout() (tea.Model, tea.Cmd) {
	m.clearTransientMessages()
	if m.list.selectedID == "" {
		return m, nil
	}
	err := m.core.Logout(context.Background(), m.list.selectedID)
	if err != nil {
		m.lastActionErr = err
		return m, nil
	}
	m.refreshList()
	m.toast = "Logged out"
	return m, nil
}

func (m *model) openImportPrompt() (tea.Model, tea.Cmd) {
	m.clearTransientMessages()
	m.pathPrompt = screens.NewPathPrompt("Import from file:", "")
	m.importExport = importExportImport
	m.mode = modeImportExport
	return m, nil
}

func (m *model) openExportPrompt() (tea.Model, tea.Cmd) {
	m.clearTransientMessages()
	m.pathPrompt = screens.NewPathPrompt("Export to file:", "wireproxy-profiles.json")
	m.importExport = importExportExport
	m.mode = modeImportExport
	return m, nil
}

func (m *model) updateImportExport(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if key.Matches(msg, keys.Escape) {
		m.closeModal()
		return m, nil
	}

	if msg.Code == tea.KeyEnter {
		path := strings.TrimSpace(m.pathPrompt.Submit())
		kind := m.importExport
		m.closeModal()
		if path == "" {
			return m, nil
		}

		switch kind {
		case importExportImport:
			imported, err := screens.ImportFromPath(m.core, path)
			if err != nil {
				m.lastActionErr = err
				return m, nil
			}
			m.refreshList()
			if len(imported) > 0 {
				m.selectProfileByID(imported[0].ID)
			}
			m.toast = fmt.Sprintf("Imported %d profile(s) from %s", len(imported), filepath.Base(path))
		case importExportExport:
			profiles := m.core.Profiles()
			ids := make([]string, len(profiles))
			for i, p := range profiles {
				ids[i] = p.ID
			}
			err := screens.ExportToPath(m.core, path, ids)
			if err != nil {
				m.lastActionErr = err
				return m, nil
			}
			m.toast = "Exported"
		}
		return m, nil
	}

	cmd := m.pathPrompt.Update(msg)
	return m, cmd
}

func (m *model) updateHelp(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if key.Matches(msg, keys.Help) || key.Matches(msg, keys.Escape) {
		m.mode = modeList
		return m, nil
	}
	return m, nil
}

func (m *model) clearTransientMessages() {
	m.lastActionErr = nil
	m.toast = ""
}

func (m *model) selectedUnlockedID() (string, bool) {
	m.clearTransientMessages()
	if m.list.selectedID == "" {
		return "", false
	}
	if m.core.RuntimeLocked(m.list.selectedID) {
		m.toast = "profile is starting/stopping, please wait"
		return "", false
	}
	return m.list.selectedID, true
}

func (m *model) doConnect() {
	id, ok := m.selectedUnlockedID()
	if !ok {
		return
	}
	err := m.core.Connect(id)
	if err != nil {
		m.lastActionErr = err
		return
	}
	m.refreshList()
}

func (m *model) doConnectAll() {
	m.clearTransientMessages()
	err := m.core.ConnectAll()
	if err != nil {
		m.lastActionErr = err
		return
	}
	m.refreshList()
}

func (m *model) doDisconnect() {
	id, ok := m.selectedUnlockedID()
	if !ok {
		return
	}
	m.core.Disconnect(id)
	m.refreshList()
}

func (m *model) moveSelection(delta int) {
	if len(m.list.items) == 0 {
		return
	}
	next := min(max(m.list.selected+delta, 0), len(m.list.items)-1)
	if next == m.list.selected {
		return
	}
	m.list.selected = next
	m.list.selectedID = m.list.items[next].ID()
	m.refreshLogView(true)
}

func (m *model) applyLayout() {
	if m.width <= 0 || m.height <= 0 {
		return
	}
	const logWidthFraction = 0.4
	logWidth := max(int(float64(m.width)*logWidthFraction), 20)
	logHeight := max(m.height-8, 3)
	m.logView.SetWidth(logWidth)
	m.logView.SetHeight(logHeight)
}

// View implements tea.Model.
func (m *model) View() tea.View {
	v := tea.NewView(m.render())
	v.AltScreen = m.altScreen
	return v
}

func (m *model) render() string {
	if m.quitting {
		return ""
	}

	var banner strings.Builder
	if m.loadErr != nil {
		banner.WriteString(errorBannerStyle.Render(fmt.Sprintf("Failed to load profiles: %v", m.loadErr)))
		banner.WriteString("\n\n")
	}
	if m.lastActionErr != nil {
		banner.WriteString(errorBannerStyle.Render(fmt.Sprintf("Action failed: %v", m.lastActionErr)))
		banner.WriteString("\n\n")
	}
	if m.toast != "" {
		banner.WriteString(toastStyle.Render(m.toast))
		banner.WriteString("\n\n")
	}

	if overlay, ok := m.modalView(); ok {
		return banner.String() + overlay
	}

	if len(m.list.items) == 0 {
		return banner.String() + emptyStateStyle.Render(
			"No profiles yet. Press 'a' to add a WireGuard or Tailscale profile.",
		)
	}

	var body strings.Builder
	for i, item := range m.list.items {
		line := item.Title() + "  " + item.Description()
		if i == m.list.selected {
			body.WriteString(selectedItemStyle.Render("> " + line))
		} else {
			body.WriteString("  ")
			body.WriteString(line)
		}
		body.WriteByte('\n')
	}

	listPane := sidebarStyle.Render(body.String())
	detailPane := detailStyle.Render(m.renderDetail())
	logPane := logViewportStyle.Render(m.logView.View())

	rightColumn := lipgloss.JoinVertical(lipgloss.Left, detailPane, logPane)
	panes := lipgloss.JoinHorizontal(lipgloss.Top, listPane, rightColumn)

	return banner.String() + titleStyle.Render("Wireproxy GUI — Profiles") + "\n\n" + panes
}

func (m *model) helpWidth() int {
	if m.width > 0 {
		return m.width
	}
	return 80
}

func (m *model) modalView() (string, bool) {
	var title, content string
	switch m.mode {
	case modeHelp:
		title, content = "Help", screens.FullHelpView(keys, m.helpWidth())
	case modeForm:
		title = "Edit profile"
		if m.form.IsNew() {
			title = "Add profile"
		}
		content = m.form.Form().View()
	case modeConfirm:
		title, content = "Confirm", m.confirm.View()
	case modeExitNode:
		title, content = "Exit node", m.exitNode.View()
	case modeImportExport:
		title, content = "Path", m.pathPrompt.View()
	case modeForwards:
		title, content = "Local forwards", m.forwards.View()
	case modeService:
		title, content = "Start on Login", m.serviceModel.View()
	default:
		return "", false
	}
	return titleStyle.Render("Wireproxy GUI — "+title) + "\n\n" + content, true
}

func (m *model) renderDetail() string {
	if m.list.selected < 0 || m.list.selected >= len(m.list.items) {
		return "No profile selected"
	}
	item := m.list.items[m.list.selected]

	kind := "WireGuard"
	if item.Profile.IsTailscale() {
		kind = "Tailscale"
	}

	glyph, style := screens.StatusGlyph(item.Status)
	statusLine := style.Render(glyph) + " " + string(item.Status)

	lines := []string{
		detailLabelStyle.Render("Name:") + " " + item.Profile.Name,
		detailLabelStyle.Render("Kind:") + " " + kind,
		detailLabelStyle.Render("Bind Address:") + " " + item.Profile.BindAddress(),
		detailLabelStyle.Render("Status:") + " " + statusLine,
	}
	return strings.Join(lines, "\n")
}
