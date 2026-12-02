package tui

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/gausejakub/vimail/internal/cache"
	"github.com/gausejakub/vimail/internal/config"
	"github.com/gausejakub/vimail/internal/email"
	"github.com/gausejakub/vimail/internal/logging"
	vmcp "github.com/gausejakub/vimail/internal/mcp"
	"github.com/gausejakub/vimail/internal/theme"
	"github.com/gausejakub/vimail/internal/tui/components/compose"
	"github.com/gausejakub/vimail/internal/tui/components/help"
	"github.com/gausejakub/vimail/internal/tui/components/mailbox"
	"github.com/gausejakub/vimail/internal/tui/components/msglist"
	"github.com/gausejakub/vimail/internal/tui/components/preview"
	"github.com/gausejakub/vimail/internal/tui/components/status"
	"github.com/gausejakub/vimail/internal/tui/keys"
	"github.com/gausejakub/vimail/internal/tui/layout"
	"github.com/gausejakub/vimail/internal/tui/util"
	"github.com/gausejakub/vimail/internal/worker"
	"github.com/gausejakub/vimail/pkg/vimtea"
)

type Model struct {
	cfg          config.Config
	store        email.Store
	coordinator  *worker.Coordinator // nil when using mock data
	cacheVersion int64               // SQLite data_version last observed by this process

	width  int
	height int

	mode          keys.Mode
	focusedPane   layout.Pane
	showHelp      bool
	showProcesses bool
	showOps       bool
	showMCP       bool
	mcpInstances  []vmcp.Instance
	// mcpHTTP is the MCP server :mcp start runs inside this process.
	mcpHTTP   *vmcp.HTTPServer
	attPicker attachmentPicker
	layout    layout.SplitPaneLayout

	mailbox mailbox.Model
	msglist msglist.Model
	preview preview.Model
	status  status.Model
	compose compose.Model

	cmdInput  textinput.Model
	cmdActive bool

	syncPending   int             // number of accounts still syncing
	syncCompleted map[string]bool // completion deduplication for the active cycle

	// mailSeen is, per account and watched folder, the highest UID already
	// considered for a new-mail notification.
	mailSeen map[string]uint32
	// pendingMove holds the messages a ":move <folder>" started with m (one
	// message, or a visual selection) applies to; empty for a typed :move.
	pendingMove []email.Message
	contactsAt  time.Time // when the recipient-completion contacts were last loaded
}

// syncTickMsg triggers periodic sync refresh.
type syncTickMsg struct{}
type verifyTickMsg struct{}

// cacheVersionMsg reports SQLite's connection-local data version. A changed
// value means another process committed to the shared cache.
type cacheVersionMsg struct {
	version int64
	err     error
}

const cacheVersionPollInterval = 500 * time.Millisecond

type cacheVersionStore interface {
	DataVersion() (int64, error)
}

// showProcessesMsg opens the processes overlay.
type showProcessesMsg struct{}

// showOpsMsg opens the operation log overlay.
type showOpsMsg struct{}

// attachmentPicker is the state for the attachment selection overlay.
type attachmentPicker struct {
	visible     bool
	attachments []email.Attachment
	selected    []bool
	cursor      int
	account     string
	folder      string
	uid         uint32
}

// WithCoordinator sets the coordinator for real email connectivity.
func WithCoordinator(m Model, c *worker.Coordinator) Model {
	m.coordinator = c
	return m
}

func New(cfg config.Config, store email.Store) Model {
	theme.SetCurrent(cfg.Theme.Name)

	cmdInput := textinput.New()
	cmdInput.Prompt = ":"
	cmdInput.Placeholder = ""

	m := Model{
		cfg:           cfg,
		store:         store,
		mode:          keys.ModeNormal,
		focusedPane:   layout.PaneMsgList,
		layout:        layout.SplitPaneLayout{ShowPreview: cfg.General.PreviewPane},
		mailbox:       mailbox.New(store),
		msglist:       msglist.New(store).SetMotion(cfg.General.Motion).SetThreaded(cfg.General.Threads).Focus(),
		preview:       preview.New(),
		status:        status.New().SetMotion(cfg.General.Motion),
		compose:       compose.New(cfg.AI),
		cmdInput:      cmdInput,
		syncCompleted: make(map[string]bool),
		mailSeen:      make(map[string]uint32),
	}
	if store, ok := store.(cacheVersionStore); ok {
		m.cacheVersion, _ = store.DataVersion()
	}
	return m
}

func pollCacheVersion(store email.Store) tea.Cmd {
	versionStore, ok := store.(cacheVersionStore)
	if !ok {
		return nil
	}
	return tea.Tick(cacheVersionPollInterval, func(time.Time) tea.Msg {
		version, err := versionStore.DataVersion()
		return cacheVersionMsg{version: version, err: err}
	})
}

// verifyInterval returns the periodic verification interval. An invalid
// sync.verify_interval falls back to the default instead of silently
// disabling verification.
func (m Model) verifyInterval() time.Duration {
	interval, err := m.cfg.Sync.VerificationInterval()
	if err != nil {
		logging.Warn("verify", "invalid sync.verify_interval; using default 6h", logging.KV("value", m.cfg.Sync.VerifyInterval), logging.Err(err))
		return 6 * time.Hour
	}
	return interval
}

func (m Model) Init() tea.Cmd {
	var cmds []tea.Cmd
	cmds = append(cmds, pollCacheVersion(m.store))

	// Auto-select first message so preview isn't empty on launch.
	accts := m.store.Accounts()
	if len(accts) > 0 {
		msgs := m.store.MessagesFor(accts[0].Email, "Inbox")
		if len(msgs) > 0 {
			cmds = append(cmds, func() tea.Msg {
				return util.MessageSelectedMsg{Message: msgs[0]}
			})
		}
	}

	// Clean up old completed/failed ops (older than 7 days).
	if sqlStore, ok := m.store.(*cache.SQLiteStore); ok {
		sqlStore.CleanupOldOps(7 * 24 * time.Hour)
	}

	// An unencrypted account is easy to configure by accident and was only
	// reported in the log file; say so on screen at every start.
	for _, acct := range m.cfg.Accounts {
		if strings.EqualFold(acct.TLS, "none") {
			text := "WARN: " + acct.Email + " uses tls = \"none\" — password and mail are sent unencrypted"
			cmds = append(cmds, func() tea.Msg { return util.InfoMsg{Text: text, IsError: true} })
		}
	}

	// Trigger initial sync if coordinator is available.
	if m.coordinator != nil {
		cmds = append(cmds, func() tea.Msg {
			return util.SyncStartMsg{}
		})
		// Periodic timers are single self-rescheduling chains. Scheduling them
		// from account-completion events caused duplicate completions to grow an
		// exponential timer storm.
		cmds = append(cmds, tea.Tick(5*time.Minute, func(time.Time) tea.Msg {
			return syncTickMsg{}
		}))
		if interval := m.verifyInterval(); interval > 0 {
			cmds = append(cmds, tea.Tick(interval, func(time.Time) tea.Msg { return verifyTickMsg{} }))
		}
	}

	return tea.Batch(cmds...)
}

