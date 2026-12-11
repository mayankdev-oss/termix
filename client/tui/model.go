package tui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/google/uuid"

	"github.com/mayankdev-oss/termix/client/api"
	clientauth "github.com/mayankdev-oss/termix/client/auth"
	"github.com/mayankdev-oss/termix/client/ws"
)

// Version is displayed in the Termix TUI header.
const Version = "v0.2.0"

const (
	defaultHistoryLimit = 50
	minWidth            = 40
	minHeight           = 12
)

type screen int

const (
	screenAuth screen = iota
	screenChat
)

type authMode int

const (
	modeLogin authMode = iota
	modeRegister
)

// RESTClient abstracts REST authentication, DM management, and message history requests.
type RESTClient interface {
	BaseURL() string
	Register(ctx context.Context, username, password string) (api.AuthResponse, error)
	Login(ctx context.Context, username, password string) (api.AuthResponse, error)
	ListGlobalMessages(ctx context.Context, accessToken string, limit int) ([]api.Message, error)
	ListConversationMessages(ctx context.Context, accessToken string, conversationID uuid.UUID, limit int) ([]api.Message, error)
	OpenDM(ctx context.Context, accessToken, targetUsername string) (api.Conversation, error)
	ListConversations(ctx context.Context, accessToken string) ([]api.Conversation, error)
}

// SessionStore abstracts 0600 local session storage.
type SessionStore interface {
	Load() (clientauth.Session, error)
	Save(sess clientauth.Session) error
	Clear() error
}

// WSClient abstracts the auto-reconnecting WebSocket client.
type WSClient interface {
	Start()
	Events() <-chan ws.Event
	SendTextTo(ctx context.Context, conversationID uuid.UUID, content string) (uuid.UUID, error)
	Subscribe(ctx context.Context, conversationID uuid.UUID) error
	Close() error
}

// WSFactory creates a WSClient bound to baseURL, accessToken, and history loader.
type WSFactory func(baseURL, accessToken string, fetch ws.HistoryFetcher) (WSClient, error)

// Config wires dependencies and optional resumed session for the TUI Model.
type Config struct {
	REST      RESTClient
	Store     SessionStore
	WSFactory WSFactory
	Session   *clientauth.Session
}

type authSuccessMsg struct {
	session clientauth.Session
}

type authErrMsg struct {
	err error
}

type wsReadyMsg struct {
	gen    int
	client WSClient
	err    error
}

type wsEventMsg struct {
	gen int
	ev  ws.Event
	ok  bool
}

type sendResultMsg struct {
	err error
}

type convSwitchedMsg struct {
	gen      int
	conv     api.Conversation
	messages []api.Message
	err      error
}

type convListMsg struct {
	gen   int
	convs []api.Conversation
	err   error
}

type dmHistoryRefreshMsg struct {
	gen      int
	convID   uuid.UUID
	messages []api.Message
	err      error
}

type logoutDoneMsg struct {
	err error
}

// Model is the minimal single-screen Bubble Tea application for Termix.
type Model struct {
	rest      RESTClient
	store     SessionStore
	wsFactory WSFactory
	theme     theme

	screen    screen
	authMode  authMode
	authFocus int // 0=username, 1=password
	authBusy  bool
	authErr   string

	userInput textinput.Model
	passInput textinput.Model
	composer  textinput.Model
	viewport  viewport.Model

	width  int
	height int

	session        *clientauth.Session
	wsClient       WSClient
	wsGen          int
	connected      bool
	onlineCount    int
	statusText     string
	chatErr        string
	infoText       string
	activeConvID   uuid.UUID
	activeLabel    string
	messagesByConv map[uuid.UUID][]api.Message
	dmPeers        map[uuid.UUID]string
	unreadCounts   map[uuid.UUID]int
}

