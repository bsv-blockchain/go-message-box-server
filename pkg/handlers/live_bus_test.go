package handlers

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-message-box-server/pkg/livesocket"
	"github.com/bsv-blockchain/go-message-box-server/pkg/storage"
)

// memBus is an in-memory storage.LiveBus that several Servers share, standing
// in for one MongoDB that several instances watch.
type memBus struct {
	mu        sync.Mutex
	subs      []chan storage.LiveEvent
	published []storage.LiveEvent
	ready     chan struct{} // gets a value each time a subscriber is registered
}

func newMemBus() *memBus { return &memBus{ready: make(chan struct{}, 8)} }

func (b *memBus) PublishLive(_ context.Context, e storage.LiveEvent) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.published = append(b.published, e)
	for _, c := range b.subs {
		c <- e
	}
	return nil
}

func (b *memBus) SubscribeLive(ctx context.Context, fn func(storage.LiveEvent)) error {
	c := make(chan storage.LiveEvent, 64)
	b.mu.Lock()
	b.subs = append(b.subs, c)
	b.mu.Unlock()
	b.ready <- struct{}{}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case e := <-c:
			fn(e)
		}
	}
}

func (b *memBus) events() []storage.LiveEvent {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]storage.LiveEvent(nil), b.published...)
}

// busStore is a Store that is also a LiveBus.
type busStore struct {
	storage.Store
	*memBus
}

// newBusInstance serves one instance over store, running its bus until the
// test ends. Instances built over the same store model replicas of one
// deployment.
func newBusInstance(t *testing.T, store storage.Store) (*Server, string) {
	t.Helper()
	srv := &Server{Store: store}
	srv.wallet, _ = newProtoWallet(t)
	io := livesocket.NewServer(livesocket.Options{})
	t.Cleanup(func() { io.Close(nil) })
	srv.AttachWebSockets(io, livesocket.NewRegistry(livesocket.DefaultLimits()))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { srv.RunLiveBus(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	if bs, ok := store.(busStore); ok {
		select { // subscribed before the test publishes anything
		case <-bs.ready:
		case <-time.After(5 * time.Second):
			t.Fatal("RunLiveBus never subscribed")
		}
	}
	mux := http.NewServeMux()
	mux.Handle(livesocket.Path, io.ServeHandler(nil))
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return srv, ts.URL
}

func newSharedBusStore(t *testing.T) busStore {
	t.Helper()
	fs := newFakeStore()
	if err := fs.EnsureSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	return busStore{Store: fs, memBus: newMemBus()}
}

// A send stored by instance A reaches the recipient's socket on instance B.
func TestLiveBus_CrossInstancePush(t *testing.T) {
	store := newSharedBusStore(t)
	srvA, _ := newBusInstance(t, store)
	_, urlB := newBusInstance(t, store)

	alice := dialLive(t, urlB)
	alice.authenticate()
	room := alice.identity + "-" + liveBox
	alice.emit("joinRoom", room)
	alice.expect("joinedRoom")

	_, bob := newProtoWallet(t)
	wantStatus(t, postSendMessage(t, srvA, bob, alice.identity, "m-x"), 200, "")
	wantFields(t, "push via B", alice.expect("sendMessage-"+room),
		map[string]any{"sender": bob, "messageId": "m-x", "body": "ciphertext"})
	alice.expectNothing(time.Second)
}

// The instance that stored the message pushes once: directly, not again when
// its own event comes back over the bus.
func TestLiveBus_OwnOriginPushedOnce(t *testing.T) {
	store := newSharedBusStore(t)
	srvA, urlA := newBusInstance(t, store)
	newBusInstance(t, store) // a second subscriber, to prove events flow

	alice := dialLive(t, urlA)
	alice.authenticate()
	room := alice.identity + "-" + liveBox
	alice.emit("joinRoom", room)
	alice.expect("joinedRoom")

	_, bob := newProtoWallet(t)
	wantStatus(t, postSendMessage(t, srvA, bob, alice.identity, "m-own"), 200, "")
	alice.expect("sendMessage-" + room)
	alice.expectNothing(time.Second)

	evs := store.events()
	if len(evs) != 1 || evs[0].Origin != srvA.origin || evs[0].MessageID != "m-own" {
		t.Fatalf("published %+v; want one m-own event from origin %q", evs, srvA.origin)
	}
}

// A paid send is not pushed locally, so it is not published either.
func TestLiveBus_PaidSendNotPublished(t *testing.T) {
	store := newSharedBusStore(t)
	srvA, _ := newBusInstance(t, store)
	_, alice := newProtoWallet(t)
	_, bob := newProtoWallet(t)

	paid := mustMarshal(t, map[string]any{
		"message": map[string]any{"recipient": alice, "messageBox": liveBox, "messageId": "m-paid", "body": "paid"},
		"payment": map[string]any{"description": "fee"},
	})
	w := httptest.NewRecorder()
	srvA.sendMessage(w, httptest.NewRequestWithContext(t.Context(), "POST", "/sendMessage", bytes.NewReader(paid)), bob)
	wantStatus(t, w, 200, "")
	time.Sleep(200 * time.Millisecond)
	if evs := store.events(); len(evs) != 0 {
		t.Fatalf("published %+v; want nothing for a paid send", evs)
	}
}

// Without a bus in the store, RunLiveBus returns at once and sends still push
// locally.
func TestLiveBus_NoBusIsLocalOnly(t *testing.T) {
	srv, _ := newLiveServer(t, livesocket.DefaultLimits())
	done := make(chan struct{})
	go func() { srv.RunLiveBus(context.Background()); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("RunLiveBus blocked with no bus")
	}
	if srv.bus != nil {
		t.Fatal("bus set on a store that is not a LiveBus")
	}
}