func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd

	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.layout.Resize(msg.Width, msg.Height, 1)
		m = m.resizePanes()
		m.status = m.status.SetWidth(msg.Width)

	case contactsLoadedMsg:
		m.compose = m.compose.SetContacts(msg.contacts)
		return m, nil

	case cacheVersionMsg:
		cmds = append(cmds, pollCacheVersion(m.store))
		if msg.err != nil || msg.version == m.cacheVersion {
			return m, tea.Batch(cmds...)
		}
		m.cacheVersion = msg.version
		cmds = append(cmds, m.newMailCmd()) // another process (the MCP server) may have synced
		m.mailbox = m.mailbox.Reload()
		account := m.msglist.CurrentAccount()
		folder := m.msglist.CurrentFolder()
		if account != "" && folder != "" {
			cmds = append(cmds, func() tea.Msg {
				return util.FolderRefreshMsg{Account: account, Folder: folder}
			})
		}
		return m, tea.Batch(cmds...)

	case util.FolderSelectedMsg:
		logging.Info("nav", "folder selected", logging.Acct(msg.Account), logging.Fld(msg.Folder))
		var cmd tea.Cmd
		m.msglist, cmd = m.msglist.Update(msg)
		cmds = append(cmds, cmd)
		m.status, cmd = m.status.Update(msg)
		cmds = append(cmds, cmd)
		m.preview = m.preview.ClearMessage()
		return m, tea.Batch(cmds...)

	case util.FolderRefreshMsg:
		var cmd tea.Cmd
		m.msglist, cmd = m.msglist.Update(msg)
		cmds = append(cmds, cmd)
		m.mailbox, cmd = m.mailbox.Update(msg)
		cmds = append(cmds, cmd)
		// Update preview for message now under cursor.
		if selected := m.msglist.SelectedMessage(); selected != nil {
			sel := *selected
			cmds = append(cmds, func() tea.Msg {
				return util.MessageSelectedMsg{Message: sel}
			})
		} else {
			m.preview = m.preview.ClearMessage()
		}
		return m, tea.Batch(cmds...)

	case util.MessageSelectedMsg:
		logging.Debug("nav", "message selected", logging.MsgUID(msg.Message.UID))
		var cmd tea.Cmd
		m.preview, cmd = m.preview.Update(msg)
		cmds = append(cmds, cmd)
		acct := m.mailbox.SelectedEmail()
		folder := m.msglist.CurrentFolder()
		// Lazy-fetch body if coordinator is available and body is empty or attachments not cached.
		needsFetch := msg.Message.Body == ""
		if !needsFetch {
			if sqlStore, ok := m.store.(*cache.SQLiteStore); ok {
				needsFetch = sqlStore.NeedsBodyRefetch(acct, folder, msg.Message.UID)
			}
		}
		if m.coordinator != nil && needsFetch && msg.Message.UID > 0 {
			cmds = append(cmds, m.coordinator.FetchBody(acct, folder, msg.Message.UID))
			var cmd tea.Cmd
			subject := email.SanitizeLine(msg.Message.Subject)
			if len([]rune(subject)) > 30 {
				subject = string([]rune(subject)[:30]) + "…"
			}
			m.status, cmd = m.status.Update(util.ProcessStartMsg{ID: "fetch-body", Label: fmt.Sprintf("⟳ %s/%s: %s", acct, folder, subject)})
			cmds = append(cmds, cmd)
		}
		// Mark as read when focused.
		if msg.Message.Unread {
			m.store.MarkRead(acct, folder, msg.Message.ID)
			m.msglist = m.msglist.MarkReadByID(msg.Message.ID)
			m.mailbox, _ = m.mailbox.Update(util.FolderRefreshMsg{Account: acct, Folder: folder})
			if m.coordinator != nil && msg.Message.UID > 0 {
				cmds = append(cmds, m.coordinator.MarkRead(acct, folder, msg.Message.UID))
			}
		}
		return m, tea.Batch(cmds...)

	case util.ComposeCloseMsg:
		m.compose = m.compose.Hide()
		m.mode = keys.ModeNormal
		cmds = append(cmds, func() tea.Msg {
			return keys.ModeChangedMsg{Mode: keys.ModeNormal}
		})
		return m, tea.Batch(cmds...)

	case util.ComposeSaveDraftMsg:
		logging.Info("draft", "saving draft")
		m.compose = m.compose.Hide()
		m.mode = keys.ModeNormal
		currentEmail := m.mailbox.SelectedEmail()
		d := msg.Draft
		if d.ID == "" {
			d.ID = m.store.NextDraftID()
		}
		d.Account = currentEmail
		d.Date = time.Now()
		if err := m.store.SaveDraft(currentEmail, d); err != nil {
			cmds = append(cmds, func() tea.Msg {
				return util.InfoMsg{Text: "Draft not saved: " + err.Error(), IsError: true}
			})
			return m, tea.Batch(cmds...)
		}
		// Upload to the server Drafts folder now when online; otherwise the
		// queued upload runs on the next sync.
		if m.coordinator != nil {
			cmds = append(cmds, m.coordinator.FlushDraftOps(currentEmail))
		}
		// Refresh msglist if currently viewing Drafts
		if m.msglist.CurrentFolder() == "Drafts" {
			cmds = append(cmds, func() tea.Msg {
				return util.FolderSelectedMsg{Account: currentEmail, Folder: "Drafts"}
			})
		}
		cmds = append(cmds, func() tea.Msg {
			return keys.ModeChangedMsg{Mode: keys.ModeNormal}
		})
		cmds = append(cmds, func() tea.Msg {
			return util.InfoMsg{Text: "Draft saved", IsError: false}
		})
		return m, tea.Batch(cmds...)

	case util.OpenDraftMsg:
		acct := m.mailbox.SelectedEmail()
		draft, ok := m.store.Draft(acct, msg.Message.ID)
		if !ok {
			cmds = append(cmds, func() tea.Msg {
				return util.InfoMsg{Text: "Draft no longer exists", IsError: true}
			})
			return m, tea.Batch(cmds...)
		}
		m.compose = m.compose.ShowDraft(draft).WithIdentities(m.identities(acct)).WithSignatures(m.signatureFor(acct)).WithPGP(m.pgpDefaults(acct)).SetSize(m.width, m.height)
		cmds = append(cmds, m.loadContactsCmd())
		if draft.ByAgent {
			// Recipients and text were set by an AI client, possibly from a
			// message it read: say so before the user sends it as their own.
			n := len(draft.To) + len(draft.Cc) + len(draft.Bcc)
			cmds = append(cmds, func() tea.Msg {
				return util.InfoMsg{Text: fmt.Sprintf("Written by an AI client (MCP): check all %d recipients, Cc and Bcc included, before sending", n)}
			})
		}
		m.mode = keys.ModeNormal
		cmds = append(cmds, func() tea.Msg {
			return keys.ModeChangedMsg{Mode: keys.ModeNormal}
		})
		return m, tea.Batch(cmds...)

	case util.ComposeSubmitMsg:
		logging.Info("send", "compose submitted")
		draftID := m.compose.DraftID()
		m.compose = m.compose.Hide()
		m.mode = keys.ModeNormal
		currentEmail := m.mailbox.SelectedEmail()
		// Remove draft if we were editing one (its server copy too).
		if draftID != "" {
			m.store.DeleteDraft(currentEmail, draftID)
		}
		recipients := email.JoinAddresses(append(append(append([]string(nil), msg.Draft.To...), msg.Draft.Cc...), msg.Draft.Bcc...))
		if m.coordinator != nil {
			// Real send via SMTP: every field the composer holds.
			req := worker.DraftSendRequest(msg.Draft, "")
			cmds = append(cmds, m.coordinator.SendAndArchive(currentEmail, req))
			if draftID != "" {
				cmds = append(cmds, m.coordinator.FlushDraftOps(currentEmail))
			}
			var cmd tea.Cmd
			m.status, cmd = m.status.Update(util.ProcessStartMsg{ID: "send", Label: fmt.Sprintf("↑ %s: sending to %s", currentEmail, email.SanitizeLine(recipients))})
			cmds = append(cmds, cmd)
		} else {
			// Mock send.
			m.mailbox = m.mailbox.SelectFolder(currentEmail, "Sent")
			cmds = append(cmds, func() tea.Msg {
				return util.FolderSelectedMsg{Account: currentEmail, Folder: "Sent"}
			})
			cmds = append(cmds, func() tea.Msg {
				return util.InfoMsg{Text: "Message sent (mock)", IsError: false}
			})
		}
		return m, tea.Batch(cmds...)

	case util.InfoMsg:
		var cmd tea.Cmd
		m.status, cmd = m.status.Update(msg)
		cmds = append(cmds, cmd)
		return m, tea.Batch(cmds...)

	case keys.ModeChangedMsg:
		m.mode = msg.Mode
		var cmd tea.Cmd
		m.status, cmd = m.status.Update(msg)
		cmds = append(cmds, cmd)
		return m, tea.Batch(cmds...)

	case util.SyncStartMsg:
		if m.syncPending > 0 {
			return m, func() tea.Msg {
				return util.InfoMsg{Text: "Sync already in progress"}
			}
		}
		logging.Info("sync", "initial sync starting", logging.KV("accounts", len(m.cfg.Accounts)))
		m.syncPending = len(m.cfg.Accounts)
		m.syncCompleted = make(map[string]bool, len(m.cfg.Accounts))
		for _, acct := range m.cfg.Accounts {
			m.syncCompleted[acct.Email] = false
			m.msglist = m.msglist.SetAccountSyncing(acct.Email, true)
			m.mailbox = m.mailbox.SetAccountSyncing(acct.Email, true)
			email := acct.Email
			var cmd tea.Cmd
			m.status, cmd = m.status.Update(util.ProcessStartMsg{
				ID:    "sync:" + email,
				Label: "⟳ " + email + " connecting…",
			})
			cmds = append(cmds, cmd)
		}
		if m.coordinator != nil && m.syncPending > 0 {
			cmds = append(cmds, m.coordinator.SyncAll())
		}
		return m, tea.Batch(cmds...)

	case worker.SyncProgressMsg:
		label := fmt.Sprintf("%s %s %d/%d %s", status.ProgressBar(msg.Done, msg.Total, 5), msg.Account, msg.Done, msg.Total, msg.Folder)
		if msg.Messages > 0 {
			label = fmt.Sprintf("⟳ %s %d/%d %s (%d msgs)", msg.Account, msg.Done, msg.Total, msg.Folder, msg.Messages)
		}
		var cmd tea.Cmd
		m.status, cmd = m.status.Update(util.ProcessStartMsg{
			ID:    "sync:" + msg.Account,
			Label: label,
		})
		cmds = append(cmds, cmd)
		return m, tea.Batch(cmds...)

	case worker.SyncAccountCompleteMsg:
		completed, expected := m.syncCompleted[msg.Account]
		if m.syncPending <= 0 || !expected || completed {
			logging.Debug("sync", "ignoring duplicate or stale account completion", logging.Acct(msg.Account), logging.KV("pending", m.syncPending))
			return m, nil
		}
		m.syncCompleted[msg.Account] = true
		cmds = append(cmds, m.newMailCmd())
		logging.Info("sync", "account sync complete (TUI)", logging.Acct(msg.Account), logging.Err(msg.Err), logging.KV("pending", m.syncPending-1))
		m.syncPending--
		m.mailbox = m.mailbox.SetAccountSyncing(msg.Account, false)
		m.msglist = m.msglist.SetAccountSyncing(msg.Account, false)
		var cmd tea.Cmd
		m.status, cmd = m.status.Update(util.ProcessEndMsg{ID: "sync:" + msg.Account})
		cmds = append(cmds, cmd)
		// Reload mailbox sidebar with newly discovered folders.
		m.mailbox = m.mailbox.Reload()
		// Refresh current view if it belongs to this account.
		currentAcct := m.msglist.CurrentAccount()
		currentFolder := m.msglist.CurrentFolder()
		if msg.Account == currentAcct {
			cmds = append(cmds, func() tea.Msg {
				return util.FolderRefreshMsg{Account: currentAcct, Folder: currentFolder}
			})
		}
		if msg.Err != nil {
			errText := msg.Err.Error()
			cmds = append(cmds, func() tea.Msg {
				return util.InfoMsg{Text: errText, IsError: true}
			})
		}
		// All accounts done?
		if m.syncPending == 0 {
			m.msglist = m.msglist.SetSyncing(false)
			var cmd tea.Cmd
			m.status, cmd = m.status.Update(util.SyncAllCompleteMsg{})
			cmds = append(cmds, cmd)
			cmds = append(cmds, func() tea.Msg {
				return util.InfoMsg{Text: "Sync complete", IsError: false}
			})
		}
		return m, tea.Batch(cmds...)

	case worker.SyncAccountLateCompleteMsg:
		cmds = append(cmds, m.newMailCmd())
		m.mailbox = m.mailbox.Reload()
		if msg.Account == m.msglist.CurrentAccount() {
			currentAcct, currentFolder := m.msglist.CurrentAccount(), m.msglist.CurrentFolder()
			cmds = append(cmds, func() tea.Msg {
				return util.FolderRefreshMsg{Account: currentAcct, Folder: currentFolder}
			})
		}
		text, isErr := msg.Account+": background sync finished", false
		if msg.Err != nil {
			text, isErr = msg.Err.Error(), true
		}
		cmds = append(cmds, func() tea.Msg { return util.InfoMsg{Text: text, IsError: isErr} })
		return m, tea.Batch(cmds...)

	case syncTickMsg:
		logging.Info("sync", "periodic sync tick")
		if m.coordinator != nil {
			cmds = append(cmds, tea.Tick(5*time.Minute, func(time.Time) tea.Msg {
				return syncTickMsg{}
			}))
			if m.syncPending == 0 {
				cmds = append(cmds, func() tea.Msg { return util.SyncStartMsg{} })
			} else {
				logging.Info("sync", "periodic sync skipped; sync already in progress", logging.KV("pending", m.syncPending))
			}
		}
		return m, tea.Batch(cmds...)

	case verifyTickMsg:
		if m.coordinator != nil {
			cmds = append(cmds, m.coordinator.VerifyAll(false))
			if interval := m.verifyInterval(); interval > 0 {
				cmds = append(cmds, tea.Tick(interval, func(time.Time) tea.Msg { return verifyTickMsg{} }))
			}
		}
		return m, tea.Batch(cmds...)

	case worker.VerifyResult:
		if msg.Err != nil {
			return m, func() tea.Msg { return util.InfoMsg{Text: "Verification failed: " + msg.Err.Error(), IsError: true} }
		}
		text := fmt.Sprintf("Verified %s: %d messages · %d stale removed · %d missing added · %d flags corrected · quick_check ok", msg.Folder, msg.Messages, msg.StaleRemoved, msg.MissingAdded, msg.FlagsCorrected)
		return m, func() tea.Msg { return util.InfoMsg{Text: text} }

	case worker.VerifyCompleteMsg:
		failed, stale, missing, flags := 0, 0, 0, 0
		for _, result := range msg.Results {
			if result.Err != nil {
				failed++
			}
			stale += result.StaleRemoved
			missing += result.MissingAdded
			flags += result.FlagsCorrected
		}
		if failed > 0 {
			return m, func() tea.Msg {
				return util.InfoMsg{Text: fmt.Sprintf("Verification finished with %d errors", failed), IsError: true}
			}
		}
		return m, func() tea.Msg {
			return util.InfoMsg{Text: fmt.Sprintf("Verification complete: %d stale removed · %d missing added · %d flags corrected", stale, missing, flags)}
		}

	case worker.SyncResult:
		cmds = append(cmds, m.newMailCmd())
		if msg.Err != nil {
			cmds = append(cmds, func() tea.Msg {
				return util.InfoMsg{Text: "Sync error: " + msg.Err.Error(), IsError: true}
			})
		}
		// Refresh if we're viewing this folder.
		if m.msglist.CurrentAccount() == msg.Account && m.msglist.CurrentFolder() == msg.Folder {
			cmds = append(cmds, func() tea.Msg {
				return util.FolderSelectedMsg{Account: msg.Account, Folder: msg.Folder}
			})
		}
		return m, tea.Batch(cmds...)

	case worker.FetchBodyResult:
		logging.Info("fetch", "body fetch result", logging.Acct(msg.Account), logging.Fld(msg.Folder), logging.MsgUID(msg.UID), logging.Err(msg.Err), logging.KV("body_len", len(msg.Body)), logging.KV("html_len", len(msg.HTMLBody)), logging.KV("attachments", len(msg.Attachments)))
		var cmd tea.Cmd
		m.status, cmd = m.status.Update(util.ProcessEndMsg{ID: "fetch-body"})
		cmds = append(cmds, cmd)
		if msg.Err == nil {
			bodyMsg := util.FetchBodyCompleteMsg{
				Account:     msg.Account,
				Folder:      msg.Folder,
				UID:         msg.UID,
				Body:        msg.Body,
				Security:    msg.Security,
				HTMLBody:    msg.HTMLBody,
				Attachments: msg.Attachments,
			}
			var cmd tea.Cmd
			m.preview, cmd = m.preview.Update(bodyMsg)
			cmds = append(cmds, cmd)
			// Also update the message list so reply has the body.
			m.msglist = m.msglist.UpdateBody(msg.UID, msg.Body, msg.HTMLBody, msg.Attachments)
		} else if errors.Is(msg.Err, worker.ErrFetchSuperseded) {
			// Fetch was skipped because user moved to another message — ignore silently.
			logging.Debug("fetch", "skipped stale fetch", logging.MsgUID(msg.UID))
		} else {
			errText := msg.Err.Error()
			isStaleUID := strings.Contains(errText, "not found in")
			if isStaleUID {
				// UID no longer exists on server — purge it from the cache
				// individually, but coalesce recovery so a burst of stale
				// UIDs triggers exactly one folder sync.
				if sqlStore, ok := m.store.(*cache.SQLiteStore); ok {
					sqlStore.DeleteMessageByUID(msg.Account, msg.Folder, msg.UID)
				}
				var syncCmd tea.Cmd
				if m.coordinator != nil {
					syncCmd = m.coordinator.SyncFolderIfIdle(msg.Account, msg.Folder)
				}
				if m.coordinator == nil || syncCmd != nil {
					// First stale UID for this folder: refresh the list once
					// and start one recovery sync. Later stale UIDs arriving
					// while it runs only purge the cache — the sync's own
					// SyncResult refreshes the view when it completes.
					cmds = append(cmds, func() tea.Msg {
						return util.FolderSelectedMsg{Account: msg.Account, Folder: msg.Folder}
					})
					if syncCmd != nil {
						cmds = append(cmds, syncCmd)
					}
					cmds = append(cmds, func() tea.Msg {
						return util.InfoMsg{Text: "Message moved/deleted on server — re-syncing…", IsError: false}
					})
				}
			} else {
				// Generic fetch error.
				errBody := util.FetchBodyCompleteMsg{
					Account: msg.Account,
					Folder:  msg.Folder,
					UID:     msg.UID,
					Body:    "(failed to load body)",
				}
				var cmd tea.Cmd
				m.preview, cmd = m.preview.Update(errBody)
				cmds = append(cmds, cmd)
				cmds = append(cmds, func() tea.Msg {
					return util.InfoMsg{Text: "Fetch body: " + errText, IsError: true}
				})
			}
		}
		return m, tea.Batch(cmds...)

	case util.SaveAttachmentsResultMsg:
		var cmd tea.Cmd
		m.status, cmd = m.status.Update(util.ProcessEndMsg{ID: "save-attachments"})
		cmds = append(cmds, cmd)
		if msg.Err != nil {
			cmds = append(cmds, func() tea.Msg {
				return util.InfoMsg{Text: "Save failed: " + msg.Err.Error(), IsError: true}
			})
		} else {
			dir := msg.Dir
			n := msg.Count
			warn := msg.Warning
			text := fmt.Sprintf("%d attachments saved to %s", n, dir)
			if warn != "" {
				text += " — " + warn
			}
			cmds = append(cmds, func() tea.Msg {
				return util.InfoMsg{Text: text, IsError: warn != ""}
			})
		}
		return m, tea.Batch(cmds...)

	case util.ExportResultMsg:
		var cmd tea.Cmd
		m.status, cmd = m.status.Update(util.ProcessEndMsg{ID: "export"})
		cmds = append(cmds, cmd)
		if msg.Err != nil {
			cmds = append(cmds, func() tea.Msg {
				return util.InfoMsg{Text: "Export failed: " + msg.Err.Error(), IsError: true}
			})
		} else {
			path := msg.Path
			n := msg.Count
			cmds = append(cmds, func() tea.Msg {
				return util.InfoMsg{Text: fmt.Sprintf("Exported %d message(s) to %s", n, path), IsError: false}
			})
		}
		return m, tea.Batch(cmds...)

	case worker.ExportProgressMsg:
		var cmd tea.Cmd
		m.status, cmd = m.status.Update(util.ProcessStartMsg{
			ID:    "export",
			Label: fmt.Sprintf("⇣ exporting %d/%d", msg.Done, msg.Total),
		})
		cmds = append(cmds, cmd)
		return m, tea.Batch(cmds...)

	case worker.SendResult:
		logging.Info("send", "send result", logging.Err(msg.Err))
		var cmd tea.Cmd
		m.status, cmd = m.status.Update(util.ProcessEndMsg{ID: "send"})
		cmds = append(cmds, cmd)
		if msg.Err != nil {
			cmds = append(cmds, func() tea.Msg {
				return util.InfoMsg{Text: "Send failed: " + msg.Err.Error(), IsError: true}
			})
		} else {
			cmds = append(cmds, func() tea.Msg {
				return util.InfoMsg{Text: "Message sent", IsError: false}
			})
			// Sync the Sent folder so the message appears.
			acctEmail := m.mailbox.SelectedEmail()
			if m.coordinator != nil && acctEmail != "" {
				cmds = append(cmds, m.coordinator.SyncFolder(acctEmail, "Sent"))
			}
		}
		return m, tea.Batch(cmds...)

	case util.DeleteRequestMsg:
		logging.Info("delete", "single delete requested", logging.Acct(msg.Account), logging.Fld(msg.Folder), logging.MsgUID(msg.Message.UID))
		acct := msg.Account
		folder := msg.Folder
		if folder == "Drafts" {
			m.store.DeleteDraft(acct, msg.Message.ID)
			cmds = append(cmds, func() tea.Msg {
				return util.InfoMsg{Text: "Draft deleted", IsError: false}
			})
		} else {
			m.store.DeleteMessage(acct, folder, msg.Message.ID)
			if m.coordinator != nil && msg.Message.UID > 0 {
				cmds = append(cmds, m.coordinator.DeleteMessage(acct, folder, msg.Message.UID))
				var cmd tea.Cmd
				m.status, cmd = m.status.Update(util.ProcessStartMsg{ID: "delete", Label: fmt.Sprintf("⊘ %s/%s: deleting…", acct, folder)})
				cmds = append(cmds, cmd)
			} else {
				cmds = append(cmds, func() tea.Msg {
					return util.InfoMsg{Text: "Message deleted", IsError: false}
				})
			}
		}
		cmds = append(cmds, func() tea.Msg {
			return util.FolderRefreshMsg{Account: acct, Folder: folder}
		})
		return m, tea.Batch(cmds...)

	case util.BatchDeleteRequestMsg:
		logging.Info("delete", "batch delete requested", logging.Acct(msg.Account), logging.Fld(msg.Folder), logging.KV("count", len(msg.Messages)), logging.KV("select_all", msg.SelectAll))
		acct := msg.Account
		folder := msg.Folder
		if folder == "Drafts" {
			for _, message := range msg.Messages {
				m.store.DeleteDraft(acct, message.ID)
			}
		} else {
			var ids []string
			var uids []uint32
			// If selection covers the entire folder, get all UIDs from cache.
			if msg.SelectAll {
				if cs, ok := m.store.(*cache.SQLiteStore); ok {
					uids = cs.AllUIDs(acct, folder)
					for _, uid := range uids {
						ids = append(ids, fmt.Sprintf("%d", uid))
					}
				}
			}
			if len(ids) == 0 {
				for _, message := range msg.Messages {
					ids = append(ids, message.ID)
					if message.UID > 0 {
						uids = append(uids, message.UID)
					}
				}
			}
			m.store.DeleteMessages(acct, folder, ids)
			if m.coordinator != nil && len(uids) > 0 {
				cmds = append(cmds, m.coordinator.DeleteMessages(acct, folder, uids))
			}
		}
		n := len(msg.Messages)
		if msg.SelectAll {
			n = m.msglist.TotalCount()
		}
		if folder == "Drafts" {
			cmds = append(cmds, func() tea.Msg {
				return util.InfoMsg{Text: fmt.Sprintf("%d drafts deleted", n), IsError: false}
			})
		} else if m.coordinator != nil {
			var cmd tea.Cmd
			m.status, cmd = m.status.Update(util.ProcessStartMsg{
				ID:    "delete",
				Label: fmt.Sprintf("⊘ %s/%s: deleting %d msgs", acct, folder, n),
			})
			cmds = append(cmds, cmd)
		} else {
			cmds = append(cmds, func() tea.Msg {
				return util.InfoMsg{Text: fmt.Sprintf("%d messages deleted", n), IsError: false}
			})
		}
		cmds = append(cmds, func() tea.Msg {
			return util.FolderRefreshMsg{Account: acct, Folder: folder}
		})
		return m, tea.Batch(cmds...)

	case util.BatchMarkReadRequestMsg:
		logging.Info("mark_read", "batch mark read requested", logging.Acct(msg.Account), logging.Fld(msg.Folder), logging.KV("count", len(msg.Messages)), logging.KV("select_all", msg.SelectAll))
		acct := msg.Account
		folder := msg.Folder
		n := 0
		if msg.SelectAll {
			if cs, ok := m.store.(*cache.SQLiteStore); ok {
				count, err := cs.MarkAllRead(acct, folder)
				if err != nil {
					logging.Error("mark_read", "mark all read cache update failed", logging.Acct(acct), logging.Fld(folder), logging.Err(err))
					return m, func() tea.Msg { return util.InfoMsg{Text: err.Error(), IsError: true} }
				}
				n = count
				if m.coordinator != nil {
					cmds = append(cmds, m.coordinator.MarkAllRead(acct, folder))
				}
			}
		} else {
			for _, message := range msg.Messages {
				if message.Unread {
					n++
					m.store.MarkRead(acct, folder, message.ID)
					if m.coordinator != nil && message.UID > 0 {
						cmds = append(cmds, m.coordinator.MarkRead(acct, folder, message.UID))
					}
				}
			}
		}
		// Reload message list + mailbox sidebar from the store.
		cmds = append(cmds, func() tea.Msg {
			return util.FolderRefreshMsg{Account: acct, Folder: folder}
		})
		cmds = append(cmds, func() tea.Msg {
			return util.InfoMsg{Text: fmt.Sprintf("%d messages marked as read", n), IsError: false}
		})
		return m, tea.Batch(cmds...)

	case util.RestoreRequestMsg:
		logging.Info("restore", "single restore requested", logging.Acct(msg.Account), logging.MsgUID(msg.Message.UID))
		acct := msg.Account
		if m.coordinator != nil && msg.Message.UID > 0 {
			cmds = append(cmds, m.coordinator.RestoreFromTrash(acct, []uint32{msg.Message.UID}, "Inbox"))
			var cmd tea.Cmd
			m.status, cmd = m.status.Update(util.ProcessStartMsg{ID: "restore", Label: fmt.Sprintf("↩ %s: restoring…", acct)})
			cmds = append(cmds, cmd)
		} else {
			cmds = append(cmds, func() tea.Msg {
				return util.InfoMsg{Text: "Message restored", IsError: false}
			})
		}
		return m, tea.Batch(cmds...)

	case util.BatchRestoreRequestMsg:
		logging.Info("restore", "batch restore requested", logging.Acct(msg.Account), logging.KV("count", len(msg.Messages)), logging.KV("select_all", msg.SelectAll))
		acct := msg.Account
		var uids []uint32
		if msg.SelectAll {
			if cs, ok := m.store.(*cache.SQLiteStore); ok {
				uids = cs.AllUIDs(acct, "Trash")
			}
		}
		if len(uids) == 0 {
			for _, message := range msg.Messages {
				if message.UID > 0 {
					uids = append(uids, message.UID)
				}
			}
		}
		n := len(msg.Messages)
		if msg.SelectAll {
			n = m.msglist.TotalCount()
		}
		if m.coordinator != nil && len(uids) > 0 {
			cmds = append(cmds, m.coordinator.RestoreFromTrash(acct, uids, "Inbox"))
			var cmd tea.Cmd
			m.status, cmd = m.status.Update(util.ProcessStartMsg{
				ID:    "restore",
				Label: fmt.Sprintf("↩ %s: restoring %d msgs", acct, n),
			})
			cmds = append(cmds, cmd)
		} else {
			cmds = append(cmds, func() tea.Msg {
				return util.InfoMsg{Text: fmt.Sprintf("%d messages restored", n), IsError: false}
			})
		}
		return m, tea.Batch(cmds...)

	case worker.RestoreResult:
		logging.Info("restore", "restore result", logging.Acct(msg.Account), logging.Fld(msg.DstFolder), logging.Err(msg.Err))
		var cmd tea.Cmd
		m.status, cmd = m.status.Update(util.ProcessEndMsg{ID: "restore"})
		cmds = append(cmds, cmd)
		if msg.Err != nil && msg.Delivered {
			warning := "Restored on server, but cache refresh failed: " + msg.Err.Error()
			cmds = append(cmds, func() tea.Msg {
				return util.InfoMsg{Text: warning, IsError: true}
			})
		} else if msg.Err != nil && msg.OpID > 0 {
			queued := "Restore queued for retry: " + msg.Err.Error()
			cmds = append(cmds, func() tea.Msg {
				return util.InfoMsg{Text: queued, IsError: false}
			})
		} else if msg.Err != nil {
			errText := "Restore failed: " + msg.Err.Error()
			cmds = append(cmds, func() tea.Msg {
				return util.InfoMsg{Text: errText, IsError: true}
			})
		} else {
			n := msg.Count
			dst := msg.DstFolder
			cmds = append(cmds, func() tea.Msg {
				return util.InfoMsg{Text: fmt.Sprintf("%d message(s) restored to %s", n, dst), IsError: false}
			})
		}
		acct := msg.Account
		if m.msglist.IsSearchActive() {
			cmds = append(cmds, m.executeSearch(m.msglist.SearchQuery()))
		} else {
			cmds = append(cmds, func() tea.Msg {
				return util.FolderRefreshMsg{Account: acct, Folder: "Trash"}
			})
		}
		return m, tea.Batch(cmds...)

	case worker.DeleteProgressMsg:
		var cmd tea.Cmd
		m.status, cmd = m.status.Update(util.ProcessStartMsg{
			ID:    "delete",
			Label: fmt.Sprintf("⊘ %s/%s: deleting %d/%d", msg.Account, msg.Folder, msg.Done, msg.Total),
		})
		cmds = append(cmds, cmd)
		return m, tea.Batch(cmds...)

	case worker.DeleteResult:
		logging.Info("delete", "delete result", logging.Acct(msg.Account), logging.Fld(msg.Folder), logging.Err(msg.Err))
		var cmd tea.Cmd
		m.status, cmd = m.status.Update(util.ProcessEndMsg{ID: "delete"})
		cmds = append(cmds, cmd)
		if msg.Err != nil {
			errText := "IMAP delete failed: " + msg.Err.Error()
			cmds = append(cmds, func() tea.Msg {
				return util.InfoMsg{Text: errText, IsError: true}
			})
		} else {
			cmds = append(cmds, func() tea.Msg {
				return util.InfoMsg{Text: "Deleted on server", IsError: false}
			})
		}
		return m, tea.Batch(cmds...)

	case util.DeleteFolderRequestMsg:
		logging.Info("delete_folder", "folder delete requested", logging.Acct(msg.Account), logging.Fld(msg.Folder))
		acct := msg.Account
		folder := msg.Folder
		if m.coordinator != nil {
			cmds = append(cmds, m.coordinator.DeleteFolder(acct, folder))
			var cmd tea.Cmd
			m.status, cmd = m.status.Update(util.ProcessStartMsg{
				ID:    "delfolder",
				Label: fmt.Sprintf("⊘ %s: deleting folder %s", acct, folder),
			})
			cmds = append(cmds, cmd)
		}
		return m, tea.Batch(cmds...)

	case util.DeleteFolderCompleteMsg:
		logging.Info("delete_folder", "folder delete result", logging.Acct(msg.Account), logging.Fld(msg.Folder), logging.Err(msg.Err))
		var cmd tea.Cmd
		m.status, cmd = m.status.Update(util.ProcessEndMsg{ID: "delfolder"})
		cmds = append(cmds, cmd)
		if msg.Err != nil {
			errText := "Delete folder failed: " + msg.Err.Error()
			cmds = append(cmds, func() tea.Msg {
				return util.InfoMsg{Text: errText, IsError: true}
			})
		} else {
			m.mailbox = m.mailbox.Reload()
			// Switch to Inbox if we were viewing the deleted folder.
			if m.msglist.CurrentFolder() == msg.Folder && m.msglist.CurrentAccount() == msg.Account {
				cmds = append(cmds, func() tea.Msg {
					return util.FolderSelectedMsg{Account: msg.Account, Folder: "Inbox"}
				})
			}
			folder := msg.Folder
			cmds = append(cmds, func() tea.Msg {
				return util.InfoMsg{Text: fmt.Sprintf("Folder %q deleted", folder), IsError: false}
			})
		}
		return m, tea.Batch(cmds...)

	case util.ConnectionStatusMsg:
		logging.Info("connect", "connection status changed", logging.Acct(msg.Account), logging.KV("connected", msg.Connected), logging.Err(msg.Err))
		var cmd tea.Cmd
		m.status, cmd = m.status.Update(msg)
		cmds = append(cmds, cmd)
		if msg.Err != nil {
			cmds = append(cmds, func() tea.Msg {
				return util.InfoMsg{Text: msg.Account + ": disconnected", IsError: true}
			})
		}
		return m, tea.Batch(cmds...)

	case showProcessesMsg:
		m.showProcesses = true
		return m, nil

	case showOpsMsg:
		m.showOps = true
		return m, nil

	case showMCPMsg:
		m.mcpInstances = msg.instances
		m.showMCP = true
		return m, nil

	case mcpStartedMsg:
		if msg.err != nil {
			return m, func() tea.Msg { return util.InfoMsg{Text: "MCP server: " + msg.err.Error(), IsError: true} }
		}
		m.mcpHTTP = msg.srv
		return m, listMCPCmd()

	case mcpStoppedMsg:
		m.mcpHTTP = nil
		m.showMCP = false
		text, isErr := "MCP server stopped", false
		if msg.err != nil {
			text, isErr = "MCP server: "+msg.err.Error(), true
		}
		return m, func() tea.Msg { return util.InfoMsg{Text: text, IsError: isErr} }

	case util.ToggleThreadsMsg:
		m.msglist = m.msglist.SetThreaded(!m.msglist.Threaded())
		text := "Conversations: off"
		if m.msglist.Threaded() {
			text = "Conversations: on (folders with up to 500 messages)"
		}
		cmds = append(cmds, m.msglist.SelectCurrentCmd(), func() tea.Msg { return util.InfoMsg{Text: text} })
		return m, tea.Batch(cmds...)

	case worker.InvitationReply:
		var cmd tea.Cmd
		m.status, cmd = m.status.Update(util.ProcessEndMsg{ID: "invite"})
		cmds = append(cmds, cmd)
		text, isErr := "", false
		if msg.Err != nil {
			text, isErr = "Invitation not answered: "+email.SanitizeLine(msg.Err.Error()), true
		} else {
			verb := map[string]string{email.PartAccepted: "Accepted", email.PartTentative: "Tentatively accepted", email.PartDeclined: "Declined"}[msg.Status]
			// Name where the answer went: the organizer is whoever the
			// invitation says, not necessarily the sender of the message.
			text = fmt.Sprintf("%s: %s. Answer sent to %s", verb, email.SanitizeLine(msg.Summary), email.SanitizeLine(msg.Organizer))
		}
		cmds = append(cmds, func() tea.Msg { return util.InfoMsg{Text: text, IsError: isErr} })
		return m, tea.Batch(cmds...)

	case util.SearchResultsMsg:
		logging.Info("search", "results received", logging.KV("count", len(msg.Results)))
		m.msglist = m.msglist.SetSearchResults(msg.Query, msg.Results)
		if len(msg.Results) > 0 {
			sel := msg.Results[0]
			cmds = append(cmds, func() tea.Msg {
				return util.MessageSelectedMsg{Message: sel}
			})
		} else {
			m.preview = m.preview.ClearMessage()
		}
		q := msg.Query
		n := len(msg.Results)
		// Say what was searched: the cache alone misses text in bodies that
		// were never downloaded.
		text, isErr := fmt.Sprintf("Search %q: %d results in the cache (:ss %s also asks the server)", q, n, q), false
		if msg.Server != "" {
			text = fmt.Sprintf("Search %q: %d results (cache and the %s server)", q, n, msg.Server)
			if msg.ServerError != nil {
				text, isErr = fmt.Sprintf("Search %q: %d results; server search incomplete: %s", q, n, email.SanitizeLine(msg.ServerError.Error())), true
			}
		}
		cmds = append(cmds, func() tea.Msg {
			return util.InfoMsg{Text: text, IsError: isErr}
		})
		return m, tea.Batch(cmds...)

	case tea.KeyMsg:
		// Bubble Tea may group adjacent printable characters from one terminal
		// read into a single KeyMsg (for example, typing "5j" quickly). Replay
		// those runes through the full dispatcher so Vim sequences see the same
		// input regardless of how the terminal chunks it. Bracketed paste must
		// remain atomic so pasted text can never trigger normal-mode commands.
		if msg.Type == tea.KeyRunes && len(msg.Runes) > 1 && !msg.Paste {
			for _, r := range msg.Runes {
				single := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}, Alt: msg.Alt}
				updated, cmd := m.Update(single)
				m = updated.(Model)
				cmds = append(cmds, cmd)
			}
			return m, tea.Sequence(cmds...)
		}

		// Compose overlay eats all keys when visible
		if m.compose.Visible() {
			var cmd tea.Cmd
			m.compose, cmd = m.compose.Update(msg)
			cmds = append(cmds, cmd)
			return m, tea.Batch(cmds...)
		}

		// Help overlay
		if m.showHelp {
			if msg.String() == "?" || msg.String() == "esc" {
				m.showHelp = false
			}
			return m, nil
		}

		// Attachment picker overlay
		if m.attPicker.visible {
			return m.handleAttachmentPickerKey(msg)
		}

		// Processes overlay
		if m.showProcesses {
			if msg.String() == "esc" || msg.String() == "q" {
				m.showProcesses = false
			}
			return m, nil
		}

		// MCP overlay
		if m.showMCP {
			if msg.String() == "esc" || msg.String() == "q" {
				m.showMCP = false
			}
			return m, nil
		}

		// Ops log overlay
		if m.showOps {
			if msg.String() == "esc" || msg.String() == "q" {
				m.showOps = false
			}
			return m, nil
		}

		// Vim reader in the preview pane takes every key until closed.
		if m.preview.Reading() {
			var cmd tea.Cmd
			m.preview, cmd = m.preview.ReaderUpdate(msg)
			return m, cmd
		}

		// Command mode
		if m.cmdActive {
			return m.handleCommandKey(msg)
		}

		// Visual mode
		if m.mode == keys.ModeVisual {
			return m.handleVisualKey(msg)
		}

		// Normal mode
		return m.handleNormalKey(msg)
	}

	// Yanks in the Vim reader go to the system clipboard.
	if y, ok := msg.(vimtea.YankMsg); ok {
		return m, copyToClipboard(y.Text)
	}
	// Non-key messages (e.g. cursor blink) to the Vim reader.
	if m.preview.Reading() {
		var cmd tea.Cmd
		m.preview, cmd = m.preview.ReaderUpdate(msg)
		cmds = append(cmds, cmd)
	}

	// Forward non-key messages to compose when visible (e.g. cursor blink)
	if m.compose.Visible() {
		var cmd tea.Cmd
		m.compose, cmd = m.compose.Update(msg)
		cmds = append(cmds, cmd)
	}

	// Forward to msglist (e.g. async folder load results)
	var cmd tea.Cmd
	m.msglist, cmd = m.msglist.Update(msg)
	cmds = append(cmds, cmd)

	// Pass through other messages to status bar
	m.status, cmd = m.status.Update(msg)
	cmds = append(cmds, cmd)

	return m, tea.Batch(cmds...)
}