// NewModel constructs the Termix Bubble Tea Model, auto-resuming cfg.Session if valid.
func NewModel(cfg Config) Model {
	if cfg.WSFactory == nil {
		cfg.WSFactory = defaultWSFactory
	}

	userIn := textinput.New()
	userIn.Placeholder = "username (3-32 chars)"
	userIn.CharLimit = 32
	userIn.Width = 34
	userIn.Focus()

	passIn := textinput.New()
	passIn.Placeholder = "password (8+ chars)"
	passIn.EchoMode = textinput.EchoPassword
	passIn.EchoCharacter = '*'
	passIn.CharLimit = 128
	passIn.Width = 34

	comp := textinput.New()
	comp.Placeholder = "Message Global Chat... (/dm <user>, /dms, /logout)"
	comp.CharLimit = 2000
	comp.Width = 60

	vp := viewport.New(78, 16)

	m := Model{
		rest:           cfg.REST,
		store:          cfg.Store,
		wsFactory:      cfg.WSFactory,
		theme:          defaultTheme(),
		screen:         screenAuth,
		authMode:       modeRegister,
		userInput:      userIn,
		passInput:      passIn,
		composer:       comp,
		viewport:       vp,
		width:          80,
		height:         24,
		statusText:     "connecting...",
		activeConvID:   ws.GlobalChatID,
		activeLabel:    "Global Chat",
		messagesByConv: make(map[uuid.UUID][]api.Message),
		dmPeers:        make(map[uuid.UUID]string),
		unreadCounts:   make(map[uuid.UUID]int),
	}

	if cfg.Session != nil && cfg.Session.AccessToken != "" && !cfg.Session.IsExpired(time.Now().UTC()) {
		sess := *cfg.Session
		m.session = &sess
		m.screen = screenChat
		m.userInput.Blur()
		m.composer.Focus()
	}

	return m
}

func defaultWSFactory(baseURL, accessToken string, fetch ws.HistoryFetcher) (WSClient, error) {
	return ws.NewClient(ws.Config{
		BaseURL:      baseURL,
		AccessToken:  accessToken,
		FetchHistory: fetch,
	})
}

// Init kicks off cursor blinking and connects immediately when resuming a saved session.
func (m Model) Init() tea.Cmd {
	if m.screen == screenChat && m.session != nil {
		return tea.Batch(textinput.Blink, m.startWSCmd(m.wsGen, *m.session))
	}
	return textinput.Blink
}

// Close releases any active WebSocket resources when the program exits.
func (m *Model) Close() {
	if m.wsClient != nil {
		_ = m.wsClient.Close()
		m.wsClient = nil
	}
}

// Update handles keyboard input, terminal resizes, auth results, and WebSocket events.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.resize(msg.Width, msg.Height)
		return m, nil

	case tea.KeyMsg:
		if msg.Type == tea.KeyCtrlC {
			m.Close()
			return m, tea.Quit
		}
		if m.screen == screenAuth {
			return m.updateAuthKey(msg)
		}
		return m.updateChatKey(msg)

	case authSuccessMsg:
		m.authBusy = false
		m.authErr = ""
		m.passInput.SetValue("")
		sess := msg.session
		m.session = &sess
		m.screen = screenChat
		m.resetChatState()
		m.userInput.Blur()
		m.passInput.Blur()
		m.composer.Focus()
		m.refreshViewport(true)
		m.wsGen++
		return m, tea.Batch(textinput.Blink, m.startWSCmd(m.wsGen, sess))

	case authErrMsg:
		m.authBusy = false
		m.authErr = friendlyErr(msg.err)
		return m, nil

	case wsReadyMsg:
		if msg.gen != m.wsGen || m.screen != screenChat {
			if msg.client != nil {
				_ = msg.client.Close()
			}
			return m, nil
		}
		if msg.err != nil {
			m.chatErr = friendlyErr(msg.err)
			m.statusText = "disconnected"
			return m, nil
		}
		m.wsClient = msg.client
		m.wsClient.Start()
		return m, waitWSEventCmd(msg.gen, m.wsClient)

	case wsEventMsg:
		if msg.gen != m.wsGen || !msg.ok || m.screen != screenChat {
			return m, nil
		}
		extraCmd := m.handleWSEvent(msg.ev)
		return m, tea.Batch(waitWSEventCmd(msg.gen, m.wsClient), extraCmd)

	case convSwitchedMsg:
		if msg.gen != m.wsGen || m.screen != screenChat {
			return m, nil
		}
		if msg.err != nil {
			m.chatErr = friendlyErr(msg.err)
			return m, nil
		}
		m.switchToConversation(msg.conv, msg.messages)
		return m, nil

	case convListMsg:
		if msg.gen != m.wsGen || m.screen != screenChat {
			return m, nil
		}
		if msg.err != nil {
			m.chatErr = friendlyErr(msg.err)
			return m, nil
		}
		m.applyConversationList(msg.convs)
		return m, nil

	case dmHistoryRefreshMsg:
		if msg.gen != m.wsGen || m.screen != screenChat {
			return m, nil
		}
		if msg.err != nil {
			m.chatErr = friendlyErr(msg.err)
			return m, nil
		}
		m.messagesByConv[msg.convID] = mergeMessages(m.messagesByConv[msg.convID], msg.messages)
		if msg.convID == m.activeConvID {
			m.refreshViewport(true)
		}
		return m, nil

	case sendResultMsg:
		if msg.err != nil {
			m.chatErr = friendlyErr(msg.err)
		}
		return m, nil

	case logoutDoneMsg:
		if msg.err != nil {
			m.authErr = friendlyErr(msg.err)
		}
		return m, nil
	}

	if m.screen == screenAuth {
		var cmd tea.Cmd
		if m.authFocus == 0 {
			m.userInput, cmd = m.userInput.Update(msg)
		} else {
			m.passInput, cmd = m.passInput.Update(msg)
		}
		return m, cmd
	}

	var compCmd, vpCmd tea.Cmd
	m.composer, compCmd = m.composer.Update(msg)
	m.viewport, vpCmd = m.viewport.Update(msg)
	return m, tea.Batch(compCmd, vpCmd)
}

