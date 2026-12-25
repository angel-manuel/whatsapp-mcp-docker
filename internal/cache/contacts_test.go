package cache

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

// fakeContactSource stands in for whatsmeow's contact store.
type fakeContactSource struct {
	contacts map[types.JID]types.ContactInfo
	err      error
	calls    atomic.Int32
}

func (f *fakeContactSource) GetAllContacts(context.Context) (map[types.JID]types.ContactInfo, error) {
	f.calls.Add(1)
	return f.contacts, f.err
}

type contactRow struct {
	PushName, BusinessName, FirstName, FullName string
}

func readContact(t *testing.T, store *Store, jid string) (contactRow, bool) {
	t.Helper()
	var r contactRow
	err := store.DB().QueryRowContext(context.Background(),
		`SELECT push_name, business_name, first_name, full_name FROM contacts WHERE jid = ?`, jid).
		Scan(&r.PushName, &r.BusinessName, &r.FirstName, &r.FullName)
	if err != nil {
		return contactRow{}, false
	}
	return r, true
}

func countContacts(t *testing.T, store *Store) int {
	t.Helper()
	n, err := store.CountContacts(context.Background())
	if err != nil {
		t.Fatalf("CountContacts: %v", err)
	}
	return n
}

var (
	jidAna   = types.NewJID("34600111222", types.DefaultUserServer)
	jidBo    = types.NewJID("34600333444", types.DefaultUserServer)
	jidLID   = types.NewJID("123456789012345", types.HiddenUserServer)
	jidEmpty = types.NewJID("34600999999", types.DefaultUserServer)
)