func (m Model) handleNormalKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd

	// In the preview pane, a Vim reading key (v, V, /, w, y, …) opens the
	// reader and is applied right away, so it is not mistaken for the
	// message-list visual mode or the global search.
	if m.focusedPane == layout.PanePreview && m.preview.HasMessage() && preview.OpensReader(msg.String()) {
		var start, cmd tea.Cmd
		m.preview, start = m.preview.StartReading()
		if k := msg.String(); k == "v" || k == "V" {
			// The cursor was not visible before: let the user place it first
			// instead of anchoring a selection at an arbitrary point.
			return m, tea.Batch(start, func() tea.Msg {
				return util.InfoMsg{Text: "Vim reader: move to the start, then " + k + " to select"}
			})
		}
		m.preview, cmd = m.preview.ReaderUpdate(msg)
		return m, tea.Batch(start, cmd)
	}

	switch {
	case key.Matches(msg, keys.Normal.Quit):
		return m, tea.Quit

	case key.Matches(msg, keys.Normal.Help):
		m.showHelp = true

	case key.Matches(msg, keys.Normal.Escape):
		if m.msglist.IsSearchActive() {
			var cmd tea.Cmd
			m.msglist, cmd = m.msglist.ClearSearch()
			cmds = append(cmds, cmd)
			cmds = append(cmds, func() tea.Msg {
				return util.InfoMsg{Text: "Search cleared", IsError: false}
			})
		}

	case key.Matches(msg, keys.Normal.Search):
		m.cmdActive = true
		m.cmdInput.Prompt = "/"
		m.cmdInput.SetValue("")
		m.cmdInput.Focus()
		m.mode = keys.ModeCommand
		cmds = append(cmds, func() tea.Msg {
			return keys.ModeChangedMsg{Mode: keys.ModeCommand}
		})

	case key.Matches(msg, keys.Normal.Command):
		m.cmdActive = true
		m.cmdInput.Prompt = ":"
		m.cmdInput.SetValue("")
		m.cmdInput.Focus()
		m.mode = keys.ModeCommand
		cmds = append(cmds, func() tea.Msg {
			return keys.ModeChangedMsg{Mode: keys.ModeCommand}
		})

	case key.Matches(msg, keys.Normal.Archive):
		if sel := m.msglist.SelectedMessage(); sel != nil {
			cmds = append(cmds, m.archiveCmd([]email.Message{*sel}))
		}

	case key.Matches(msg, keys.Normal.Move):
		if sel := m.msglist.SelectedMessage(); sel != nil {
			m.pendingMove = []email.Message{*sel}
			m = m.openMovePrompt()
			cmds = append(cmds, func() tea.Msg {
				return keys.ModeChangedMsg{Mode: keys.ModeCommand}
			})
		}

	case key.Matches(msg, keys.Normal.Compose):
		m.compose = m.compose.Show().WithMarkdownDefault(m.markdownDefault(m.mailbox.SelectedEmail())).WithIdentities(m.identities(m.mailbox.SelectedEmail())).WithSignatures(m.signatureFor(m.mailbox.SelectedEmail())).WithPGP(m.pgpDefaults(m.mailbox.SelectedEmail())).SetSize(m.width, m.height)
		cmds = append(cmds, m.loadContactsCmd())
		m.mode = keys.ModeInsert
		cmds = append(cmds, func() tea.Msg {
			return keys.ModeChangedMsg{Mode: keys.ModeInsert}
		})
		cmds = append(cmds, textinput.Blink)

	case key.Matches(msg, keys.Normal.Reply), key.Matches(msg, keys.Normal.ReplyAll), key.Matches(msg, keys.Normal.Forward):
		if selected := m.msglist.SelectedMessage(); selected != nil && m.msglist.CurrentFolder() != "Drafts" {
			acct := m.mailbox.SelectedEmail()
			orig := *selected
			if orig.Folder == "" {
				orig.Folder = m.msglist.CurrentFolder()
			}
			var d email.Draft
			if key.Matches(msg, keys.Normal.Forward) {
				d = m.forwardDraft(acct, orig)
			} else {
				d = m.replyDraft(acct, orig, key.Matches(msg, keys.Normal.ReplyAll))
			}
			m.compose = m.compose.ShowReply(d).WithMarkdownDefault(m.markdownDefault(acct)).WithIdentities(m.identities(acct)).WithSignatures(m.signatureFor(acct)).WithPGP(m.pgpDefaults(acct)).SetSize(m.width, m.height)
			cmds = append(cmds, m.loadContactsCmd())
			m.mode = keys.ModeNormal
			cmds = append(cmds, func() tea.Msg {
				return keys.ModeChangedMsg{Mode: keys.ModeNormal}
			})
		}

	case key.Matches(msg, keys.Normal.Enter):
		if m.focusedPane == layout.PanePreview {
			var cmd tea.Cmd
			m.preview, cmd = m.preview.StartReading()
			cmds = append(cmds, cmd)
			return m, tea.Batch(cmds...)
		}
		if m.focusedPane == layout.PaneMsgList {
			if selected := m.msglist.SelectedMessage(); selected != nil {
				if m.msglist.CurrentFolder() == "Drafts" {
					draft := *selected
					cmds = append(cmds, func() tea.Msg {
						return util.OpenDraftMsg{Message: draft}
					})
					return m, tea.Batch(cmds...)
				}
				// A loaded message opens in the Vim reader; an empty body is
				// re-fetched instead (the old Enter behavior).
				if selected.Body != "" || selected.HTMLBody != "" || m.preview.HasBody() {
					if m.layout.ShowPreview {
						m = m.blurAll()
						m.focusedPane = layout.PanePreview
						m.preview = m.preview.Focus()
						var cmd tea.Cmd
						m.preview, cmd = m.preview.StartReading()
						cmds = append(cmds, cmd)
						return m, tea.Batch(cmds...)
					}
				}
				// Force re-fetch body for non-draft messages.
				if m.coordinator != nil && selected.UID > 0 {
					acct := m.mailbox.SelectedEmail()
					folder := m.msglist.CurrentFolder()
					if selected.Account != "" {
						acct = selected.Account
					}
					if selected.Folder != "" {
						folder = selected.Folder
						if idx := strings.Index(folder, " +"); idx > 0 {
							folder = folder[:idx]
						}
					}
					uid := selected.UID
					subject := email.SanitizeLine(selected.Subject)
					if len([]rune(subject)) > 30 {
						subject = string([]rune(subject)[:30]) + "…"
					}
					// Clear preview to show loading state.
					m.preview = m.preview.ClearMessage()
					sel := *selected
					cmds = append(cmds, func() tea.Msg {
						return util.MessageSelectedMsg{Message: sel}
					})
					cmds = append(cmds, m.coordinator.FetchBody(acct, folder, uid))
					var cmd tea.Cmd
					m.status, cmd = m.status.Update(util.ProcessStartMsg{ID: "fetch-body", Label: fmt.Sprintf("⟳ refetch: %s", subject)})
					cmds = append(cmds, cmd)
					cmds = append(cmds, func() tea.Msg {
						return util.InfoMsg{Text: "Re-fetching body…", IsError: false}
					})
				}
			}
		}

	case key.Matches(msg, keys.Normal.Visual):
		if m.focusedPane == layout.PaneMsgList {
			m.msglist = m.msglist.EnterVisual()
			m.mode = keys.ModeVisual
			cmds = append(cmds, func() tea.Msg {
				return keys.ModeChangedMsg{Mode: keys.ModeVisual}
			})
		}

	case key.Matches(msg, keys.Normal.NextPane):
		m = m.cycleFocus(1)

	case key.Matches(msg, keys.Normal.PrevPane):
		m = m.cycleFocus(-1)

	default:
		// h/l at app level for pane switching
		k := msg.String()
		if k == "l" || k == "right" {
			m = m.cycleFocus(1)
		} else if k == "h" || k == "left" {
			m = m.cycleFocus(-1)
		} else if k == "o" {
			// Open in browser works from any pane
			var cmd tea.Cmd
			m.preview, cmd = m.preview.HandleKey(k)
			cmds = append(cmds, cmd)
		} else if k == "E" {
			// Export current message to ZIP
			if sel := m.msglist.SelectedMessage(); sel != nil {
				if m.coordinator != nil {
					acct := m.mailbox.SelectedEmail()
					folder := m.msglist.CurrentFolder()
					if sel.Account != "" {
						acct = sel.Account
					}
					if sel.Folder != "" {
						folder = sel.Folder
					}
					subject := email.SanitizeLine(sel.Subject)
					if len([]rune(subject)) > 30 {
						subject = string([]rune(subject)[:30]) + "…"
					}
					var cmd tea.Cmd
					m.status, cmd = m.status.Update(util.ProcessStartMsg{
						ID:    "export",
						Label: fmt.Sprintf("⇣ exporting: %s", subject),
					})
					cmds = append(cmds, cmd)
					cmds = append(cmds, m.coordinator.ExportMessages(acct, folder, []email.Message{*sel}))
				} else {
					cmds = append(cmds, func() tea.Msg {
						return util.InfoMsg{Text: "Export requires a live connection", IsError: true}
					})
				}
			}
		} else if k == "f" {
			if sel := m.msglist.SelectedMessage(); sel != nil && sel.UID > 0 {
				acct, folder, flagged := m.mailbox.SelectedEmail(), m.msglist.CurrentFolder(), !sel.Flagged
				m.store.SetFlagged(acct, folder, sel.ID, flagged)
				if m.coordinator != nil {
					cmds = append(cmds, m.coordinator.SetFlaggedMessages(acct, folder, []uint32{sel.UID}, flagged))
				}
				cmds = append(cmds, func() tea.Msg { return util.FolderRefreshMsg{Account: acct, Folder: folder} })
			}
		} else if k == "U" {
			if sel := m.msglist.SelectedMessage(); sel != nil && sel.UID > 0 {
				acct, folder := m.mailbox.SelectedEmail(), m.msglist.CurrentFolder()
				m.store.MarkUnread(acct, folder, sel.ID)
				if m.coordinator != nil {
					cmds = append(cmds, m.coordinator.MarkUnreadMessages(acct, folder, []uint32{sel.UID}))
				}
				cmds = append(cmds, func() tea.Msg { return util.FolderRefreshMsg{Account: acct, Folder: folder} })
			}
		} else if k == "u" {
			// Restore from Trash (works in Trash folder or search results from Trash)
			if sel := m.msglist.SelectedMessage(); sel != nil {
				primaryFolder := sel.Folder
				if idx := strings.Index(primaryFolder, " +"); idx > 0 {
					primaryFolder = primaryFolder[:idx]
				}
				inTrash := m.msglist.CurrentFolder() == "Trash" || primaryFolder == "Trash"
				if inTrash {
					acct := m.mailbox.SelectedEmail()
					if sel.Account != "" {
						acct = sel.Account // use account from search results
					}
					msg := *sel
					cmds = append(cmds, func() tea.Msg {
						return util.RestoreRequestMsg{
							Account: acct,
							Message: msg,
						}
					})
				} else {
					cmds = append(cmds, func() tea.Msg {
						return util.InfoMsg{Text: "Restore only works in Trash", IsError: true}
					})
				}
			}
		} else if k == "S" {
			// Save attachments for current message
			if sel := m.msglist.SelectedMessage(); sel != nil && len(sel.Attachments) > 0 {
				acct := m.mailbox.SelectedEmail()
				folder := m.msglist.CurrentFolder()
				if m.coordinator != nil {
					if len(sel.Attachments) == 1 {
						// Single attachment — save directly.
						var cmd tea.Cmd
						m.status, cmd = m.status.Update(util.ProcessStartMsg{
							ID:    "save-attachments",
							Label: fmt.Sprintf("⇣ %s/%s: saving %s", acct, folder, email.SanitizeLine(sel.Attachments[0].Filename)),
						})
						cmds = append(cmds, cmd)
						cmds = append(cmds, m.coordinator.SaveAttachments(acct, folder, sel.UID, sel.Attachments))
					} else {
						// Multiple — show picker.
						selected := make([]bool, len(sel.Attachments))
						m.attPicker = attachmentPicker{
							visible:     true,
							attachments: sel.Attachments,
							selected:    selected,
							cursor:      0,
							account:     acct,
							folder:      folder,
							uid:         sel.UID,
						}
					}
				}
			} else {
				cmds = append(cmds, func() tea.Msg {
					return util.InfoMsg{Text: "No attachments", IsError: false}
				})
			}
		} else {
			// Forward to focused pane
			var cmd tea.Cmd
			switch m.focusedPane {
			case layout.PaneMailbox:
				m.mailbox, cmd = m.mailbox.HandleKey(k)
			case layout.PaneMsgList:
				m.msglist, cmd = m.msglist.HandleKey(k)
			case layout.PanePreview:
				m.preview, cmd = m.preview.HandleKey(k)
			}
			cmds = append(cmds, cmd)
		}
	}

	return m, tea.Batch(cmds...)
}