func (m *Model) resetChatState() {
	m.messagesByConv = make(map[uuid.UUID][]api.Message)
	m.dmPeers = make(map[uuid.UUID]string)
	m.unreadCounts = make(map[uuid.UUID]int)
	m.activeConvID = ws.GlobalChatID
	m.activeLabel = "Global Chat"
	m.composer.Placeholder = "Message Global Chat... (/dm <user>, /dms, /logout)"
	m.chatErr = ""
	m.infoText = ""
	m.connected = false
	m.onlineCount = 0
	m.statusText = "connecting..."
}

func (m Model) updateAuthKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.authBusy {
		if msg.Type == tea.KeyEsc {
			m.Close()
			return m, tea.Quit
		}
		return m, nil
	}

	switch msg.Type {
	case tea.KeyEsc:
		m.Close()
		return m, tea.Quit
	case tea.KeyCtrlT:
		if m.authMode == modeLogin {
			m.authMode = modeRegister
		} else {
			m.authMode = modeLogin
		}
		m.authErr = ""
		return m, nil
	case tea.KeyTab, tea.KeyShiftTab:
		m.toggleAuthFocus()
		return m, nil
	case tea.KeyEnter:
		if m.authFocus == 0 {
			m.toggleAuthFocus()
			return m, nil
		}
		username := strings.TrimSpace(m.userInput.Value())
		password := m.passInput.Value()
		if len(username) < 3 {
			m.authErr = "username must be at least 3 characters"
			return m, nil
		}
		if len(password) < 8 {
			m.authErr = "password must be at least 8 characters"
			return m, nil
		}
		m.authBusy = true
		m.authErr = ""
		return m, m.submitAuthCmd(username, password)
	}

	var cmd tea.Cmd
	if m.authFocus == 0 {
		m.userInput, cmd = m.userInput.Update(msg)
	} else {
		m.passInput, cmd = m.passInput.Update(msg)
	}
	return m, cmd
}

func (m Model) updateChatKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.Type {
	case tea.KeyEsc:
		m.Close()
		return m, tea.Quit
	case tea.KeyPgUp, tea.KeyPgDown, tea.KeyCtrlU, tea.KeyCtrlD:
		var vpCmd tea.Cmd
		m.viewport, vpCmd = m.viewport.Update(msg)
		return m, vpCmd
	case tea.KeyEnter:
		text := strings.TrimSpace(m.composer.Value())
		if text == "" {
			return m, nil
		}
		m.composer.SetValue("")
		m.chatErr = ""
		m.infoText = ""

		if cmdModel, cmd, handled := m.handleSlashCommand(text); handled {
			return cmdModel, cmd
		}

		if m.wsClient == nil {
			m.chatErr = "not connected yet"
			return m, nil
		}
		return m, sendTextToCmd(m.wsClient, m.activeConvID, text)
	}

	var cmd tea.Cmd
	m.composer, cmd = m.composer.Update(msg)
	return m, cmd
}

