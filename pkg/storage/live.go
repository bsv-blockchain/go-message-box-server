package storage

import "context"

// LiveEvent is one live push, announced by the instance that stored the
// message. Origin names that instance, so it can skip its own events: it has
// already pushed to its own sockets.
type LiveEvent struct {
	Origin     string
	Sender     string
	Recipient  string
	MessageBox string
	MessageID  string
	Body       string
}

// LiveBus is an optional extension a backend may implement to carry live
// pushes between server instances that share it. Without it, live delivery
// reaches only sockets on the instance that stored the message. It is not part
// of Store, for the same reason MessagePager is not: the handlers type-assert
// for it.
//
// Delivery is best effort. A missed event costs only the push; the message is
// already stored for listMessages.
type LiveBus interface {
	// PublishLive announces e to every subscriber, this instance's included.
	PublishLive(ctx context.Context, e LiveEvent) error
	// SubscribeLive calls fn for each event published from now on, one at a
	// time, until ctx is done. It recovers from transient failures itself and
	// returns only ctx's error.
	SubscribeLive(ctx context.Context, fn func(LiveEvent)) error
}
