package mongostore

import (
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

// liveRetryDelay is the pause before a failed stream is reopened.
const liveRetryDelay = time.Second

// liveStreamLifetime bounds one change stream, which is then reopened from its
// resume token. The bound is what keeps the client-wide opTimeout off the
// stream: the driver applies opTimeout only to a context without a deadline,
// and an idle stream would otherwise fail every opTimeout.
const liveStreamLifetime = time.Hour

// errStreamRecycled reports a stream closed at liveStreamLifetime, as planned.
var errStreamRecycled = errors.New("live event stream reached its lifetime")

// codeChangeStreamHistoryLost is the server's error when a resume token has
// fallen off the oplog.
const codeChangeStreamHistoryLost = 286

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
// server no longer has that point in its oplog.
func (s *Store) SubscribeLive(ctx context.Context, fn func(storage.LiveEvent)) error {
	var token bson.Raw
	for {
		err := s.watchLive(ctx, &token, fn)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, errStreamRecycled) {
			continue
		}
		s.liveRestarts.Add(1)
		if isHistoryLost(err) {
			slog.Warn("live event stream lost its resume point; resuming from now", "error", err)
			token = nil
		} else {
			slog.Warn("live event stream ended; reopening", "error", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(liveRetryDelay):
		}
	}
}

// watchLive streams inserts into liveEventsColl to fn until the stream fails
// or ctx is done, keeping *token at the last event handled. It returns
// errStreamRecycled once the stream has run for liveStreamLifetime.
func (s *Store) watchLive(parent context.Context, token *bson.Raw, fn func(storage.LiveEvent)) error {
	ctx, cancel := context.WithTimeout(parent, liveStreamLifetime)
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
	if parent.Err() == nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return errStreamRecycled
	}
	return cs.Err()
}

// isHistoryLost reports whether err means the resume token is no longer in the
// oplog, so resuming from it can never succeed.
func isHistoryLost(err error) bool {
	var se mongo.ServerError
	return errors.As(err, &se) && se.HasErrorCode(codeChangeStreamHistoryLost)
}