func (m Model) handleSlashCommand(text string) (tea.Model, tea.Cmd, bool) {
	if !strings.HasPrefix(text, "/") {
		return m, nil, false
	}

	fields := strings.Fields(text)
	switch fields[0] {
	case "/quit", "/exit":
		m.Close()
		return m, tea.Quit, true
	case "/logout":
		next, cmd := m.triggerLogout()
		return next, cmd, true
	case "/global":
		m.activeConvID = ws.GlobalChatID
		m.activeLabel = "Global Chat"
		m.composer.Placeholder = "Message Global Chat... (/dm <user>, /dms, /logout)"
		delete(m.unreadCounts, ws.GlobalChatID)
		m.refreshViewport(true)
		return m, nil, true
	case "/dms":
		if m.rest == nil || m.session == nil {
			m.chatErr = "not connected yet"
			return m, nil, true
		}
		return m, listConversationsCmd(m.wsGen, m.rest, *m.session), true
	case "/dm":
		if len(fields) != 2 {
			m.chatErr = "usage: /dm <username>"
			return m, nil, true
		}
		target := strings.TrimPrefix(strings.TrimSpace(fields[1]), "@")
		if len(target) < 3 {
			m.chatErr = "usage: /dm <username>"
			return m, nil, true
		}
		if m.rest == nil || m.session == nil {
			m.chatErr = "not connected yet"
			return m, nil, true
		}
		m.infoText = "opening DM @" + target + "..."
		return m, openDMCmd(m.wsGen, m.rest, m.wsClient, *m.session, target), true
	default:
		m.chatErr = "unknown command (try /dm <user>, /global, /dms, /logout, /quit)"
		return m, nil, true
	}
}

func (m *Model) toggleAuthFocus() {
	if m.authFocus == 0 {
		m.authFocus = 1
		m.userInput.Blur()
		m.passInput.Focus()
		return
	}
	m.authFocus = 0
	m.passInput.Blur()
	m.userInput.Focus()
}

func (m Model) triggerLogout() (tea.Model, tea.Cmd) {
	m.wsGen++
	m.Close()
	m.session = nil
	m.resetChatState()
	m.authErr = ""
	m.authMode = modeLogin
	m.authFocus = 0
	m.composer.Blur()
	m.userInput.Focus()
	m.passInput.Blur()
	m.screen = screenAuth

	store := m.store
	return m, func() tea.Msg {
		if store == nil {
			return logoutDoneMsg{}
		}
		return logoutDoneMsg{err: store.Clear()}
	}
}

func (m *Model) handleWSEvent(ev ws.Event) tea.Cmd {
	switch ev.Kind {
	case ws.EventConnected:
		m.connected = true
		m.onlineCount = ev.OnlineCount
		m.statusText = "connected"
		m.chatErr = ""
		if ev.History != nil {
			m.messagesByConv[ws.GlobalChatID] = mergeMessages(m.messagesByConv[ws.GlobalChatID], ev.History)
		}
		if m.activeConvID == ws.GlobalChatID {
			m.refreshViewport(true)
			return nil
		}
		m.refreshViewport(true)
		if m.rest != nil && m.session != nil {
			return refreshDMHistoryCmd(m.wsGen, m.rest, m.wsClient, *m.session, m.activeConvID)
		}

	case ws.EventDisconnected:
		m.connected = false
		m.statusText = "reconnecting..."

	case ws.EventPresence:
		m.onlineCount = ev.OnlineCount

	case ws.EventMessageCreated:
		if ev.Message != nil {
			convID := ev.Message.ConversationID
			if convID == uuid.Nil {
				convID = ws.GlobalChatID
			}
			selfName := ""
			if m.session != nil {
				selfName = m.session.Username
			}
			if convID != ws.GlobalChatID && ev.Message.SenderUsername != "" && ev.Message.SenderUsername != selfName {
				if _, exists := m.dmPeers[convID]; !exists {
					m.dmPeers[convID] = ev.Message.SenderUsername
				}
			}

			atBottom := m.viewport.AtBottom()
			m.messagesByConv[convID] = mergeMessages(m.messagesByConv[convID], []api.Message{*ev.Message})
			if convID == m.activeConvID {
				m.refreshViewport(atBottom)
			} else {
				m.unreadCounts[convID]++
			}
		}

	case ws.EventError:
		if ev.Detail != "" {
			m.chatErr = ev.Detail
		} else if ev.Err != nil {
			m.chatErr = friendlyErr(ev.Err)
		}
	}
	return nil
}