func (m Model) handleVisualKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd
	k := msg.String()

	switch k {
	case "d":
		selected := m.msglist.SelectedMessages()
		selectAll := m.msglist.VisualCoversAll()
		lo, _ := m.msglist.VisualRange()
		m.msglist = m.msglist.ExitVisual()
		m.msglist = m.msglist.SetCursor(lo)
		m.mode = keys.ModeNormal
		cmds = append(cmds, func() tea.Msg {
			return keys.ModeChangedMsg{Mode: keys.ModeNormal}
		})
		if len(selected) > 0 {
			acct := m.msglist.CurrentAccount()
			folder := m.msglist.CurrentFolder()
			cmds = append(cmds, func() tea.Msg {
				return util.BatchDeleteRequestMsg{
					Account:   acct,
					Folder:    folder,
					Messages:  selected,
					SelectAll: selectAll,
				}
			})
		}

	case "r":
		selected := m.msglist.SelectedMessages()
		selectAll := m.msglist.VisualCoversAll()
		lo, hi := m.msglist.VisualRange()
		m.msglist = m.msglist.MarkReadRange(lo, hi)
		m.msglist = m.msglist.ExitVisual()
		m.mode = keys.ModeNormal
		cmds = append(cmds, func() tea.Msg {
			return keys.ModeChangedMsg{Mode: keys.ModeNormal}
		})
		if len(selected) > 0 {
			acct := m.msglist.CurrentAccount()
			folder := m.msglist.CurrentFolder()
			cmds = append(cmds, func() tea.Msg {
				return util.BatchMarkReadRequestMsg{
					Account:   acct,
					Folder:    folder,
					Messages:  selected,
					SelectAll: selectAll,
				}
			})
		}

	case "E":
		// Export selected messages to ZIP.
		selected := m.msglist.SelectedMessages()
		m.msglist = m.msglist.ExitVisual()
		m.mode = keys.ModeNormal
		cmds = append(cmds, func() tea.Msg {
			return keys.ModeChangedMsg{Mode: keys.ModeNormal}
		})
		if len(selected) > 0 && m.coordinator != nil {
			acct := m.msglist.CurrentAccount()
			folder := m.msglist.CurrentFolder()
			// Use first message's account/folder for search results context.
			if selected[0].Account != "" {
				acct = selected[0].Account
			}
			if selected[0].Folder != "" {
				folder = selected[0].Folder
			}
			var cmd tea.Cmd
			m.status, cmd = m.status.Update(util.ProcessStartMsg{
				ID:    "export",
				Label: fmt.Sprintf("⇣ exporting %d messages", len(selected)),
			})
			cmds = append(cmds, cmd)
			cmds = append(cmds, m.coordinator.ExportMessages(acct, folder, selected))
		}

	case "u":
		// Restore from Trash in visual mode.
		selected := m.msglist.SelectedMessages()
		// Check if we're in Trash or if selected messages are from Trash (search results).
		inTrash := m.msglist.CurrentFolder() == "Trash"
		selFolder := ""
		if len(selected) > 0 {
			selFolder = selected[0].Folder
			if idx := strings.Index(selFolder, " +"); idx > 0 {
				selFolder = selFolder[:idx]
			}
		}
		if !inTrash && selFolder == "Trash" {
			inTrash = true
		}
		if inTrash {
			selectAll := m.msglist.VisualCoversAll()
			lo, _ := m.msglist.VisualRange()
			m.msglist = m.msglist.ExitVisual()
			m.msglist = m.msglist.SetCursor(lo)
			m.mode = keys.ModeNormal
			cmds = append(cmds, func() tea.Msg {
				return keys.ModeChangedMsg{Mode: keys.ModeNormal}
			})
			if len(selected) > 0 {
				acct := m.msglist.CurrentAccount()
				if selected[0].Account != "" {
					acct = selected[0].Account
				}
				cmds = append(cmds, func() tea.Msg {
					return util.BatchRestoreRequestMsg{
						Account:   acct,
						Messages:  selected,
						SelectAll: selectAll,
					}
				})
			}
		}

	case "A", "m":
		selected := m.msglist.SelectedMessages()
		lo, _ := m.msglist.VisualRange()
		m.msglist = m.msglist.ExitVisual()
		m.msglist = m.msglist.SetCursor(lo)
		m.mode = keys.ModeNormal
		if len(selected) == 0 {
			cmds = append(cmds, func() tea.Msg { return keys.ModeChangedMsg{Mode: keys.ModeNormal} })
			break
		}
		if k == "A" {
			cmds = append(cmds, func() tea.Msg { return keys.ModeChangedMsg{Mode: keys.ModeNormal} })
			cmds = append(cmds, m.archiveCmd(selected))
			break
		}
		// Move: ask for the folder, keeping the selection for the command.
		m.pendingMove = selected
		m = m.openMovePrompt()
		cmds = append(cmds, func() tea.Msg { return keys.ModeChangedMsg{Mode: keys.ModeCommand} })

	case "esc", "v", "V":
		m.msglist = m.msglist.ExitVisual()
		m.mode = keys.ModeNormal
		cmds = append(cmds, func() tea.Msg {
			return keys.ModeChangedMsg{Mode: keys.ModeNormal}
		})

	default:
		// Forward movement keys to msglist (j, k, G, gg, etc.)
		var cmd tea.Cmd
		m.msglist, cmd = m.msglist.HandleKey(k)
		cmds = append(cmds, cmd)
	}

	return m, tea.Batch(cmds...)
}

