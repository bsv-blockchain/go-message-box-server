package mongostore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/bsv-blockchain/go-message-box-server/pkg/storage"
)

// The import methods below copy records from another backend into this store
// with their original timestamps, for cmd/migrate-sql-to-mongo. They never
// overwrite: a record that already exists is compared and reported, never
// changed. With apply false they only compare, so a dry run writes nothing.

// ImportOutcome is what an import did, or with apply false would do, with one
// record.
type ImportOutcome int

// The outcomes of an import.
const (
	// ImportInserted: the record was absent and was (or would be) inserted.
	ImportInserted ImportOutcome = iota + 1
	// ImportSame: an identical record already exists; nothing to do.
	ImportSame
	// ImportConflict: a different record already holds the key. It is kept.
	ImportConflict
)

func (o ImportOutcome) String() string {
	switch o {
	case ImportInserted:
		return "insert"
	case ImportSame:
		return "same"
	case ImportConflict:
		return "conflict"
	default:
		return fmt.Sprintf("ImportOutcome(%d)", int(o))
	}
}

// ImportedMessage is a message as another backend stored it.
type ImportedMessage struct {
	storage.NewMessage

	CreatedAt time.Time
	UpdatedAt time.Time
}

// ImportMessage inserts m under its own messageId, keeping its timestamps. An
// existing message with that ID is ImportSame when recipient, box, sender and
// body all match, and ImportConflict otherwise.
func (s *Store) ImportMessage(ctx context.Context, m ImportedMessage, apply bool) (ImportOutcome, error) {
	coll := s.db.Collection(messagesColl)
	compare := func() (ImportOutcome, error) {
		var doc messageDoc
		err := coll.FindOne(ctx, bson.M{fieldID: m.MessageID}).Decode(&doc)
		if errors.Is(err, mongo.ErrNoDocuments) {
			return ImportInserted, nil
		}
		if err != nil {
			return 0, err
		}
		if doc.Recipient == m.Recipient && doc.MessageBox == m.MessageBox && doc.Sender == m.Sender && doc.Body == m.Body {
			return ImportSame, nil
		}
		return ImportConflict, nil
	}
	if !apply {
		return compare()
	}
	_, err := coll.InsertOne(ctx, messageDoc{
		MessageID:  m.MessageID,
		Recipient:  m.Recipient,
		MessageBox: m.MessageBox,
		Sender:     m.Sender,
		Body:       m.Body,
		CreatedAt:  msUTC(m.CreatedAt),
		UpdatedAt:  msUTC(m.UpdatedAt),
	})
	if err == nil {
		return ImportInserted, nil
	}
	if !mongo.IsDuplicateKeyError(err) {
		return 0, err
	}
	// Already there: say whether it is the same message.
	out, err := compare()
	if err == nil && out == ImportInserted {
		// Deleted between the insert and the read: nothing to report as kept.
		return 0, fmt.Errorf("message %s: duplicate on insert, then not found", m.MessageID)
	}
	return out, err
}

// ImportPermission inserts p, keeping its timestamps, unless a permission with
// its (recipient, sender, messageBox) key exists: ImportSame when that one has
// the same fee, ImportConflict when it does not. The existing one is kept.
func (s *Store) ImportPermission(ctx context.Context, p storage.Permission, apply bool) (ImportOutcome, error) {
	coll := s.db.Collection(permissionsColl)
	key := permissionKey(p.Recipient, p.Sender, p.MessageBox)
	compare := func() (ImportOutcome, error) {
		var doc permissionDoc
		err := coll.FindOne(ctx, key).Decode(&doc)
		if errors.Is(err, mongo.ErrNoDocuments) {
			return ImportInserted, nil
		}
		if err != nil {
			return 0, err
		}
		if doc.RecipientFee == p.RecipientFee {
			return ImportSame, nil
		}
		return ImportConflict, nil
	}
	out, err := compare()
	if err != nil || out != ImportInserted || !apply {
		return out, err
	}
	_, err = coll.InsertOne(ctx, permissionDoc{
		Recipient:    p.Recipient,
		Sender:       p.Sender,
		MessageBox:   p.MessageBox,
		RecipientFee: p.RecipientFee,
		CreatedAt:    msUTC(p.CreatedAt),
		UpdatedAt:    msUTC(p.UpdatedAt),
	})
	if mongo.IsDuplicateKeyError(err) {
		// Set by someone else since the read: report what is there now.
		return compare()
	}
	if err != nil {
		return 0, err
	}
	return ImportInserted, nil
}

// ImportDevice inserts d as a new registration, keeping its timestamps, active
// flag, device ID and platform, unless its (identityKey, fcmToken) pair is
// already registered: then it is ImportSame and the registration here, which
// is the newer source of truth, is kept. The new registration gets this
// store's next registration ID; d.ID is the other backend's and is dropped.
//
// The pair also matches a document of the previous release, keyed by the
// token and still without fcmToken: a dry run skips EnsureSchema, so nothing
// has backfilled those, and an apply can meet one a replica of that release
// wrote since. Either way the token is registered for the identity already.
func (s *Store) ImportDevice(ctx context.Context, d storage.Device, apply bool) (ImportOutcome, error) {
	coll := s.db.Collection(devicesColl)
	byPair := byToken(d.FCMToken)
	byPair[fieldIdentityKey] = d.IdentityKey
	n, err := coll.CountDocuments(ctx, byPair)
	if err != nil {
		return 0, err
	}
	if n > 0 {
		return ImportSame, nil
	}
	if !apply {
		return ImportInserted, nil
	}
	seq, err := s.nextSeq(ctx, devicesColl)
	if err != nil {
		return 0, err
	}
	var lastUsed *time.Time
	if d.LastUsed != nil {
		t := msUTC(*d.LastUsed)
		lastUsed = &t
	}
	_, err = coll.InsertOne(ctx, deviceDoc{
		// An ObjectID key, never the token: see deviceDoc.DocID.
		DocID:       bson.NewObjectID(),
		FCMToken:    d.FCMToken,
		IdentityKey: d.IdentityKey,
		DeviceID:    d.DeviceID,
		Platform:    d.Platform,
		Active:      d.Active,
		CreatedAt:   msUTC(d.CreatedAt),
		UpdatedAt:   msUTC(d.UpdatedAt),
		LastUsed:    lastUsed,
		ID:          seq,
	})
	if mongo.IsDuplicateKeyError(err) {
		return ImportSame, nil // registered by the server since the count
	}
	if err != nil {
		return 0, err
	}
	return ImportInserted, nil
}

// CompareDeliveryFee reports whether this store's delivery fee for box is fee
// (ImportSame), differs (ImportConflict), or is unset (ImportInserted). Fees
// are server configuration, seeded by EnsureSchema, so the importer only
// compares them and never writes one.
func (s *Store) CompareDeliveryFee(ctx context.Context, box string, fee int) (ImportOutcome, error) {
	var doc struct {
		DeliveryFee int `bson:"deliveryFee"`
	}
	err := s.db.Collection(feesColl).FindOne(ctx, bson.M{fieldID: box}).Decode(&doc)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return ImportInserted, nil
	}
	if err != nil {
		return 0, err
	}
	if doc.DeliveryFee == fee {
		return ImportSame, nil
	}
	return ImportConflict, nil
}