func (m *Model) switchToConversation(conv api.Conversation, messages []api.Message) {
	m.activeConvID = conv.ID
	if conv.ID == ws.GlobalChatID || conv.Type == "global" {
		m.activeConvID = ws.GlobalChatID
		m.activeLabel = "Global Chat"
		m.composer.Placeholder = "Message Global Chat... (/dm <user>, /dms, /logout)"
	} else {
		peer := conv.PeerUsername
		if peer == "" {
			peer = strings.TrimPrefix(conv.Name, "@")
		}
		m.dmPeers[conv.ID] = peer
		m.activeLabel = "DM @" + peer
		m.composer.Placeholder = fmt.Sprintf("Message @%s... (/global, /dm <user>, /dms)", peer)
	}
	delete(m.unreadCounts, m.activeConvID)
	m.messagesByConv[m.activeConvID] = mergeMessages(m.messagesByConv[m.activeConvID], messages)
	m.infoText = ""
	m.chatErr = ""
	m.refreshViewport(true)
}

func (m *Model) applyConversationList(convs []api.Conversation) {
	var parts []string
	for _, c := range convs {
		if c.ID == ws.GlobalChatID || c.Type == "global" {
			continue
		}
		peer := c.PeerUsername
		if peer == "" {
			peer = strings.TrimPrefix(c.Name, "@")
		}
		m.dmPeers[c.ID] = peer
		if n := m.unreadCounts[c.ID]; n > 0 {
			parts = append(parts, fmt.Sprintf("@%s (%d new)", peer, n))
		} else {
			parts = append(parts, "@"+peer)
		}
	}
	if len(parts) == 0 {
		m.infoText = "No DMs yet — type /dm <username> to start one"
		return
	}
	m.infoText = "DMs: " + strings.Join(parts, ", ") + " (use /dm <user> or /global)"
}

func mergeMessages(existing, incoming []api.Message) []api.Message {
	byID := make(map[int64]api.Message, len(existing)+len(incoming))
	for _, msg := range existing {
		byID[msg.ID] = msg
	}
	for _, msg := range incoming {
		byID[msg.ID] = msg
	}

	merged := make([]api.Message, 0, len(byID))
	for _, msg := range byID {
		merged = append(merged, msg)
	}
	slices.SortFunc(merged, func(a, b api.Message) int {
		if a.ID < b.ID {
			return -1
		}
		if a.ID > b.ID {
			return 1
		}
		return 0
	})
	return merged
}

func (m *Model) resize(width, height int) {
	if width < minWidth {
		width = minWidth
	}
	if height < minHeight {
		height = minHeight
	}
	m.width = width
	m.height = height

	atBottom := m.viewport.AtBottom()
	m.viewport.Width = width - 2
	// Reserve rows for header (1), divider (1), status/error (1), composer (1), help (1).
	vpHeight := height - 5
	if vpHeight < 4 {
		vpHeight = 4
	}
	m.viewport.Height = vpHeight
	m.composer.Width = max(20, width-4)
	m.refreshViewport(atBottom)
}