func (m Model) handleCommandKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd

	switch {
	case key.Matches(msg, keys.Command.Cancel):
		m.cmdActive = false
		m.pendingMove = nil
		m.cmdInput.Blur()
		m.cmdInput.Prompt = ":"
		m.mode = keys.ModeNormal
		cmds = append(cmds, func() tea.Msg {
			return keys.ModeChangedMsg{Mode: keys.ModeNormal}
		})

	case key.Matches(msg, keys.Command.Submit):
		var cmd tea.Cmd
		if m.cmdInput.Prompt == "/" {
			cmd = m.executeSearch(m.cmdInput.Value())
		} else {
			cmd = m.executeCommand(m.cmdInput.Value())
		}
		m.cmdActive = false
		m.pendingMove = nil // the command captured it
		m.cmdInput.Blur()
		m.cmdInput.Prompt = ":"
		m.mode = keys.ModeNormal
		cmds = append(cmds, func() tea.Msg {
			return keys.ModeChangedMsg{Mode: keys.ModeNormal}
		})
		if cmd != nil {
			cmds = append(cmds, cmd)
		}

	default:
		var cmd tea.Cmd
		m.cmdInput, cmd = m.cmdInput.Update(msg)
		cmds = append(cmds, cmd)
	}

	return m, tea.Batch(cmds...)
}

