package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"time"

	"github.com/bsv-blockchain/go-message-box-server/pkg/storage"
	"github.com/bsv-blockchain/go-message-box-server/pkg/storage/mongostore"
)

// importer is the target side: *mongostore.Store.
type importer interface {
	ImportMessage(ctx context.Context, m mongostore.ImportedMessage, apply bool) (mongostore.ImportOutcome, error)
	ImportPermission(ctx context.Context, p storage.Permission, apply bool) (mongostore.ImportOutcome, error)
	ImportDevice(ctx context.Context, d storage.Device, apply bool) (mongostore.ImportOutcome, error)
	CompareDeliveryFee(ctx context.Context, box string, fee int) (mongostore.ImportOutcome, error)
}

// tally counts one record kind's outcomes. Conflicts names each conflicting
// record by a short key, never its contents.
type tally struct {
	Insert, Same, Conflict int
	Conflicts              []string
}

func (t *tally) add(out mongostore.ImportOutcome, key string) {
	switch out {
	case mongostore.ImportInserted:
		t.Insert++
	case mongostore.ImportSame:
		t.Same++
	case mongostore.ImportConflict:
		t.Conflict++
		t.Conflicts = append(t.Conflicts, key)
	}
}

// report is the outcome of one run.
type report struct {
	Messages, Permissions, Devices, Fees tally
	// Duplicates names the box-wide permissions the source holds more than
	// once, which were skipped: see dedupeBoxWide.
	Duplicates []string
}

// conflicts counts the conflicts that leave the target without a source
// record. Fee differences are not among them: fees are server configuration,
// which the importer reports and never changes.
func (r report) conflicts() int { return r.Messages.Conflict + r.Permissions.Conflict }

func (r report) write(w io.Writer, apply bool) {
	verb := "would insert"
	if apply {
		verb = "inserted"
	}
	_, _ = fmt.Fprintf(w, "%-12s %13s %6s %9s\n", "", verb, "same", "conflict")
	for _, row := range []struct {
		name string
		t    tally
	}{{"messages", r.Messages}, {"permissions", r.Permissions}, {"devices", r.Devices}} {
		_, _ = fmt.Fprintf(w, "%-12s %13d %6d %9d\n", row.name, row.t.Insert, row.t.Same, row.t.Conflict)
	}
	_, _ = fmt.Fprintf(w, "%-12s %13s %6d %9d   (differ; compared only, never written)\n", "fees", "-", r.Fees.Same, r.Fees.Conflict)
	for _, row := range []struct {
		name string
		t    tally
	}{{"message", r.Messages}, {"permission", r.Permissions}} {
		for _, k := range row.t.Conflicts {
			_, _ = fmt.Fprintf(w, "conflict: %s %s (target kept)\n", row.name, k)
		}
	}
	for _, k := range r.Duplicates {
		_, _ = fmt.Fprintf(w, "duplicate in source: permission %s\n", k)
	}
	for _, k := range r.Fees.Conflicts {
		_, _ = fmt.Fprintf(w, "fee differs: %s\n", k)
	}
}

// short shortens an identity key or ID for the report.
func short(s string) string {
	if len(s) <= 12 {
		return s
	}
	return s[:12] + "…"
}

// stamp turns a nullable SQL timestamp into a UTC time; a missing one becomes
// fallback.
func stamp(t sql.NullTime, fallback time.Time) time.Time {
	if !t.Valid {
		return fallback.UTC()
	}
	// The drivers hand back the instant: mattn/go-sqlite3 parses a text
	// timestamp's offset (servers that wrote time.Now() stored one, such as
	// "2024-06-01 12:00:00+02:00") and may return it in a local zone when the
	// DSN sets _loc; lib/pq returns a zoneless TIMESTAMP in a zero-offset
	// zone. Converting keeps that instant in every case. Relabelling the wall
	// clock as UTC instead would shift any value not already at offset zero.
	return t.Time.UTC()
}