func (m *Model) refreshViewport(scrollBottom bool) {
	msgs := m.messagesByConv[m.activeConvID]
	if len(msgs) == 0 {
		m.viewport.SetContent(m.theme.hint.Render("  No messages yet in " + m.activeLabel + ". Say hello!"))
		return
	}

	var b strings.Builder
	wrapStyle := lipgloss.NewStyle().Width(max(20, m.viewport.Width-2))
	selfName := ""
	if m.session != nil {
		selfName = m.session.Username
	}

	for i, msg := range msgs {
		if i > 0 {
			b.WriteByte('\n')
		}
		ts := m.theme.timestamp.Render(msg.CreatedAt.Local().Format("15:04"))
		userStyle := m.theme.otherUser
		if msg.SenderUsername == selfName {
			userStyle = m.theme.selfUser
		}
		line := fmt.Sprintf(" %s %s %s", ts, userStyle.Render(sanitizeTerminalText(msg.SenderUsername)+":"), sanitizeTerminalText(msg.Content))
		b.WriteString(wrapStyle.Render(line))
	}

	m.viewport.SetContent(b.String())
	if scrollBottom {
		m.viewport.GotoBottom()
	}
}

func sanitizeTerminalText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			b.WriteByte(' ')
		case r < 0x20 || r == 0x7f:
			// Drop ASCII control / ESC sequences from untrusted chat text.
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// View renders the active Login/Register or Chat screen.
func (m Model) View() string {
	if m.screen == screenAuth {
		return m.viewAuth()
	}
	return m.viewChat()
}

func (m Model) viewAuth() string {
	regTab := m.theme.tabInactive.Render("Create Account")
	loginTab := m.theme.tabActive.Render("[ Sign In ]")
	if m.authMode == modeRegister {
		regTab = m.theme.tabActive.Render("[ Create Account ]")
		loginTab = m.theme.tabInactive.Render("Sign In")
	}

	serverLine := ""
	if m.rest != nil {
		serverLine = m.theme.subtitle.Render("Server: " + m.rest.BaseURL())
	}

	var b strings.Builder
	b.WriteString(m.theme.title.Render("TERMIX " + Version + " — Global Chat & DMs"))
	b.WriteString("\n")
	if serverLine != "" {
		b.WriteString(serverLine + "\n")
	}
	b.WriteString("\n" + regTab + "  " + loginTab + "\n\n")
	b.WriteString("Username\n" + m.userInput.View() + "\n\n")
	b.WriteString("Password\n" + m.passInput.View() + "\n\n")

	if m.authBusy {
		b.WriteString(m.theme.badgeWarn.Render("Authenticating...") + "\n\n")
	} else if m.authErr != "" {
		b.WriteString(m.theme.errorText.Render("Error: "+m.authErr) + "\n\n")
	}

	b.WriteString(m.theme.hint.Render("Tab: next field  |  Enter: submit  |  Ctrl+T: switch mode  |  Esc: quit"))
	return lipgloss.Place(m.width, m.height, lipgloss.Center, lipgloss.Center, m.theme.box.Render(b.String()))
}

func (m Model) viewChat() string {
	username := "anon"
	if m.session != nil {
		username = m.session.Username
	}

	statusBadge := m.theme.badgeWarn.Render("○ " + m.statusText)
	if m.connected {
		statusBadge = m.theme.badgeOnline.Render("● " + m.statusText)
	}

	unreadSuffix := m.formatUnreadSummary()
	headerText := fmt.Sprintf(" TERMIX %s  |  %s  |  @%s  |  online: %d%s ", Version, m.activeLabel, username, m.onlineCount, unreadSuffix)
	headerBar := m.theme.header.Width(m.width).Render(headerText)

	divider := m.theme.divider.Render(strings.Repeat("─", max(10, m.width)))

	statusRow := " " + statusBadge
	if m.chatErr != "" {
		statusRow += "   " + m.theme.errorText.Render(m.chatErr)
	} else if m.infoText != "" {
		statusRow += "   " + m.theme.subtitle.Render(m.infoText)
	}

	composerRow := " > " + m.composer.View()
	helpRow := m.theme.hint.Render(" Enter: send  |  /dm <user>  |  /global  |  /dms  |  /logout  |  Esc: quit")

	return strings.Join([]string{
		headerBar,
		m.viewport.View(),
		divider,
		statusRow,
		composerRow,
		helpRow,
	}, "\n")
}