func (m Model) executeCommand(input string) tea.Cmd {
	parts := strings.Fields(input)
	if len(parts) == 0 {
		return nil
	}
	logging.Info("command", "executing command", logging.KV("cmd", parts[0]))

	switch parts[0] {
	case "quit", "q":
		return tea.Quit

	case "theme":
		if len(parts) < 2 {
			return func() tea.Msg {
				return util.InfoMsg{Text: "Usage: :theme <name>", IsError: true}
			}
		}
		name := parts[1]
		theme.SetCurrent(name)
		return func() tea.Msg {
			return util.InfoMsg{Text: "Theme: " + name, IsError: false}
		}

	case "sync":
		if m.coordinator != nil {
			return func() tea.Msg { return util.SyncStartMsg{} }
		}
		return func() tea.Msg {
			return util.InfoMsg{Text: "Sync not available (using mock data)", IsError: false}
		}

	case "search", "s":
		if len(parts) < 2 {
			return func() tea.Msg {
				return util.InfoMsg{Text: "Usage: :search <query>", IsError: true}
			}
		}
		query := strings.Join(parts[1:], " ")
		return m.executeSearch(query)

	case "search-server", "ss":
		if len(parts) < 2 {
			return func() tea.Msg {
				return util.InfoMsg{Text: "Usage: :search-server <query>", IsError: true}
			}
		}
		return m.executeServerSearch(strings.Join(parts[1:], " "))

	case "threads":
		return func() tea.Msg { return util.ToggleThreadsMsg{} }

	case "accept", "tentative", "decline", "accept!", "tentative!", "decline!":
		// With "!" the answer is sent even when the invitation names an
		// organizer who is not the sender of the message.
		anyOrganizer := strings.HasSuffix(parts[0], "!")
		status := map[string]string{"accept": email.PartAccepted, "tentative": email.PartTentative, "decline": email.PartDeclined}[strings.TrimSuffix(parts[0], "!")]
		sel := m.msglist.SelectedMessage()
		if sel == nil || sel.UID == 0 {
			return func() tea.Msg {
				return util.InfoMsg{Text: "Select the message with the invitation first", IsError: true}
			}
		}
		if m.coordinator == nil {
			return func() tea.Msg { return util.InfoMsg{Text: "Answering needs a configured account", IsError: true} }
		}
		acct, folder := m.mailbox.SelectedEmail(), m.msglist.CurrentFolder()
		if sel.Account != "" {
			acct = sel.Account
		}
		if sel.Folder != "" { // search results name their own folder ("Inbox +2")
			folder = sel.Folder
			if i := strings.Index(folder, " +"); i > 0 {
				folder = folder[:i]
			}
		}
		return tea.Batch(
			func() tea.Msg { return util.ProcessStartMsg{ID: "invite", Label: "↑ answering the invitation"} },
			m.coordinator.RespondToInvitation(acct, folder, sel.UID, status, anyOrganizer),
		)

	case "processes", "ps":
		return func() tea.Msg { return showProcessesMsg{} }

	case "ops", "operations", "queue":
		return func() tea.Msg { return showOpsMsg{} }

	case "mcp":
		return m.mcpCommand(parts[1:])

	case "verify":
		if m.coordinator == nil {
			return func() tea.Msg { return util.InfoMsg{Text: "Verification requires a configured account", IsError: true} }
		}
		full := len(parts) > 1 && parts[1] == "full"
		if full {
			return m.coordinator.VerifyAll(true)
		}
		folder := m.msglist.CurrentFolder()
		if len(parts) > 1 {
			folder = strings.Join(parts[1:], " ")
		}
		return m.coordinator.VerifyFolder(m.mailbox.SelectedEmail(), folder, false)

	case "move":
		if len(parts) < 2 {
			return func() tea.Msg { return util.InfoMsg{Text: "Usage: :move <folder>", IsError: true} }
		}
		// Started with m (one message or a visual selection), or typed: the
		// selected message.
		msgs := m.pendingMove
		if len(msgs) == 0 {
			if sel := m.msglist.SelectedMessage(); sel != nil {
				msgs = []email.Message{*sel}
			}
		}
		if len(msgs) == 0 {
			return func() tea.Msg { return util.InfoMsg{Text: "No message selected", IsError: true} }
		}
		return m.moveCmd(msgs, strings.Join(parts[1:], " "))

	default:
		return func() tea.Msg {
			return util.InfoMsg{Text: "Unknown command: " + parts[0], IsError: true}
		}
	}
}

func (m Model) executeSearch(query string) tea.Cmd {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil
	}
	logging.Info("search", "executing search")
	store := m.store
	// Search across all accounts (empty string = global).
	return func() tea.Msg {
		results := store.SearchMessages("", query, 200)
		return util.SearchResultsMsg{
			Query:   query,
			Results: results,
		}
	}
}

func (m Model) cycleFocus(dir int) Model {
	m = m.blurAll()

	maxPane := 2
	if !m.layout.ShowPreview {
		maxPane = 1
	}

	next := (int(m.focusedPane) + dir + maxPane + 1) % (maxPane + 1)
	m.focusedPane = layout.Pane(next)

	switch m.focusedPane {
	case layout.PaneMailbox:
		m.mailbox = m.mailbox.Focus()
	case layout.PaneMsgList:
		m.msglist = m.msglist.Focus()
	case layout.PanePreview:
		m.preview = m.preview.Focus()
	}
	return m
}

