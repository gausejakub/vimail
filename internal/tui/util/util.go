package util

import (
	"regexp"
	"strings"
	"time"

	"github.com/gausejakub/vimail/internal/email"
)

type MotionTickMsg struct{ Now time.Time }

// InfoMsg is displayed in the status bar with an optional error flag.
type InfoMsg struct {
	Text    string
	IsError bool
}

// ThemeChangedMsg triggers a theme switch.
type ThemeChangedMsg struct {
	Name string
}

// SyncStatusMsg updates the sync indicator in the status bar.
type SyncStatusMsg struct {
	LastSyncAgo string
}

// FolderSelectedMsg is emitted when a folder is selected in the mailbox pane.
type FolderSelectedMsg struct {
	Account string
	Folder  string
}

// MessageSelectedMsg is emitted when a message is selected in the message list.
type MessageSelectedMsg struct {
	Message email.Message
}

// ComposeSubmitMsg is emitted when the compose overlay submits. Draft holds
// every field (identity, cc, bcc, threading headers, source, attachments).
type ComposeSubmitMsg struct {
	Draft email.Draft
}

// ComposeCloseMsg is emitted when the compose overlay should close without saving.
type ComposeCloseMsg struct{}

// ComposeSaveDraftMsg is emitted when compose closes and should save a draft.
// Draft.ID is empty for a new draft.
type ComposeSaveDraftMsg struct {
	Draft email.Draft
}

// OpenDraftMsg requests opening a draft message in the compose overlay.
type OpenDraftMsg struct {
	Message email.Message
}

// SyncStartMsg signals that a sync operation has started.
type SyncStartMsg struct {
	Account string
}

// SyncCompleteMsg signals that a folder sync completed.
type SyncCompleteMsg struct {
	Account  string
	Folder   string
	NewCount int
	Err      error
}

// SyncAllCompleteMsg signals that initial sync of all accounts finished.
type SyncAllCompleteMsg struct {
	Errors []error
}

// SendStartMsg signals that a message send has started.
type SendStartMsg struct{}

// SendCompleteMsg signals that a message send completed.
type SendCompleteMsg struct {
	MessageID string
	Err       error
}

// FetchBodyCompleteMsg signals that a message body fetch completed.
type FetchBodyCompleteMsg struct {
	Account     string
	Folder      string
	UID         uint32
	Body        string
	Security    string
	HTMLBody    string
	Attachments []email.Attachment
	Err         error
}

// ConnectionStatusMsg reports connection state for an account.
type ConnectionStatusMsg struct {
	Account   string
	Connected bool
	Err       error
}

// NewMailMsg signals new mail arrived via IDLE.
type NewMailMsg struct {
	Account string
	Folder  string
	Count   int
}

// FolderRefreshMsg reloads messages for the current folder without resetting cursor.
type FolderRefreshMsg struct {
	Account string
	Folder  string
}

// DeleteRequestMsg is emitted by the message list when the user presses dd.
type DeleteRequestMsg struct {
	Account string
	Folder  string
	Message email.Message
}

// BatchDeleteRequestMsg is emitted by the message list in visual mode when the user presses d.
type BatchDeleteRequestMsg struct {
	Account   string
	Folder    string
	Messages  []email.Message
	SelectAll bool // true when user selected the entire folder (may exceed loaded window)
}

// RestoreRequestMsg is emitted when the user presses u in Trash to restore a message.
type RestoreRequestMsg struct {
	Account string
	Message email.Message
}

// BatchRestoreRequestMsg is emitted in visual mode when the user restores selected messages from Trash.
type BatchRestoreRequestMsg struct {
	Account   string
	Messages  []email.Message
	SelectAll bool
}

// BatchMarkReadRequestMsg is emitted in visual mode when the user marks selected messages as read.
type BatchMarkReadRequestMsg struct {
	Account   string
	Folder    string
	Messages  []email.Message
	SelectAll bool // true when user selected the entire folder
}

// SaveAttachmentsRequestMsg requests saving all attachments for the current message.
type SaveAttachmentsRequestMsg struct {
	Account     string
	Folder      string
	UID         uint32
	Attachments []email.Attachment
}

// SaveAttachmentsResultMsg reports the result of saving attachments.
type SaveAttachmentsResultMsg struct {
	Count   int
	Dir     string
	Err     error
	Warning string // non-fatal warning (e.g. dangerous file types)
}

// DeleteCompleteMsg signals that a message delete completed.
type DeleteCompleteMsg struct {
	Account string
	Folder  string
	UID     uint32
	Err     error
}

// AIRequestMsg signals that the :ai command was invoked.
type AIRequestMsg struct {
	Agent string // optional agent name; empty = default
	Body  string
}

// AIResponseMsg carries the result of an AI generation request.
type AIResponseMsg struct {
	Text string
	Err  error
}

// DeleteFolderRequestMsg is emitted when the user requests to delete a folder.
type DeleteFolderRequestMsg struct {
	Account string
	Folder  string
}

// DeleteFolderCompleteMsg signals that a folder delete completed.
type DeleteFolderCompleteMsg struct {
	Account string
	Folder  string
	Err     error
}

// ExportResultMsg reports the result of exporting messages to a ZIP file.
type ExportResultMsg struct {
	Path  string
	Count int
	Err   error
}

// ProcessStartMsg registers a running background process in the status bar.
type ProcessStartMsg struct {
	ID    string // e.g. "sync:jakub@gause.cz", "delete", "send", "ai"
	Label string // e.g. "⟳ sync jakub@gause.cz", "⊘ deleting 3 msgs"
}

// ProcessEndMsg removes a running background process from the status bar.
type ProcessEndMsg struct {
	ID string
}

// SearchResultsMsg carries search results to the message list.
type SearchResultsMsg struct {
	Query   string
	Account string // empty = all accounts
	Results []email.Message
	// Server is the account whose mail server was searched too ("" when
	// only the cache was); ServerError is what went wrong there, if anything.
	Server      string
	ServerError error
}

// ToggleThreadsMsg switches the message list between flat and grouped by
// conversation.
type ToggleThreadsMsg struct{}

// reKeycap matches a keycap emoji (digit, # or * followed by an emoji
// selector and/or the enclosing keycap mark), capturing its base character.
var reKeycap = regexp.MustCompile("([0-9#*])(?:[\uFE0E\uFE0F]\u20E3?|\u20E3)")

// PlainKeycaps replaces keycap emoji such as 3️⃣ with their base character.
// The layout measures a keycap as one column while terminals that cluster
// graphemes draw it in two, so a single one in a subject makes its screen
// line overflow and wrap, which garbles every row below it.
func PlainKeycaps(s string) string {
	if !strings.ContainsAny(s, "\uFE0E\uFE0F\u20E3") {
		return s
	}
	return reKeycap.ReplaceAllString(s, "$1")
}
