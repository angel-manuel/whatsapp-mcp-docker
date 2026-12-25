package cache

import (
	"context"
	"errors"
	"log/slog"

	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// ContactSource reads the contacts whatsmeow keeps in its own store.
// *wa.Client satisfies it.
//
// whatsmeow fills that store without telling us: a full app-state sync
// writes the address book with a bulk insert and emits no events.Contact
// (unless EmitAppStateEventsOnFullSync is set, which also disables the bulk
// insert), so the cache copies the store wholesale instead.
type ContactSource interface {
	GetAllContacts(ctx context.Context) (map[types.JID]types.ContactInfo, error)
}

// errNoContactSource is returned by ImportContacts before SetContactSource.
var errNoContactSource = errors.New("cache: no contact source installed")

// contactsFromStore converts whatsmeow's stored contacts into cache rows.
// Entries with no name at all carry nothing searchable and are skipped.
func contactsFromStore(src map[types.JID]types.ContactInfo) []Contact {
	out := make([]Contact, 0, len(src))
	for jid, info := range src {
		jidStr := jid.ToNonAD().String()
		if jid.User == "" || jidStr == "" {
			continue
		}
		c := Contact{
			JID:          jidStr,
			PushName:     info.PushName,
			BusinessName: info.BusinessName,
			FirstName:    info.FirstName,
			FullName:     info.FullName,
		}
		if c.PushName == "" && c.BusinessName == "" && c.FirstName == "" && c.FullName == "" {
			continue
		}
		out = append(out, c)
	}
	return out
}

// ImportContacts copies every contact in src into the cache. Empty names
// never overwrite cached ones (see UpsertContact). It returns how many
// rows were written.
func (s *Store) ImportContacts(ctx context.Context, src ContactSource) (int, error) {
	stored, err := src.GetAllContacts(ctx)
	if err != nil {
		return 0, err
	}
	return s.UpsertContacts(ctx, contactsFromStore(stored))
}

// SetContactSource installs the store the ingestor copies contacts from.
// Like SetPollDecrypter it must be called before the whatsmeow client
// connects, or the first Connected event finds nothing to copy from. A nil
// argument clears it.
func (i *Ingestor) SetContactSource(src ContactSource) {
	if src == nil {
		i.contactSource.Store(nil)
		return
	}
	i.contactSource.Store(&src)
}

// ImportContacts copies whatsmeow's stored contacts into the cache through
// the installed ContactSource.
func (i *Ingestor) ImportContacts(ctx context.Context) (int, error) {
	p := i.contactSource.Load()
	if p == nil {
		return 0, errNoContactSource
	}
	return i.store.ImportContacts(ctx, *p)
}

// importContacts runs ImportContacts and logs the outcome; reason names the
// trigger in the log.
func (i *Ingestor) importContacts(ctx context.Context, reason string) {
	if i.contactSource.Load() == nil {
		return
	}
	n, err := i.ImportContacts(ctx)
	if err != nil {
		i.logger.Warn("cache: import contacts from whatsmeow store",
			slog.String("reason", reason), slog.String("err", err.Error()))
		return
	}
	i.contactsImported.Store(true)
	i.logger.Info("cache: imported contacts from whatsmeow store",
		slog.String("reason", reason), slog.Int("contacts", n))
}

// handleConnected copies the stored contacts on the first connection of
// this process, and again on any later one while the cache has none. The
// first copy is what repairs a session paired before contacts were
// imported: the cache may already hold a few contacts learned from live
// messages, so an empty table alone is not a reliable signal.
func (i *Ingestor) handleConnected(ctx context.Context) {
	if i.contactSource.Load() == nil {
		return
	}
	if i.contactsImported.Load() {
		n, err := i.store.CountContacts(ctx)
		if err != nil {
			i.logger.Warn("cache: count contacts", slog.String("err", err.Error()))
			return
		}
		if n > 0 {
			return
		}
	}
	i.importContacts(ctx, "connected")
}

// handleAppStateSyncComplete copies the stored contacts once a full sync
// of the patch that carries the address book has finished. By then
// whatsmeow has written the names to its store, without any events.Contact.
func (i *Ingestor) handleAppStateSyncComplete(ctx context.Context, evt *events.AppStateSyncComplete) {
	if evt == nil || evt.Name != appstate.WAPatchCriticalUnblockLow {
		return
	}
	i.importContacts(ctx, "app_state_sync_complete")
}

// ingestHistoryPushNames records the push names a history sync carries.
// They are read from the event rather than from whatsmeow's store, which
// whatsmeow writes in a background goroutine that may not have run yet.
// "-" is WhatsApp's placeholder for "no push name" and is skipped, as
// whatsmeow does.
func (i *Ingestor) ingestHistoryPushNames(ctx context.Context, names []*waHistorySync.Pushname) {
	if len(names) == 0 {
		return
	}
	rows := make([]Contact, 0, len(names))
	for _, pn := range names {
		name := pn.GetPushname()
		if pn.GetID() == "" || name == "" || name == "-" {
			continue
		}
		jid, err := types.ParseJID(pn.GetID())
		if err != nil {
			i.logger.Warn("cache: history sync invalid push name jid",
				slog.String("jid", pn.GetID()), slog.String("err", err.Error()))
			continue
		}
		rows = append(rows, Contact{JID: jid.ToNonAD().String(), PushName: name})
	}
	if _, err := i.store.UpsertContacts(ctx, rows); err != nil {
		i.logger.Warn("cache: history sync push names", slog.String("err", err.Error()))
	}
}