func (m Model) formatUnreadSummary() string {
	if len(m.unreadCounts) == 0 {
		return ""
	}
	var badges []string
	for convID, count := range m.unreadCounts {
		if count <= 0 || convID == m.activeConvID {
			continue
		}
		if convID == ws.GlobalChatID {
			badges = append(badges, fmt.Sprintf("Global(%d)", count))
			continue
		}
		if peer := m.dmPeers[convID]; peer != "" {
			badges = append(badges, fmt.Sprintf("@%s(%d)", peer, count))
		} else {
			badges = append(badges, fmt.Sprintf("DM(%d)", count))
		}
	}
	if len(badges) == 0 {
		return ""
	}
	slices.Sort(badges)
	return "  |  unread: " + strings.Join(badges, " ")
}

func (m Model) submitAuthCmd(username, password string) tea.Cmd {
	rest := m.rest
	store := m.store
	mode := m.authMode

	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		var (
			res api.AuthResponse
			err error
		)
		if mode == modeRegister {
			res, err = rest.Register(ctx, username, password)
		} else {
			res, err = rest.Login(ctx, username, password)
		}
		if err != nil {
			return authErrMsg{err: err}
		}

		expiresAt := time.Now().UTC().Add(time.Duration(res.ExpiresIn) * time.Second)
		sess := clientauth.Session{
			ServerURL:   rest.BaseURL(),
			UserID:      res.User.ID,
			Username:    res.User.Username,
			AccessToken: res.AccessToken,
			ExpiresAt:   expiresAt,
		}
		if store != nil {
			if err := store.Save(sess); err != nil {
				return authErrMsg{err: err}
			}
		}
		return authSuccessMsg{session: sess}
	}
}

func (m Model) startWSCmd(gen int, sess clientauth.Session) tea.Cmd {
	rest := m.rest
	factory := m.wsFactory

	return func() tea.Msg {
		baseURL := sess.ServerURL
		if rest != nil && rest.BaseURL() != "" {
			baseURL = rest.BaseURL()
		}

		fetch := func(ctx context.Context) ([]api.Message, error) {
			if rest == nil {
				return nil, nil
			}
			return rest.ListGlobalMessages(ctx, sess.AccessToken, defaultHistoryLimit)
		}

		client, err := factory(baseURL, sess.AccessToken, fetch)
		return wsReadyMsg{
			gen:    gen,
			client: client,
			err:    err,
		}
	}
}

func openDMCmd(gen int, rest RESTClient, wsClient WSClient, sess clientauth.Session, target string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		conv, err := rest.OpenDM(ctx, sess.AccessToken, target)
		if err != nil {
			return convSwitchedMsg{gen: gen, err: err}
		}
		msgs, err := rest.ListConversationMessages(ctx, sess.AccessToken, conv.ID, defaultHistoryLimit)
		if err != nil {
			return convSwitchedMsg{gen: gen, err: err}
		}
		if wsClient != nil {
			_ = wsClient.Subscribe(ctx, conv.ID)
		}
		return convSwitchedMsg{gen: gen, conv: conv, messages: msgs}
	}
}

func refreshDMHistoryCmd(gen int, rest RESTClient, wsClient WSClient, sess clientauth.Session, convID uuid.UUID) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		if wsClient != nil {
			_ = wsClient.Subscribe(ctx, convID)
		}
		msgs, err := rest.ListConversationMessages(ctx, sess.AccessToken, convID, defaultHistoryLimit)
		return dmHistoryRefreshMsg{gen: gen, convID: convID, messages: msgs, err: err}
	}
}

func listConversationsCmd(gen int, rest RESTClient, sess clientauth.Session) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		convs, err := rest.ListConversations(ctx, sess.AccessToken)
		return convListMsg{gen: gen, convs: convs, err: err}
	}
}

func waitWSEventCmd(gen int, client WSClient) tea.Cmd {
	return func() tea.Msg {
		if client == nil {
			return nil
		}
		ev, ok := <-client.Events()
		return wsEventMsg{gen: gen, ev: ev, ok: ok}
	}
}

func sendTextToCmd(client WSClient, convID uuid.UUID, text string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := client.SendTextTo(ctx, convID, text)
		return sendResultMsg{err: err}
	}
}

func friendlyErr(err error) string {
	var apiErr *api.APIError
	if errors.As(err, &apiErr) {
		return apiErr.Message
	}
	return err.Error()
}