func TestStoreImportContacts_CopiesNamesAndKeepsCachedOnes(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	// Cached facts the store does not know about must survive the copy.
	if err := store.UpsertContact(ctx, Contact{JID: jidAna.String(), PushName: "ana-live", BusinessName: "Ana SL"}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	adJID := jidBo
	adJID.Device = 3
	src := &fakeContactSource{contacts: map[types.JID]types.ContactInfo{
		jidAna:   {Found: true, FullName: "Ana Book", FirstName: "Ana"},
		adJID:    {Found: true, PushName: "bo push"},
		jidLID:   {Found: true, PushName: "lid push"},
		jidEmpty: {Found: true},
	}}

	n, err := store.ImportContacts(ctx, src)
	if err != nil {
		t.Fatalf("ImportContacts: %v", err)
	}
	if n != 3 {
		t.Errorf("imported = %d, want 3 (the nameless entry is skipped)", n)
	}

	ana, ok := readContact(t, store, jidAna.String())
	if !ok {
		t.Fatal("ana missing")
	}
	want := contactRow{PushName: "ana-live", BusinessName: "Ana SL", FirstName: "Ana", FullName: "Ana Book"}
	if ana != want {
		t.Errorf("ana = %+v, want %+v", ana, want)
	}
	if bo, ok := readContact(t, store, jidBo.String()); !ok || bo.PushName != "bo push" {
		t.Errorf("bo (device JID normalised) = %+v ok=%v", bo, ok)
	}
	if lid, ok := readContact(t, store, jidLID.String()); !ok || lid.PushName != "lid push" {
		t.Errorf("lid = %+v ok=%v", lid, ok)
	}
	if _, ok := readContact(t, store, jidEmpty.String()); ok {
		t.Error("nameless contact should not create a row")
	}
}

func TestStoreImportContacts_SourceError(t *testing.T) {
	store := newTestStore(t)
	boom := errors.New("boom")
	if _, err := store.ImportContacts(context.Background(), &fakeContactSource{err: boom}); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
}

func TestIngestor_AppStateFullSyncImportsContacts(t *testing.T) {
	store := newTestStore(t)
	ing := NewIngestor(store, nil)
	src := &fakeContactSource{contacts: map[types.JID]types.ContactInfo{
		jidAna: {Found: true, FullName: "Ana Book"},
	}}
	ing.SetContactSource(src)

	// Other patches do not carry the address book.
	ing.HandleEvent(&events.AppStateSyncComplete{Name: appstate.WAPatchRegular})
	if src.calls.Load() != 0 || countContacts(t, store) != 0 {
		t.Fatalf("regular patch triggered an import (calls=%d)", src.calls.Load())
	}

	ing.HandleEvent(&events.AppStateSyncComplete{Name: appstate.WAPatchCriticalUnblockLow})
	if r, ok := readContact(t, store, jidAna.String()); !ok || r.FullName != "Ana Book" {
		t.Fatalf("ana after full sync = %+v ok=%v", r, ok)
	}
	if !ing.LastEventAt().IsZero() {
		t.Error("a sync-complete trigger should not count as an ingested event")
	}
}

func TestIngestor_ConnectedImportsOnceThenOnlyWhenEmpty(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	ing := NewIngestor(store, nil)
	src := &fakeContactSource{contacts: map[types.JID]types.ContactInfo{
		jidAna: {Found: true, FullName: "Ana Book"},
	}}
	ing.SetContactSource(src)

	// A session paired before the fix may already hold a contact learned
	// from a live message; the first connection still copies the store.
	if err := store.UpsertContact(ctx, Contact{JID: jidBo.String(), PushName: "bo"}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	ing.HandleEvent(&events.Connected{})
	if src.calls.Load() != 1 {
		t.Fatalf("calls after first connect = %d, want 1", src.calls.Load())
	}
	if _, ok := readContact(t, store, jidAna.String()); !ok {
		t.Fatal("ana not imported on first connect")
	}

	// A reconnect with contacts cached does not copy again.
	ing.HandleEvent(&events.Connected{})
	if src.calls.Load() != 1 {
		t.Fatalf("calls after reconnect = %d, want 1", src.calls.Load())
	}

	// A reconnect with an empty cache does.
	if _, err := store.DB().ExecContext(ctx, `DELETE FROM contacts`); err != nil {
		t.Fatalf("clear: %v", err)
	}
	ing.HandleEvent(&events.Connected{})
	if src.calls.Load() != 2 || countContacts(t, store) != 1 {
		t.Fatalf("calls=%d contacts=%d after empty reconnect, want 2 and 1", src.calls.Load(), countContacts(t, store))
	}
}

func TestIngestor_ConnectedRetriesAfterFailedImport(t *testing.T) {
	store := newTestStore(t)
	ing := NewIngestor(store, nil)
	src := &fakeContactSource{err: errors.New("store busy")}
	ing.SetContactSource(src)

	ing.HandleEvent(&events.Connected{})
	src.err = nil
	src.contacts = map[types.JID]types.ContactInfo{jidAna: {Found: true, PushName: "ana"}}
	if err := store.UpsertContact(context.Background(), Contact{JID: jidBo.String(), PushName: "bo"}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	ing.HandleEvent(&events.Connected{})
	if _, ok := readContact(t, store, jidAna.String()); !ok {
		t.Fatal("a failed first import should be retried on the next connect")
	}
}

func TestIngestor_NoContactSourceIsNoop(t *testing.T) {
	store := newTestStore(t)
	ing := NewIngestor(store, nil)
	ing.HandleEvent(&events.Connected{})
	ing.HandleEvent(&events.AppStateSyncComplete{Name: appstate.WAPatchCriticalUnblockLow})
	if _, err := ing.ImportContacts(context.Background()); !errors.Is(err, errNoContactSource) {
		t.Fatalf("ImportContacts err = %v, want errNoContactSource", err)
	}
	ing.SetContactSource(nil) // must not panic
}

func TestIngestor_HistorySyncPushNames(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	ing := NewIngestor(store, nil)

	if err := store.UpsertContact(ctx, Contact{JID: jidBo.String(), PushName: "bo cached", FullName: "Bo Book"}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	ing.HandleEvent(&events.HistorySync{Data: &waHistorySync.HistorySync{
		SyncType: waHistorySync.HistorySync_PUSH_NAME.Enum(),
		Pushnames: []*waHistorySync.Pushname{
			{ID: proto.String(jidAna.String()), Pushname: proto.String("ana push")},
			{ID: proto.String(jidBo.String()), Pushname: proto.String("-")}, // placeholder: skipped
			{ID: proto.String(jidEmpty.String()), Pushname: proto.String("")},
			{ID: proto.String("not a jid@@"), Pushname: proto.String("bad")},
			nil,
		},
	}})

	if r, ok := readContact(t, store, jidAna.String()); !ok || r.PushName != "ana push" {
		t.Errorf("ana = %+v ok=%v", r, ok)
	}
	if r, _ := readContact(t, store, jidBo.String()); r.PushName != "bo cached" || r.FullName != "Bo Book" {
		t.Errorf("bo overwritten by placeholder: %+v", r)
	}
	if _, ok := readContact(t, store, jidEmpty.String()); ok {
		t.Error("empty push name should not create a row")
	}
}

func TestSyncOrchestrator_ContactsStageFailure(t *testing.T) {
	store := newTestStore(t)
	ingestor := NewIngestor(store, nil)
	orch := NewSyncOrchestrator(store, ingestor, nil)
	wa := &fakeSyncWA{loggedIn: true, ingestor: ingestor, contactsErr: errors.New("no store")}

	if _, _, err := orch.Start(wa); err != nil {
		t.Fatalf("Start: %v", err)
	}
	deadline := time.After(3 * time.Second)
	for {
		snap := orch.Snapshot()
		if snap.Status == SyncStatusDone || snap.Status == SyncStatusFailed {
			if snap.Status != SyncStatusFailed || snap.Error != "stages failed: contacts" {
				t.Fatalf("status=%s error=%q", snap.Status, snap.Error)
			}
			if st := snap.Stages[3]; st.Status != StageStatusFailed || st.Error == "" {
				t.Fatalf("contacts stage = %+v", st)
			}
			return
		}
		select {
		case <-deadline:
			t.Fatalf("sync did not terminate: %+v", snap)
		case <-time.After(20 * time.Millisecond):
		}
	}
}