// migrate copies every message, permission and device from src, a database in
// sqlstore's schema, into dst, and compares delivery fees. With apply false it
// only compares. It reads src in one transaction, so the run sees one
// snapshot; readOnly makes that transaction read-only where the driver
// supports it.
func migrate(ctx context.Context, src *sql.DB, readOnly bool, dst importer, apply bool) (report, error) {
	var r report
	tx, err := src.BeginTx(ctx, &sql.TxOptions{ReadOnly: readOnly, Isolation: isolation(readOnly)})
	if err != nil {
		return r, fmt.Errorf("begin source transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // read only: nothing to commit

	now := time.Now()
	msgs, err := readMessages(ctx, tx, now)
	if err != nil {
		return r, fmt.Errorf("read messages: %w", err)
	}
	perms, err := readPermissions(ctx, tx, now)
	if err != nil {
		return r, fmt.Errorf("read permissions: %w", err)
	}
	devs, err := readDevices(ctx, tx, now)
	if err != nil {
		return r, fmt.Errorf("read devices: %w", err)
	}
	fees, err := readFees(ctx, tx)
	if err != nil {
		return r, fmt.Errorf("read fees: %w", err)
	}

	for _, m := range msgs {
		out, ierr := dst.ImportMessage(ctx, m, apply)
		if ierr != nil {
			return r, fmt.Errorf("message %s: %w", m.MessageID, ierr)
		}
		r.Messages.add(out, short(m.MessageID))
	}
	perms, r.Duplicates = dedupeBoxWide(perms)
	for _, p := range perms {
		out, ierr := dst.ImportPermission(ctx, p, apply)
		if ierr != nil {
			return r, fmt.Errorf("permission for %s: %w", short(p.Recipient), ierr)
		}
		r.Permissions.add(out, permissionName(p))
	}
	for _, d := range devs {
		out, ierr := dst.ImportDevice(ctx, d, apply)
		if ierr != nil {
			return r, fmt.Errorf("device for %s: %w", short(d.IdentityKey), ierr)
		}
		r.Devices.add(out, short(d.IdentityKey))
	}
	for _, f := range fees {
		out, ierr := dst.CompareDeliveryFee(ctx, f.box, f.fee)
		if ierr != nil {
			return r, fmt.Errorf("fee %s: %w", f.box, ierr)
		}
		switch out {
		case mongostore.ImportSame:
			r.Fees.Same++
		case mongostore.ImportInserted: // unset on the target
			r.Fees.Conflict++
			r.Fees.Conflicts = append(r.Fees.Conflicts, fmt.Sprintf("%s: source %d, unset on the target (the server seeds it when it starts)", f.box, f.fee))
		case mongostore.ImportConflict:
			r.Fees.Conflict++
			r.Fees.Conflicts = append(r.Fees.Conflicts, fmt.Sprintf("%s: source %d, the target's differs", f.box, f.fee))
		}
	}
	return r, nil
}

// readMessages reads every message with its box name. Messages carry their box
// as a foreign key into messageBox; Mongo stores the name on the message.
// Unquoted identifiers fold to lowercase in PostgreSQL and are
// case-insensitive in SQLite, so one query serves both.
func readMessages(ctx context.Context, tx *sql.Tx, now time.Time) ([]mongostore.ImportedMessage, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT m.messageId, m.recipient, b.type, m.sender, m.body, m.created_at, m.updated_at
		FROM messages m LEFT JOIN messageBox b ON b.messageBoxId = m.messageBoxId
		ORDER BY m.created_at, m.messageId`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var msgs []mongostore.ImportedMessage
	for rows.Next() {
		var m mongostore.ImportedMessage
		var box sql.NullString
		var created, updated sql.NullTime
		if err := rows.Scan(&m.MessageID, &m.Recipient, &box, &m.Sender, &m.Body, &created, &updated); err != nil {
			return nil, err
		}
		if !box.Valid {
			return nil, fmt.Errorf("message %s has no message box", m.MessageID)
		}
		m.MessageBox = box.String
		m.CreatedAt = stamp(created, now)
		m.UpdatedAt = stamp(updated, m.CreatedAt)
		msgs = append(msgs, m)
	}
	return msgs, rows.Err()
}

// permissionName names a permission in the report by its key, shortened.
func permissionName(p storage.Permission) string {
	sender := "*"
	if p.Sender != nil {
		sender = short(*p.Sender)
	}
	return fmt.Sprintf("%s/%s/%s", short(p.Recipient), sender, p.MessageBox)
}

// dedupeBoxWide keeps one box-wide permission per (recipient, box) and names
// the rest. UNIQUE(recipient, sender, message_box) does not constrain a NULL
// sender, so code from before sqlstore's box-wide lock could store the same
// box-wide permission twice; MongoDB's key allows one. perms is in id order
// and the first, the lowest id, is kept: the row sqlstore's GetPermission
// returns on SQLite, whose unique index orders equal keys by rowid. On
// PostgreSQL that query has no ORDER BY, so which row the server read was the
// planner's choice. The skipped rows are reported, not counted as conflicts:
// they never reach the target.
func dedupeBoxWide(perms []storage.Permission) ([]storage.Permission, []string) {
	type key struct{ recipient, box string }
	kept := map[key]int{} // fee of the row kept
	var out []storage.Permission
	var dups []string
	for _, p := range perms {
		if p.Sender != nil {
			out = append(out, p)
			continue
		}
		k := key{p.Recipient, p.MessageBox}
		fee, seen := kept[k]
		if !seen {
			kept[k] = p.RecipientFee
			out = append(out, p)
			continue
		}
		dups = append(dups, fmt.Sprintf("%s: a second box-wide row (fee %d) skipped; the first row's fee %d is imported", permissionName(p), p.RecipientFee, fee))
	}
	return out, dups
}

// readPermissions reads every permission. A NULL sender is the box-wide
// permission and stays nil.
func readPermissions(ctx context.Context, tx *sql.Tx, now time.Time) ([]storage.Permission, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT recipient, sender, message_box, recipient_fee, created_at, updated_at
		FROM message_permissions ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var perms []storage.Permission
	for rows.Next() {
		var p storage.Permission
		var sender sql.NullString
		var created, updated sql.NullTime
		if err := rows.Scan(&p.Recipient, &sender, &p.MessageBox, &p.RecipientFee, &created, &updated); err != nil {
			return nil, err
		}
		if sender.Valid {
			s := sender.String
			p.Sender = &s
		}
		p.CreatedAt = stamp(created, now)
		p.UpdatedAt = stamp(updated, p.CreatedAt)
		perms = append(perms, p)
	}
	return perms, rows.Err()
}

// readDevices reads every device registration.
func readDevices(ctx context.Context, tx *sql.Tx, now time.Time) ([]storage.Device, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT identity_key, fcm_token, device_id, platform, active, created_at, updated_at, last_used
		FROM device_registrations ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var devs []storage.Device
	for rows.Next() {
		var d storage.Device
		var deviceID, platform sql.NullString
		var active sql.NullBool
		var created, updated, lastUsed sql.NullTime
		if err := rows.Scan(&d.IdentityKey, &d.FCMToken, &deviceID, &platform, &active, &created, &updated, &lastUsed); err != nil {
			return nil, err
		}
		if deviceID.Valid {
			d.DeviceID = &deviceID.String
		}
		if platform.Valid {
			d.Platform = &platform.String
		}
		d.Active = !active.Valid || active.Bool // the column defaults to TRUE
		d.CreatedAt = stamp(created, now)
		d.UpdatedAt = stamp(updated, d.CreatedAt)
		if lastUsed.Valid {
			t := stamp(lastUsed, now)
			d.LastUsed = &t
		}
		devs = append(devs, d)
	}
	return devs, rows.Err()
}

// fee is one server delivery fee.
type fee struct {
	box string
	fee int
}

// readFees reads the server's delivery fees.
func readFees(ctx context.Context, tx *sql.Tx) ([]fee, error) {
	rows, err := tx.QueryContext(ctx, `SELECT message_box, delivery_fee FROM server_fees ORDER BY message_box`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var fees []fee
	for rows.Next() {
		var f fee
		if err := rows.Scan(&f.box, &f.fee); err != nil {
			return nil, err
		}
		fees = append(fees, f)
	}
	return fees, rows.Err()
}

// isolation asks PostgreSQL for one snapshot across the reads. SQLite's
// transactions are serializable already and reject other levels.
func isolation(readOnly bool) sql.IsolationLevel {
	if readOnly {
		return sql.LevelRepeatableRead
	}
	return sql.LevelDefault
}
