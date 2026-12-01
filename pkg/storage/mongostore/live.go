package mongostore

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/bsv-blockchain/go-message-box-server/pkg/storage"
)

// liveEventsColl carries live pushes between instances. Each instance watches
// it with one change stream; nothing ever reads it otherwise, so events only
// need to live long enough to be streamed.
const liveEventsColl = "live_events"

// liveEventTTL is how long an event document is kept.
const liveEventTTL = 10 * time.Minute

// liveRetryDelay is the pause before a failed stream is first reopened; it
// doubles on each failure in a row, up to liveMaxRetryDelay.
const (
	liveRetryDelay    = time.Second
	liveMaxRetryDelay = time.Minute
)

// liveStreamLifetime bounds one change stream, which is then reopened from its
// resume token. The bound is what keeps the client-wide opTimeout off the
// stream: the driver applies opTimeout only to a context without a deadline,
// and an idle stream would otherwise fail every opTimeout.
const liveStreamLifetime = time.Hour

// errStreamRecycled reports a stream closed at liveStreamLifetime, as planned.
var errStreamRecycled = errors.New("live event stream reached its lifetime")

// errStreamInvalidated reports a stream the server closed because
// liveEventsColl was dropped or renamed, or its database dropped. Its resume
// token points at that drop, so resuming from it would only be invalidated
// again: the next stream starts from now.
var errStreamInvalidated = errors.New("live event stream invalidated: " + liveEventsColl + " was dropped or renamed")

// liveEventsIndex expires event documents after liveEventTTL.
var liveEventsIndex = mongo.IndexModel{
	Keys:    bson.D{{Key: fieldCreatedAt, Value: 1}},
	Options: options.Index().SetExpireAfterSeconds(int32(liveEventTTL / time.Second)),
}

// codeChangeStreamHistoryLost is the server's error when a resume token has
// fallen off the oplog.
const codeChangeStreamHistoryLost = 286

// codeChangeStreamNotReplicaSet is the server's error when $changeStream runs
// on a standalone mongod.
const codeChangeStreamNotReplicaSet = 40573

type liveEventDoc struct {
	Origin     string    `bson:"origin"`
	Sender     string    `bson:"sender"`
	Recipient  string    `bson:"recipient"`
	MessageBox string    `bson:"messageBox"`
	MessageID  string    `bson:"messageId"`
	Body       string    `bson:"body"`
	CreatedAt  time.Time `bson:"createdAt"`
}

// PublishLive implements storage.LiveBus.
func (s *Store) PublishLive(ctx context.Context, e storage.LiveEvent) error {
	_, err := s.db.Collection(liveEventsColl).InsertOne(ctx, liveEventDoc{
		Origin:     e.Origin,
		Sender:     e.Sender,
		Recipient:  e.Recipient,
		MessageBox: e.MessageBox,
		MessageID:  e.MessageID,
		Body:       e.Body,
		CreatedAt:  now(),
	})
	return err
}

// SubscribeLive implements storage.LiveBus. It reopens the stream after any
// failure, resuming after the last event it handed on, or from now if the
// server no longer has that point in its oplog. On a standalone server, which
// has no change streams, it logs that once and waits for ctx: live delivery
// then reaches only the instance that stored the message.
func (s *Store) SubscribeLive(ctx context.Context, fn func(storage.LiveEvent)) error {
	var token bson.Raw
	delay := liveRetryDelay
	for {
		before := token
		err := s.watchLive(ctx, &token, fn)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, errStreamRecycled) {
			delay = liveRetryDelay
			continue
		}
		if isNotReplicaSet(err) {
			slog.Error("live delivery is local to this instance: MongoDB change streams need a replica set", "error", err)
			<-ctx.Done()
			return ctx.Err()
		}
		s.liveRestarts.Add(1)
		if !bytes.Equal(before, token) {
			delay = liveRetryDelay // the stream had been working
		}
		switch {
		case errors.Is(err, errStreamInvalidated):
			slog.Warn("live event stream invalidated; resuming from now", "error", err)
			token = nil
			// A drop took the TTL index with it, and the collection the next
			// insert re-creates would otherwise keep events for good.
			if _, ierr := s.db.Collection(liveEventsColl).Indexes().CreateOne(ctx, liveEventsIndex); ierr != nil {
				slog.Warn("could not restore the live_events TTL index", "error", ierr)
			}
		case isHistoryLost(err):
			slog.Warn("live event stream lost its resume point; resuming from now", "error", err)
			token = nil
		default:
			slog.Warn("live event stream ended; reopening", "error", err, "in", delay)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		delay = nextLiveDelay(delay)
	}
}

// nextLiveDelay doubles d, up to liveMaxRetryDelay.
func nextLiveDelay(d time.Duration) time.Duration {
	return min(2*d, liveMaxRetryDelay)
}

// watchLive streams inserts into liveEventsColl to fn until the stream fails
// or ctx is done, keeping *token at the stream's latest resume point. It
// returns errStreamRecycled once the stream has run for liveStreamLifetime,
// and errStreamInvalidated when the server closes it after a drop.
func (s *Store) watchLive(parent context.Context, token *bson.Raw, fn func(storage.LiveEvent)) error {
	lifetime := liveStreamLifetime
	if s.liveLifetime > 0 {
		lifetime = s.liveLifetime
	}
	ctx, cancel := context.WithTimeout(parent, lifetime)
	defer cancel()

	opts := options.ChangeStream()
	if *token != nil {
		opts.SetResumeAfter(*token)
	}
	pipeline := mongo.Pipeline{{{Key: "$match", Value: bson.D{{Key: "operationType", Value: "insert"}}}}}
	cs, err := s.db.Collection(liveEventsColl).Watch(ctx, pipeline, opts)
	if err != nil {
		return err
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(parent), opTimeout)
		defer cancel()
		_ = cs.Close(closeCtx)
	}()

	for cs.Next(ctx) {
		var change struct {
			FullDocument liveEventDoc `bson:"fullDocument"`
		}
		if err := cs.Decode(&change); err != nil {
			slog.Warn("skipping undecodable live event", "error", err)
		} else {
			d := change.FullDocument
			fn(storage.LiveEvent{
				Origin:     d.Origin,
				Sender:     d.Sender,
				Recipient:  d.Recipient,
				MessageBox: d.MessageBox,
				MessageID:  d.MessageID,
				Body:       d.Body,
			})
		}
		*token = cs.ResumeToken()
	}
	// The driver keeps the resume token current on an idle stream too (the
	// post-batch resume token), so the next stream resumes from where this one
	// was, not from its last event or, with none yet, from now.
	if t := cs.ResumeToken(); t != nil {
		*token = t
	}
	if parent.Err() == nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return errStreamRecycled
	}
	if err := cs.Err(); err != nil {
		return err
	}
	// Next ended with no error while ctx is live: the server closed the
	// cursor, which it does only on an invalidate.
	if parent.Err() == nil && cs.ID() == 0 {
		return errStreamInvalidated
	}
	return nil
}

// isNotReplicaSet reports whether err means the server is standalone, so no
// change stream will ever open.
func isNotReplicaSet(err error) bool {
	var se mongo.ServerError
	return errors.As(err, &se) && se.HasErrorCode(codeChangeStreamNotReplicaSet)
}

// isHistoryLost reports whether err means the resume token is no longer in the
// oplog, so resuming from it can never succeed.
func isHistoryLost(err error) bool {
	var se mongo.ServerError
	return errors.As(err, &se) && se.HasErrorCode(codeChangeStreamHistoryLost)
}
