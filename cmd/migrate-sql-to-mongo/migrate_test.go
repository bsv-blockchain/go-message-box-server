package main

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/bsv-blockchain/go-message-box-server/pkg/storage"
	"github.com/bsv-blockchain/go-message-box-server/pkg/storage/mongostore"
	"github.com/bsv-blockchain/go-message-box-server/pkg/storage/sqlstore"
)

// The source records every test starts from, written through sqlstore so the
// schema is exactly what a server creates.
const (
	alice = "02aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	bob   = "03bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// newSource returns a SQLite database in sqlstore's schema holding two
// messages in two boxes, a box-wide and a per-sender permission, and one
// device.
func newSource(t *testing.T) *sql.DB {
	t.Helper()
	return seedSource(t, "sqlite3", filepath.Join(t.TempDir(), "source.db"))
}

// seedSource empties the database at dsn, creates sqlstore's schema in it and
// writes the records newSource describes, through sqlstore.
func seedSource(t *testing.T, driver, dsn string) *sql.DB {
	t.Helper()
	ctx := context.Background()
	db, err := sql.Open(driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, table := range []string{"messages", "messageBox", "message_permissions", "server_fees", "device_registrations"} {
		if _, derr := db.ExecContext(ctx, "DROP TABLE IF EXISTS "+table); derr != nil {
			t.Fatal(derr)
		}
	}
	st, err := sqlstore.New(driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if err := st.EnsureSchema(ctx); err != nil {
		t.Fatal(err)
	}
	for _, m := range []storage.NewMessage{
		{MessageID: "m-1", Recipient: alice, MessageBox: "payment_inbox", Sender: bob, Body: `"one"`},
		{MessageID: "m-2", Recipient: alice, MessageBox: "mandate", Sender: bob, Body: `"two"`},
	} {
		if err := st.InsertMessage(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	b := bob
	if err := st.SetPermission(ctx, alice, nil, "payment_inbox", 0); err != nil {
		t.Fatal(err)
	}
	if err := st.SetPermission(ctx, alice, &b, "mandate", 5); err != nil {
		t.Fatal(err)
	}
	platform := "ios"
	if _, err := st.RegisterDevice(ctx, storage.NewDevice{IdentityKey: alice, FCMToken: "tok-1", Platform: &platform}); err != nil {
		t.Fatal(err)
	}
	return db
}

// fakeImporter records what it is given and answers with fixed outcomes.
type fakeImporter struct {
	apply    []bool
	messages []mongostore.ImportedMessage
	perms    []storage.Permission
	devices  []storage.Device
	fees     map[string]int
	answer   mongostore.ImportOutcome
}

func (f *fakeImporter) ImportMessage(_ context.Context, m mongostore.ImportedMessage, apply bool) (mongostore.ImportOutcome, error) {
	f.messages, f.apply = append(f.messages, m), append(f.apply, apply)
	return f.answer, nil
}

func (f *fakeImporter) ImportPermission(_ context.Context, p storage.Permission, apply bool) (mongostore.ImportOutcome, error) {
	f.perms, f.apply = append(f.perms, p), append(f.apply, apply)
	return f.answer, nil
}

func (f *fakeImporter) ImportDevice(_ context.Context, d storage.Device, apply bool) (mongostore.ImportOutcome, error) {
	f.devices, f.apply = append(f.devices, d), append(f.apply, apply)
	return f.answer, nil
}

func (f *fakeImporter) CompareDeliveryFee(_ context.Context, box string, fee int) (mongostore.ImportOutcome, error) {
	if f.fees == nil {
		f.fees = map[string]int{}
	}
	f.fees[box] = fee
	return mongostore.ImportSame, nil
}

// Every source record reaches the importer, mapped the way mongostore stores
// it: the box name resolved from messageBox, a NULL sender kept nil, UTC times.
func TestMigrate_MapsEveryRecord(t *testing.T) {
	src := newSource(t)
	f := &fakeImporter{answer: mongostore.ImportInserted}
	r, err := migrate(context.Background(), src, false, f, false)
	if err != nil {
		t.Fatal(err)
	}

	if len(f.messages) != 2 {
		t.Fatalf("messages %d, want 2", len(f.messages))
	}
	boxes := map[string]string{}
	for _, m := range f.messages {
		boxes[m.MessageID] = m.MessageBox
		if m.Recipient != alice || m.Sender != bob {
			t.Errorf("message %s: recipient %q sender %q", m.MessageID, m.Recipient, m.Sender)
		}
		if m.CreatedAt.IsZero() || m.CreatedAt.Location() != time.UTC || time.Since(m.CreatedAt) > time.Hour || time.Since(m.CreatedAt) < -time.Hour {
			t.Errorf("message %s createdAt %v: want the source's time, in UTC", m.MessageID, m.CreatedAt)
		}
	}
	if boxes["m-1"] != "payment_inbox" || boxes["m-2"] != "mandate" {
		t.Errorf("boxes %v: want each message's own box name", boxes)
	}

	if len(f.perms) != 2 {
		t.Fatalf("permissions %d, want 2", len(f.perms))
	}
	var boxWide, perSender int
	for _, p := range f.perms {
		switch {
		case p.Sender == nil && p.MessageBox == "payment_inbox" && p.RecipientFee == 0:
			boxWide++
		case p.Sender != nil && *p.Sender == bob && p.MessageBox == "mandate" && p.RecipientFee == 5:
			perSender++
		default:
			t.Errorf("unexpected permission %+v", p)
		}
	}
	if boxWide != 1 || perSender != 1 {
		t.Errorf("box-wide %d, per-sender %d: want one of each", boxWide, perSender)
	}

	if len(f.devices) != 1 || f.devices[0].FCMToken != "tok-1" || f.devices[0].IdentityKey != alice ||
		f.devices[0].Platform == nil || *f.devices[0].Platform != "ios" || !f.devices[0].Active {
		t.Errorf("devices %+v", f.devices)
	}
	if len(f.fees) == 0 {
		t.Error("no delivery fees compared")
	}
	for _, a := range f.apply {
		if a {
			t.Fatal("a dry run passed apply=true to the importer")
		}
	}
	if r.Messages.Insert != 2 || r.Permissions.Insert != 2 || r.Devices.Insert != 1 || r.conflicts() != 0 {
		t.Errorf("report %+v", r)
	}
}

// Conflicts are counted per kind and named in the report without contents.
func TestMigrate_ReportsConflicts(t *testing.T) {
	src := newSource(t)
	f := &fakeImporter{answer: mongostore.ImportConflict}
	r, err := migrate(context.Background(), src, false, f, true)
	if err != nil {
		t.Fatal(err)
	}
	if r.conflicts() != 4 {
		t.Fatalf("conflicts %d, want 2 messages + 2 permissions", r.conflicts())
	}
	var out bytes.Buffer
	r.write(&out, true)
	if strings.Contains(out.String(), `"one"`) || strings.Contains(out.String(), alice) {
		t.Errorf("report leaks a body or a full identity key:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "conflict: message m-1 (target kept)") {
		t.Errorf("report does not name the conflicting message:\n%s", out.String())
	}
}

// End to end against MongoDB from a SQLite source.
func TestMigrate_Mongo(t *testing.T) {
	uri := os.Getenv("MONGO_TEST_URI")
	if uri == "" {
		t.Skip("MONGO_TEST_URI not set")
	}
	checkMongo(t, uri, false, newSource(t))
}

// The same from PostgreSQL, the source in production: its driver hands back
// timestamps differently from SQLite's, and the read runs in a read-only
// repeatable-read transaction.
func TestMigrate_PostgresToMongo(t *testing.T) {
	uri, dsn := os.Getenv("MONGO_TEST_URI"), os.Getenv("POSTGRES_TEST_DSN")
	if uri == "" || dsn == "" {
		t.Skip("MONGO_TEST_URI and POSTGRES_TEST_DSN not both set")
	}
	checkMongo(t, uri, true, seedSource(t, "postgres", dsn))
}

// checkMongo migrates src into a fresh MongoDB database: a dry run writes
// nothing; an apply copies every record with its timestamps; a second apply
// changes nothing; a record that differs on the target is kept and reported.
func checkMongo(t *testing.T, uri string, readOnly bool, src *sql.DB) {
	t.Helper()
	ctx := context.Background()
	const database = "migrate_sql_to_mongo_test"
	drop := func() {
		c, err := mongo.Connect(options.Client().ApplyURI(uri))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Disconnect(ctx) }()
		if err := c.Database(database).Drop(ctx); err != nil {
			t.Fatal(err)
		}
	}
	drop()
	t.Cleanup(drop)
	dst, err := mongostore.New(ctx, uri, database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dst.Close() })
	if err = dst.EnsureSchema(ctx); err != nil {
		t.Fatal(err)
	}

	// The target already holds a different m-2 and a different fee for alice's
	// mandate permission from bob: both must survive.
	if err = dst.InsertMessage(ctx, storage.NewMessage{MessageID: "m-2", Recipient: alice, MessageBox: "mandate", Sender: bob, Body: `"other"`}); err != nil {
		t.Fatal(err)
	}
	b := bob
	if err = dst.SetPermission(ctx, alice, &b, "mandate", 9); err != nil {
		t.Fatal(err)
	}

	dry, err := migrate(ctx, src, readOnly, dst, false)
	if err != nil {
		t.Fatal(err)
	}
	if dry.Messages.Insert != 1 || dry.Messages.Conflict != 1 || dry.Permissions.Insert != 1 || dry.Permissions.Conflict != 1 || dry.Devices.Insert != 1 {
		t.Fatalf("dry run %+v", dry)
	}
	if got, _ := dst.ListMessages(ctx, alice, "payment_inbox"); len(got) != 0 {
		t.Fatalf("dry run wrote messages: %+v", got)
	}

	applied, err := migrate(ctx, src, readOnly, dst, true)
	if err != nil {
		t.Fatal(err)
	}
	if applied.Messages.Insert != 1 || applied.Permissions.Insert != 1 || applied.Devices.Insert != 1 || applied.conflicts() != 2 {
		t.Fatalf("apply %+v", applied)
	}

	got, err := dst.ListMessages(ctx, alice, "payment_inbox")
	if err != nil || len(got) != 1 || got[0].MessageID != "m-1" || got[0].Body != `"one"` || got[0].Sender != bob {
		t.Fatalf("imported messages %+v, %v", got, err)
	}
	var srcCreated time.Time
	if err = src.QueryRowContext(ctx, `SELECT created_at FROM messages WHERE messageId = 'm-1'`).Scan(&srcCreated); err != nil {
		t.Fatal(err)
	}
	if want := srcCreated.UTC().Truncate(time.Millisecond); !got[0].CreatedAt.Equal(want) {
		t.Errorf("createdAt %v, want the source's %v", got[0].CreatedAt, want)
	}
	if kept, _ := dst.ListMessages(ctx, alice, "mandate"); len(kept) != 1 || kept[0].Body != `"other"` {
		t.Errorf("conflicting message on the target was not kept: %+v", kept)
	}
	if p, perr := dst.GetPermission(ctx, alice, &b, "mandate"); perr != nil || p == nil || p.RecipientFee != 9 {
		t.Errorf("conflicting permission on the target was not kept: %+v, %v", p, perr)
	}
	if p, perr := dst.GetPermission(ctx, alice, nil, "payment_inbox"); perr != nil || p == nil || p.Sender != nil || p.RecipientFee != 0 {
		t.Errorf("box-wide permission %+v, %v", p, perr)
	}
	devs, err := dst.ListDevices(ctx, alice)
	if err != nil || len(devs) != 1 || devs[0].FCMToken != "tok-1" || devs[0].ID <= 0 || !devs[0].Active {
		t.Errorf("imported devices %+v, %v", devs, err)
	}

	again, err := migrate(ctx, src, readOnly, dst, true)
	if err != nil {
		t.Fatal(err)
	}
	if again.Messages.Insert+again.Permissions.Insert+again.Devices.Insert != 0 {
		t.Errorf("second apply inserted again: %+v", again)
	}
	if again.Messages.Same != 1 || again.Permissions.Same != 1 || again.Devices.Same != 1 {
		t.Errorf("second apply %+v: want the imported records counted as same", again)
	}
}

// A timestamp written with a zone offset, as servers did through time.Now(),
// keeps its instant: it is converted to UTC, not relabelled as UTC.
func TestMigrate_OffsetTimestampKeepsItsInstant(t *testing.T) {
	src := newSource(t)
	if _, err := src.ExecContext(context.Background(),
		`UPDATE messages SET created_at = '2024-06-01 12:00:00+02:00' WHERE messageId = 'm-1'`); err != nil {
		t.Fatal(err)
	}
	f := &fakeImporter{answer: mongostore.ImportInserted}
	if _, err := migrate(context.Background(), src, false, f, false); err != nil {
		t.Fatal(err)
	}
	want := time.Date(2024, 6, 1, 10, 0, 0, 0, time.UTC)
	for _, m := range f.messages {
		if m.MessageID != "m-1" {
			continue
		}
		if !m.CreatedAt.Equal(want) || m.CreatedAt.Location() != time.UTC {
			t.Errorf("createdAt %v, want %v", m.CreatedAt, want)
		}
		return
	}
	t.Fatal("m-1 not migrated")
}

// A box-wide permission stored twice in the source, which UNIQUE does not
// prevent for a NULL sender, is imported once from its lowest-id row. The
// other is reported as a duplicate in the source, not as a target conflict.
func TestMigrate_DuplicateBoxWidePermission(t *testing.T) {
	src := newSource(t)
	now := time.Now().UTC()
	if _, err := src.ExecContext(context.Background(),
		`INSERT INTO message_permissions (recipient, sender, message_box, recipient_fee, created_at, updated_at)
		 VALUES (?, NULL, 'payment_inbox', 7, ?, ?)`, alice, now, now); err != nil {
		t.Fatal(err)
	}
	f := &fakeImporter{answer: mongostore.ImportInserted}
	r, err := migrate(context.Background(), src, false, f, false)
	if err != nil {
		t.Fatal(err)
	}
	var boxWide []storage.Permission
	for _, p := range f.perms {
		if p.Sender == nil {
			boxWide = append(boxWide, p)
		}
	}
	if len(boxWide) != 1 || boxWide[0].RecipientFee != 0 {
		t.Fatalf("box-wide permissions imported %+v: want only the first row, fee 0", boxWide)
	}
	if r.Permissions.Insert != 2 || r.conflicts() != 0 || len(r.Duplicates) != 1 {
		t.Fatalf("report %+v", r)
	}
	var out bytes.Buffer
	r.write(&out, false)
	if !strings.Contains(out.String(), "duplicate in source: permission 02aaaaaaaaaa…/*/payment_inbox") ||
		!strings.Contains(out.String(), "fee 7") {
		t.Errorf("report does not name the duplicate:\n%s", out.String())
	}
	if strings.Contains(out.String(), "conflict: permission") {
		t.Errorf("duplicate reported as a target conflict:\n%s", out.String())
	}
}