func (m Model) blurAll() Model {
	m.mailbox = m.mailbox.Blur()
	m.msglist = m.msglist.Blur()
	m.preview = m.preview.Blur()
	return m
}

func (m Model) resizePanes() Model {
	ml := m.layout
	// Components get inner dimensions (minus 2 for border on each axis)
	m.mailbox = m.mailbox.SetSize(max(0, ml.MailboxWidth-2), max(0, ml.PaneHeight-2))
	m.msglist = m.msglist.SetSize(max(0, ml.MsgListWidth-2), max(0, ml.PaneHeight-2))
	if ml.ShowPreview {
		m.preview = m.preview.SetSize(max(0, ml.PreviewWidth-2), max(0, ml.PaneHeight-2))
	}
	m.compose = m.compose.SetSize(m.width, m.height)
	return m
}

func (m Model) View() string {
	// Render panes inside containers
	mailboxView := layout.Container{
		Width:   m.layout.MailboxWidth,
		Height:  m.layout.PaneHeight,
		Focused: m.focusedPane == layout.PaneMailbox,
		Border:  layout.BorderRounded,
	}.Render(m.mailbox.View())

	msglistView := layout.Container{
		Width:   m.layout.MsgListWidth,
		Height:  m.layout.PaneHeight,
		Focused: m.focusedPane == layout.PaneMsgList,
		Border:  layout.BorderRounded,
	}.Render(m.msglist.View())

	var previewView string
	if m.layout.ShowPreview {
		previewView = layout.Container{
			Width:   m.layout.PreviewWidth,
			Height:  m.layout.PaneHeight,
			Focused: m.focusedPane == layout.PanePreview,
			Border:  layout.BorderRounded,
		}.Render(m.preview.View())
	}

	panes := m.layout.Compose(mailboxView, msglistView, previewView)

	// Status bar or command input
	var bottomBar string
	if m.cmdActive {
		bottomBar = m.cmdInput.View()
	} else {
		bottomBar = m.status.View()
	}

	screen := panes + "\n" + bottomBar

	// Overlays
	if m.showHelp {
		helpView := help.View(m.width)
		screen = layout.PlaceOverlayCentered(helpView, screen, m.width, m.height)
	}

	if m.showProcesses {
		screen = layout.PlaceOverlayCentered(m.processesView(), screen, m.width, m.height)
	}

	if m.showOps {
		screen = layout.PlaceOverlayCentered(m.opsView(), screen, m.width, m.height)
	}

	if m.showMCP {
		screen = layout.PlaceOverlayCentered(m.mcpView(), screen, m.width, m.height)
	}

	if m.attPicker.visible {
		screen = layout.PlaceOverlayCentered(m.attachmentPickerView(), screen, m.width, m.height)
	}

	if m.compose.Visible() {
		composeView := m.compose.View()
		screen = layout.PlaceOverlayCentered(composeView, screen, m.width, m.height)
	}

	return util.PlainKeycaps(screen)
}

func (m Model) processesView() string {
	t := theme.Current()

	title := lipgloss.NewStyle().
		Foreground(t.Primary()).
		Bold(true).
		Render("  Running Processes")

	var rows []string
	rows = append(rows, title)
	rows = append(rows, "")

	procs := m.status.Processes()
	if len(procs) == 0 {
		rows = append(rows, lipgloss.NewStyle().
			Foreground(t.TextMuted()).
			Render("  No active processes"))
	} else {
		for _, label := range procs {
			rows = append(rows, lipgloss.NewStyle().
				Foreground(t.Info()).
				Render("  "+label))
		}
	}

	rows = append(rows, "")
	rows = append(rows, lipgloss.NewStyle().
		Foreground(t.TextMuted()).
		Render("  Press Esc or q to close"))

	content := strings.Join(rows, "\n")

	// Size to content: find widest row + padding (4) + border (2).
	contentWidth := lipgloss.Width(content)
	w := contentWidth + 6
	if w < 30 {
		w = 30
	}
	if m.width > 0 && w > m.width-4 {
		w = m.width - 4
	}

	return lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(t.BorderFocused()).
		Padding(1, 2).
		Width(w).
		Render(content)
}

func (m Model) opsView() string {
	t := theme.Current()

	title := lipgloss.NewStyle().
		Foreground(t.Primary()).
		Bold(true).
		Render("  Operation Queue")

	var rows []string
	rows = append(rows, title)
	rows = append(rows, "")

	var ops []cache.QueuedOp
	if sqlStore, ok := m.store.(*cache.SQLiteStore); ok {
		ops = sqlStore.RecentOps(20)
	}

	if len(ops) == 0 {
		rows = append(rows, lipgloss.NewStyle().
			Foreground(t.TextMuted()).
			Render("  No operations"))
	} else {
		for _, op := range ops {
			icon := "  "
			var color lipgloss.Color
			switch op.Status {
			case cache.OpPending:
				icon = "◯"
				color = t.TextMuted()
			case cache.OpRunning:
				icon = "◐"
				color = t.Info()
			case cache.OpCompleted:
				icon = "✓"
				color = t.Success()
			case cache.OpFailed:
				icon = "✗"
				color = t.Error()
			}

			desc := opDescription(op)
			age := formatAge(op.CreatedAt)
			line := fmt.Sprintf("  %s %s  %s", icon, desc, age)
			if op.Error != "" {
				errText := op.Error
				if len(errText) > 40 {
					errText = errText[:40] + "…"
				}
				line += "\n      " + errText
			}
			rows = append(rows, lipgloss.NewStyle().Foreground(color).Render(line))
		}
	}

	rows = append(rows, "")
	rows = append(rows, lipgloss.NewStyle().
		Foreground(t.TextMuted()).
		Render("  Press Esc or q to close"))

	content := strings.Join(rows, "\n")

	contentWidth := lipgloss.Width(content)
	w := contentWidth + 6
	if w < 40 {
		w = 40
	}
	maxW := m.width - 4
	if maxW < 40 {
		maxW = 40
	}
	if w > maxW {
		w = maxW
	}

	return lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(t.BorderFocused()).
		Padding(1, 2).
		Width(w).
		Render(content)
}

func opDescription(op cache.QueuedOp) string {
	switch op.Type {
	case cache.OpDelete:
		var p cache.DeletePayload
		json.Unmarshal(op.Payload, &p)
		return fmt.Sprintf("delete %d msgs  %s/%s", len(p.UIDs), op.Account, op.Folder)
	case cache.OpSend:
		var p cache.SendPayload
		json.Unmarshal(op.Payload, &p)
		subj := p.Subject
		if len([]rune(subj)) > 25 {
			subj = string([]rune(subj)[:25]) + "…"
		}
		return fmt.Sprintf("send to %s: %s", p.To, subj)
	case cache.OpMarkRead:
		var p cache.MarkReadPayload
		json.Unmarshal(op.Payload, &p)
		if p.All {
			return fmt.Sprintf("mark all read  %s/%s", op.Account, op.Folder)
		}
		return fmt.Sprintf("mark read %d msgs  %s/%s", len(p.UIDs), op.Account, op.Folder)
	case cache.OpRestore:
		var p cache.RestorePayload
		json.Unmarshal(op.Payload, &p)
		return fmt.Sprintf("restore %d msgs  %s/Trash → %s", len(p.UIDs), op.Account, p.Destination)
	case cache.OpMarkUnread:
		var p cache.MarkUnreadPayload
		_ = json.Unmarshal(op.Payload, &p)
		return fmt.Sprintf("mark unread %d msgs  %s/%s", len(p.UIDs), op.Account, op.Folder)
	case cache.OpFlag:
		var p cache.FlagPayload
		_ = json.Unmarshal(op.Payload, &p)
		action := "unflag"
		if p.Flagged {
			action = "flag"
		}
		return fmt.Sprintf("%s %d msgs  %s/%s", action, len(p.UIDs), op.Account, op.Folder)
	case cache.OpMove:
		var p cache.MovePayload
		_ = json.Unmarshal(op.Payload, &p)
		return fmt.Sprintf("move %d msgs  %s/%s → %s", len(p.UIDs), op.Account, op.Folder, p.Destination)
	case cache.OpVerify:
		var p worker.VerifyResult
		_ = json.Unmarshal(op.Payload, &p)
		return fmt.Sprintf("verified %s: %d msgs · %d stale · %d missing · %d flags", op.Folder, p.Messages, p.StaleRemoved, p.MissingAdded, p.FlagsCorrected)
	default:
		return string(op.Type)
	}
}

func (m Model) handleAttachmentPickerKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd
	k := msg.String()

	switch k {
	case "esc", "q":
		m.attPicker.visible = false

	case "j", "down":
		if m.attPicker.cursor < len(m.attPicker.attachments)-1 {
			m.attPicker.cursor++
		}

	case "k", "up":
		if m.attPicker.cursor > 0 {
			m.attPicker.cursor--
		}

	case " ":
		// Toggle selection
		m.attPicker.selected[m.attPicker.cursor] = !m.attPicker.selected[m.attPicker.cursor]
		// Move down after toggle
		if m.attPicker.cursor < len(m.attPicker.attachments)-1 {
			m.attPicker.cursor++
		}

	case "a":
		// Select all / deselect all
		allSelected := true
		for _, s := range m.attPicker.selected {
			if !s {
				allSelected = false
				break
			}
		}
		for i := range m.attPicker.selected {
			m.attPicker.selected[i] = !allSelected
		}

	case "enter":
		// Save selected attachments
		var chosen []email.Attachment
		for i, att := range m.attPicker.attachments {
			if m.attPicker.selected[i] {
				chosen = append(chosen, att)
			}
		}
		if len(chosen) == 0 {
			cmds = append(cmds, func() tea.Msg {
				return util.InfoMsg{Text: "No attachments selected", IsError: false}
			})
		} else if m.coordinator != nil {
			var cmd tea.Cmd
			m.status, cmd = m.status.Update(util.ProcessStartMsg{
				ID:    "save-attachments",
				Label: fmt.Sprintf("⇣ %s/%s: saving %d attachments", m.attPicker.account, m.attPicker.folder, len(chosen)),
			})
			cmds = append(cmds, cmd)
			cmds = append(cmds, m.coordinator.SaveAttachments(
				m.attPicker.account, m.attPicker.folder, m.attPicker.uid, chosen))
		}
		m.attPicker.visible = false
	}

	return m, tea.Batch(cmds...)
}

func (m Model) attachmentPickerView() string {
	t := theme.Current()

	title := lipgloss.NewStyle().
		Foreground(t.Primary()).
		Bold(true).
		Render("  Save Attachments")

	var rows []string
	rows = append(rows, title)
	rows = append(rows, "")

	for i, att := range m.attPicker.attachments {
		check := "[ ]"
		if m.attPicker.selected[i] {
			check = "[x]"
		}
		cursor := "  "
		color := t.Text()
		if i == m.attPicker.cursor {
			cursor = "> "
			color = t.Primary()
		}

		size := formatSize(att.Size)
		line := fmt.Sprintf("%s%s %s  %s", cursor, check, email.SanitizeLine(att.Filename), size)
		rows = append(rows, lipgloss.NewStyle().Foreground(color).Render(line))
	}

	rows = append(rows, "")
	rows = append(rows, lipgloss.NewStyle().
		Foreground(t.TextMuted()).
		Render("  Space: toggle  a: all  Enter: save  Esc: cancel"))

	content := strings.Join(rows, "\n")

	contentWidth := lipgloss.Width(content)
	w := contentWidth + 6
	if w < 40 {
		w = 40
	}
	maxW := m.width - 4
	if maxW < 40 {
		maxW = 40
	}
	if w > maxW {
		w = maxW
	}

	return lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(t.BorderFocused()).
		Padding(1, 2).
		Width(w).
		Render(content)
}

func formatSize(bytes int) string {
	switch {
	case bytes >= 1024*1024:
		return fmt.Sprintf("%.1f MB", float64(bytes)/(1024*1024))
	case bytes >= 1024:
		return fmt.Sprintf("%.1f KB", float64(bytes)/1024)
	default:
		return fmt.Sprintf("%d B", bytes)
	}
}

