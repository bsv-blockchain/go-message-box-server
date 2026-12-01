package handlers

import (
	"context"
	"crypto/rand"
	"log/slog"

	"github.com/bsv-blockchain/go-message-box-server/pkg/storage"
)

// newOrigin returns a random name for this instance on the live bus.
func newOrigin() string { return rand.Text() }

// publishLive announces each stored copy on the bus for the other instances.
// This instance has already pushed to its own sockets; a failed publish costs
// only the remote push, since the message is stored.
func (s *Server) publishLive(ctx context.Context, sender, messageBox, text string, results []SendMessageResult) {
	if s.bus == nil {
		return
	}
	for _, r := range results {
		err := s.bus.PublishLive(ctx, storage.LiveEvent{
			Origin:     s.origin,
			Sender:     sender,
			Recipient:  r.Recipient,
			MessageBox: messageBox,
			MessageID:  r.MessageID,
			Body:       text,
		})
		if err != nil {
			slog.Warn("live event publish failed", "messageId", r.MessageID, "error", err)
		}
	}
}

// RunLiveBus pushes events published by other instances to this instance's
// joined sockets, until ctx is done. It returns at once when live delivery is
// off or the store has no bus, in which case pushes reach only the sockets of
// the instance that stored the message.
func (s *Server) RunLiveBus(ctx context.Context) {
	if s.live == nil {
		return
	}
	if s.bus == nil {
		slog.Info("live delivery is local to this instance: the store has no live bus")
		return
	}
	slog.Info("live delivery: subscribing to other instances' events through the store", "origin", s.origin)
	err := s.bus.SubscribeLive(ctx, func(e storage.LiveEvent) {
		if e.Origin == s.origin {
			return
		}
		// Off the stream goroutine: one slow socket must not hold up the rest.
		go s.live.Deliver(ctx, e.Sender, e.Recipient, e.MessageBox, e.MessageID, e.Body)
	})
	if err != nil && ctx.Err() == nil {
		slog.Error("live event stream stopped", "error", err)
	}
}