func formatAge(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}

// replyAddress extracts the address to reply to from a From value. The
// display name is attacker-controlled and may itself contain "<victim@corp>"
// to redirect the reply, so the address is the LAST angle-bracket group, as
// in RFC 5322 ("display name" <addr-spec>).
func replyAddress(from string) string {
	from = email.SanitizeLine(from)
	if addr, err := mail.ParseAddress(from); err == nil {
		return addr.Address
	}
	if end := strings.LastIndex(from, ">"); end > 0 {
		if start := strings.LastIndex(from[:end], "<"); start >= 0 {
			return strings.TrimSpace(from[start+1 : end])
		}
	}
	return strings.TrimSpace(from)
}

// identities returns the From addresses an account may send as (primary
// first).
func (m Model) identities(acct string) []string {
	if a, ok := m.cfg.Account(acct); ok {
		return a.SenderAddresses()
	}
	return []string{acct}
}

// ownAddresses is every address of the user, for reply-all exclusion.
func (m Model) ownAddresses() email.AddressSet {
	own := email.NewAddressSet(m.cfg.OwnAddresses()...)
	for _, a := range m.store.Accounts() {
		own[strings.ToLower(a.Email)] = true
	}
	return own
}

// replyDraft prepares a reply (or reply-all) to orig with the same rules the
// MCP save_draft tool uses: recipients from Reply-To/From (plus To/Cc for
// reply-all, without the user's own addresses), In-Reply-To/References for
// threading, and the identity the original was addressed to as From.
func (m Model) replyDraft(acct string, orig email.Message, all bool) email.Draft {
	to, cc := email.ReplyRecipients(orig, all, m.replyingAs(acct))
	d := email.Draft{
		Account:    acct,
		From:       email.PickIdentity(orig, m.identities(acct)),
		To:         to,
		Cc:         cc,
		Subject:    email.ReplySubject(orig.Subject),
		InReplyTo:  orig.MessageID,
		References: email.ReplyReferences(orig),
		Source:     &email.DraftSource{Kind: email.SourceReply, Folder: orig.Folder, UID: orig.UID, MessageID: orig.MessageID},
	}
	// The body goes into the editor verbatim; QuoteReply sanitizes it.
	if orig.Body != "" {
		d.Body = "\n\n" + email.QuoteReply(orig)
	}
	return d
}

// forwardDraft prepares a forward of orig. Its attachments are fetched now
// (without marking it read), so the composer shows exactly what will be
// sent. The fetch blocks the UI briefly; without a connection the forward
// opens without them and the log says so.
func (m Model) forwardDraft(acct string, orig email.Message) email.Draft {
	d := email.Draft{
		Account: acct,
		From:    email.PickIdentity(orig, m.identities(acct)),
		Subject: email.ForwardSubject(orig.Subject),
		Body:    "\n\n" + email.ForwardBody(orig),
		Source:  &email.DraftSource{Kind: email.SourceForward, Folder: orig.Folder, UID: orig.UID, MessageID: orig.MessageID},
	}
	if len(orig.Attachments) > 0 && m.coordinator != nil {
		if atts, err := m.coordinator.SourceAttachments(acct, orig.Folder, orig.UID); err == nil {
			d.Attachments = atts
		} else {
			logging.Warn("compose", "forward without attachments", logging.Acct(acct), logging.Err(err))
		}
	}
	return d
}

// executeServerSearch searches the cache (all accounts) and, for the
// selected account, the mail server, which also covers bodies that were
// never downloaded.
func (m Model) executeServerSearch(query string) tea.Cmd {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil
	}
	if m.coordinator == nil {
		return func() tea.Msg { return util.InfoMsg{Text: "Server search needs a configured account", IsError: true} }
	}
	store, coord, acct := m.store, m.coordinator, m.mailbox.SelectedEmail()
	search := func() tea.Msg {
		res := coord.SearchServerNow(acct, query, 200)
		return util.SearchResultsMsg{
			Query:       query,
			Results:     email.MergeSearchResults(store.SearchMessages("", query, 200), res.Messages),
			Server:      acct,
			ServerError: errors.Join(res.Errors...),
		}
	}
	return tea.Batch(
		func() tea.Msg {
			return util.ProcessStartMsg{ID: "search", Label: "⌕ searching " + acct + " on the server"}
		},
		tea.Sequence(search, func() tea.Msg { return util.ProcessEndMsg{ID: "search"} }),
	)
}

// openMovePrompt opens the command line with "move " typed in, so the user
// only enters the folder.
func (m Model) openMovePrompt() Model {
	m.cmdActive = true
	m.cmdInput.Prompt = ":"
	m.cmdInput.SetValue("move ")
	m.cmdInput.CursorEnd()
	m.cmdInput.Focus()
	m.mode = keys.ModeCommand
	return m
}

// moveTargets groups messages by the account and folder they live in.
// Search results carry their own account and folder; everything else is in
// the folder being shown. Local drafts (no UID) cannot be moved.
type moveGroup struct {
	account, folder string
	uids            []uint32
}

func (m Model) moveTargets(msgs []email.Message) []moveGroup {
	var groups []moveGroup
	index := map[string]int{}
	for _, msg := range msgs {
		if msg.UID == 0 {
			continue
		}
		acct, folder := m.msglist.CurrentAccount(), m.msglist.CurrentFolder()
		if acct == "" {
			acct = m.mailbox.SelectedEmail()
		}
		if msg.Account != "" {
			acct = msg.Account
		}
		if msg.Folder != "" {
			folder = msg.Folder
			if i := strings.Index(folder, " +"); i > 0 { // "Inbox +2" in search results
				folder = folder[:i]
			}
		}
		key := acct + "\x00" + folder
		i, ok := index[key]
		if !ok {
			i = len(groups)
			index[key] = i
			groups = append(groups, moveGroup{account: acct, folder: folder})
		}
		groups[i].uids = append(groups[i].uids, msg.UID)
	}
	return groups
}

// archiveCmd archives messages and reports the outcome.
func (m Model) archiveCmd(msgs []email.Message) tea.Cmd {
	return m.relocateCmd(msgs, "", "archived")
}

// moveCmd moves messages to a folder of their account.
func (m Model) moveCmd(msgs []email.Message, destination string) tea.Cmd {
	return m.relocateCmd(msgs, destination, "moved to "+email.SanitizeLine(destination))
}

// relocateCmd moves (destination set) or archives (destination empty) the
// messages through the operation queue, then refreshes the list and reports
// how many were handled, or the first error.
func (m Model) relocateCmd(msgs []email.Message, destination, done string) tea.Cmd {
	if m.coordinator == nil {
		return func() tea.Msg { return util.InfoMsg{Text: "Needs a configured account", IsError: true} }
	}
	groups := m.moveTargets(msgs)
	if len(groups) == 0 {
		return func() tea.Msg { return util.InfoMsg{Text: "Nothing to move here", IsError: true} }
	}
	coord, store := m.coordinator, m.store
	refreshAcct, refreshFolder := m.msglist.CurrentAccount(), m.msglist.CurrentFolder()
	if refreshAcct == "" {
		refreshAcct = m.mailbox.SelectedEmail()
	}
	work := func() tea.Msg {
		count := 0
		var firstErr error
		for _, g := range groups {
			var res worker.OperationResult
			if destination == "" {
				res = coord.ArchiveMessagesNow(g.account, g.folder, g.uids)
			} else if dest, ok := matchFolder(store.FoldersFor(g.account), destination); !ok {
				res.Err = fmt.Errorf("no folder %q in %s", email.SanitizeLine(destination), g.account)
			} else if dest == g.folder {
				res.Err = fmt.Errorf("already in %s", dest)
			} else if dest == "Drafts" || g.folder == "Drafts" {
				res.Err = fmt.Errorf("drafts cannot be moved")
			} else {
				res = coord.MoveMessagesNow(g.account, g.folder, dest, g.uids)
			}
			// A queued move (offline) has updated the cache and will be
			// delivered later: that is a success for the user.
			if res.Err != nil && res.OpID == 0 {
				if firstErr == nil {
					firstErr = res.Err
				}
				continue
			}
			count += len(g.uids)
		}
		if firstErr != nil && count == 0 {
			return util.InfoMsg{Text: firstErr.Error(), IsError: true}
		}
		text := fmt.Sprintf("%d %s", count, done)
		if count == 1 {
			text = "Message " + done
		}
		if firstErr != nil {
			return util.InfoMsg{Text: text + "; " + firstErr.Error(), IsError: true}
		}
		return util.InfoMsg{Text: text}
	}
	return tea.Sequence(work, func() tea.Msg { return util.FolderRefreshMsg{Account: refreshAcct, Folder: refreshFolder} })
}

// matchFolder finds a folder by name, ignoring case, or by a unique prefix,
// so ":move arch" reaches Archive.
func matchFolder(folders []email.Folder, name string) (string, bool) {
	name = strings.TrimSpace(name)
	var prefix []string
	for _, f := range folders {
		if strings.EqualFold(f.Name, name) {
			return f.Name, true
		}
		if name != "" && strings.HasPrefix(strings.ToLower(f.Name), strings.ToLower(name)) {
			prefix = append(prefix, f.Name)
		}
	}
	if len(prefix) == 1 {
		return prefix[0], true
	}
	return "", false
}

// contactsLoadedMsg carries the correspondents for recipient completion.
type contactsLoadedMsg struct{ contacts []email.Contact }

// contactsMaxAge is how long a loaded contact list is reused.
const contactsMaxAge = 5 * time.Minute

// loadContactsCmd reads the contacts from the cache in the background when
// the composer opens, at most once per contactsMaxAge. The composer keeps
// the previous list until the new one arrives.
func (m *Model) loadContactsCmd() tea.Cmd {
	if !m.contactsAt.IsZero() && time.Since(m.contactsAt) < contactsMaxAge {
		return nil
	}
	m.contactsAt = time.Now()
	store, own := m.store, m.cfg.OwnAddresses()
	return func() tea.Msg { return contactsLoadedMsg{contacts: store.Contacts(own)} }
}

// replyingAs is the set of addresses of the account a reply is written
// from: its own address and its identities. Only these are left out of a
// reply's recipients. The user's other accounts are ordinary correspondents
// here: a message from jakub@gause.cz answered in the Gmail account goes
// back to jakub@gause.cz.
func (m Model) replyingAs(acct string) email.AddressSet {
	own := email.NewAddressSet(m.identities(acct)...)
	own[strings.ToLower(acct)] = true
	return own
}

// signatureFor returns the signature lookup of an account, for the composer.
func (m Model) signatureFor(acct string) func(from string) string {
	a, ok := m.cfg.Account(acct)
	if !ok {
		return nil
	}
	return func(from string) string {
		if strings.TrimSpace(from) == "" {
			from = a.Email
		}
		return a.SignatureFor(from)
	}
}

// markdownDefault reports whether new messages of an account are Markdown.
func (m Model) markdownDefault(acct string) bool {
	a, ok := m.cfg.Account(acct)
	return ok && a.Markdown
}

// pgpDefaults returns an account's OpenPGP defaults and the check the
// composer runs before sending. The check is nil when OpenPGP is off.
func (m Model) pgpDefaults(acct string) (sign, encrypt bool, check func(email.Draft) error) {
	if m.coordinator == nil || m.coordinator.PGP() == nil {
		return false, false, nil
	}
	client := m.coordinator.PGP()
	a, _ := m.cfg.Account(acct)
	return a.PGPSign, a.PGPEncrypt, func(d email.Draft) error {
		from := d.From
		if from == "" {
			from = acct
		}
		self, ok := email.SingleAddress(from)
		if !ok {
			return fmt.Errorf("no sender address to sign or encrypt with")
		}
		if d.Sign {
			if err := client.HasSecretKey(self); err != nil {
				return err
			}
		}
		if d.Encrypt {
			addrs := []string{self}
			for _, list := range [][]string{d.To, d.Cc, d.Bcc} {
				for _, entry := range list {
					if a, ok := email.SingleAddress(entry); ok {
						addrs = append(addrs, a)
					}
				}
			}
			return client.CanEncryptTo(addrs)
		}
		return nil
	}
}
