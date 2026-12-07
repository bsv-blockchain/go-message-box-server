package mongostore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/bsv-blockchain/go-message-box-server/pkg/storage"
)

var _ storage.LiveBus = (*Store)(nil)

// liveStores returns two stores on one database, as two instances of one
// deployment would be: a has the schema applied, b connects to it as is.
// It skips unless MONGO_TEST_URI points at a replica set.
func liveStores(t *testing.T) (a, b *Store) {
	t.Helper()
	uri := os.Getenv("MONGO_TEST_URI")
	if uri == "" {
		t.Skip("MONGO_TEST_URI not set")
	}
	database := os.Getenv("MONGO_TEST_DATABASE")
	if database == "" {
		database = "messagebox_test"
	}
	a = newMongo(t, uri, database).(*Store)
	var hello bson.M
	if err := a.client.Database("admin").RunCommand(context.Background(), bson.D{{Key: "hello", Value: 1}}).Decode(&hello); err != nil {
		t.Fatal(err)
	}
	if hello["setName"] == nil {
		t.Skip("MONGO_TEST_URI is not a replica set; change streams need one")
	}
	b, err := New(context.Background(), uri, database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return a, b
}

// subscribe runs b.SubscribeLive until the test ends and returns its events.
// It publishes warm-up events from a until one arrives, so the stream is known
// to be open before the test's own publishes, and drains them.
func subscribe(t *testing.T, a, b *Store) <-chan storage.LiveEvent {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	got := make(chan storage.LiveEvent, 64)
	done := make(chan error, 1)
	go func() { done <- b.SubscribeLive(ctx, func(e storage.LiveEvent) { got <- e }) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("SubscribeLive returned %v, want context.Canceled", err)
		}
	})

	deadline := time.After(15 * time.Second)
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		if err := a.PublishLive(ctx, storage.LiveEvent{Origin: "warmup"}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-got:
			for {
				select {
				case <-got:
				case <-time.After(500 * time.Millisecond):
					return got
				}
			}
		case <-tick.C:
		case <-deadline:
			t.Fatal("change stream never delivered a warm-up event")
		}
	}
}

// expectEvent returns the next event that is not a late warm-up.
func expectEvent(t *testing.T, got <-chan storage.LiveEvent, within time.Duration) storage.LiveEvent {
	t.Helper()
	deadline := time.After(within)
	for {
		select {
		case e := <-got:
			if e.Origin == "warmup" {
				continue
			}
			return e
		case <-deadline:
			t.Fatal("no live event")
			return storage.LiveEvent{}
		}
	}
}

func TestLiveBus_Mongo_RoundTrip(t *testing.T) {
	a, b := liveStores(t)
	got := subscribe(t, a, b)

	want := storage.LiveEvent{Origin: "inst-a", Sender: "bob", Recipient: "alice", MessageBox: "inbox", MessageID: "m-1", Body: "hi"}
	if err := a.PublishLive(context.Background(), want); err != nil {
		t.Fatal(err)
	}
	if e := expectEvent(t, got, 5*time.Second); e != want {
		t.Fatalf("got %+v, want %+v", e, want)
	}
}

// The client's operation timeout (opTimeout) must not end an idle stream: the
// first event after a quiet spell longer than it still arrives.
func TestLiveBus_Mongo_SurvivesIdle(t *testing.T) {
	if testing.Short() {
		t.Skip("waits out opTimeout")
	}
	a, b := liveStores(t)
	got := subscribe(t, a, b)

	time.Sleep(opTimeout + 2*time.Second)
	if err := a.PublishLive(context.Background(), storage.LiveEvent{MessageID: "after-idle"}); err != nil {
		t.Fatal(err)
	}
	if e := expectEvent(t, got, 5*time.Second); e.MessageID != "after-idle" {
		t.Fatalf("got %+v, want after-idle", e)
	}
	if n := b.liveRestarts.Load(); n != 0 {
		t.Fatalf("stream reopened %d times while idle; opTimeout is ending it", n)
	}
}

func TestLiveBus_Mongo_TTLIndex(t *testing.T) {
	a, _ := liveStores(t)
	cur, err := a.db.Collection(liveEventsColl).Indexes().List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var idx []bson.M
	if err := cur.All(context.Background(), &idx); err != nil {
		t.Fatal(err)
	}
	for _, i := range idx {
		if ttl, ok := i["expireAfterSeconds"]; ok {
			if n, _ := ttl.(int32); time.Duration(n)*time.Second != liveEventTTL {
				t.Fatalf("TTL %v, want %v", ttl, liveEventTTL)
			}
			return
		}
	}
	t.Fatalf("no TTL index on %s: %v", liveEventsColl, idx)
}

func TestIsHistoryLost(t *testing.T) {
	if !isHistoryLost(mongo.CommandError{Code: 286, Name: "ChangeStreamHistoryLost"}) {
		t.Fatal("code 286 not treated as history lost")
	}
	if isHistoryLost(mongo.CommandError{Code: 6, Name: "HostUnreachable"}) {
		t.Fatal("code 6 treated as history lost")
	}
}

func TestIsNotReplicaSet(t *testing.T) {
	if !isNotReplicaSet(mongo.CommandError{Code: 40573, Name: "Location40573"}) {
		t.Fatal("code 40573 not treated as a standalone server")
	}
	if isNotReplicaSet(mongo.CommandError{Code: 286}) {
		t.Fatal("code 286 treated as a standalone server")
	}
}

func TestNextLiveDelay(t *testing.T) {
	d := liveRetryDelay
	for range 10 {
		d = nextLiveDelay(d)
	}
	if d != liveMaxRetryDelay {
		t.Fatalf("delay after 10 failures = %v, want the cap %v", d, liveMaxRetryDelay)
	}
	if got := nextLiveDelay(liveRetryDelay); got != 2*liveRetryDelay {
		t.Fatalf("second delay = %v, want %v", got, 2*liveRetryDelay)
	}
}

// A failed TTL restore is retried until the index exists. The stream reopens
// without waiting for that, and the later success is not another restart: the
// second CreateOne blocks until the reopened stream is up, so a repair that
// ran inside the stream loop would deadlock.
func TestSubscribeLive_RetriesTTLIndexWithoutRestart(t *testing.T) {
	opened := make(chan struct{})
	repaired := make(chan struct{})
	var creates atomic.Int32
	var watches atomic.Int32

	s := &Store{
		liveWatch: func(ctx context.Context, _ *bson.Raw, _ func(storage.LiveEvent)) error {
			if watches.Add(1) == 1 {
				return errStreamInvalidated
			}
			close(opened)
			<-ctx.Done()
			return ctx.Err()
		},
		liveIndexCreate: func(ctx context.Context) error {
			if creates.Add(1) == 1 {
				return errors.New("createIndexes failed")
			}
			select {
			case <-opened:
			case <-ctx.Done():
				return ctx.Err()
			}
			close(repaired)
			return nil
		},
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.SubscribeLive(ctx, func(storage.LiveEvent) {}) }()

	within := liveRetryDelay + 3*time.Second
	select {
	case <-opened:
	case <-time.After(within):
		t.Fatal("stream did not reopen while the TTL index repair was still pending")
	}
	select {
	case <-repaired:
	case <-time.After(within):
		t.Fatal("TTL index repair was not retried after the first CreateOne failed")
	}
	if n := creates.Load(); n != 2 {
		t.Fatalf("CreateOne calls = %d, want 2 (one failure, then a repair)", n)
	}
	if n := watches.Load(); n != 2 {
		t.Fatalf("streams = %d, want 2 (the drop, then one reopen)", n)
	}
	if n := s.liveRestarts.Load(); n != 1 {
		t.Fatalf("restarts = %d, want 1", n)
	}

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("SubscribeLive returned %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SubscribeLive did not return after cancel")
	}
}

// SubscribeLive returns only once the TTL index repair it started has stopped:
// the server closes the store as soon as the bus returns, so nothing of the
// subscription may still be running against it.
func TestSubscribeLive_WaitsForTTLIndexRepair(t *testing.T) {
	entered := make(chan struct{})
	var repairStopped atomic.Bool
	var watches atomic.Int32
	s := &Store{
		liveWatch: func(ctx context.Context, _ *bson.Raw, _ func(storage.LiveEvent)) error {
			if watches.Add(1) == 1 {
				return errStreamInvalidated
			}
			<-ctx.Done()
			return ctx.Err()
		},
		liveIndexCreate: func(ctx context.Context) error {
			close(entered)
			<-ctx.Done()
			// A CreateOne takes a moment to notice the cancel.
			time.Sleep(100 * time.Millisecond)
			repairStopped.Store(true)
			return ctx.Err()
		},
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.SubscribeLive(ctx, func(storage.LiveEvent) {}) }()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("TTL index repair did not start")
	}

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("SubscribeLive returned %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SubscribeLive did not return after cancel")
	}
	if !repairStopped.Load() {
		t.Fatal("SubscribeLive returned while its TTL index repair was still running")
	}
}

// A drop while CreateOne is in flight has to stay pending: that call may have
// indexed the collection that was just dropped, and no second loop is started.
func TestLiveIndexRepair_RetriesDropDuringCreate(t *testing.T) {
	var repairs sync.WaitGroup
	started := make(chan struct{})
	release := make(chan struct{})
	var creates atomic.Int32
	s := &Store{
		liveIndexCreate: func(context.Context) error {
			if creates.Add(1) == 1 {
				close(started)
				<-release
			}
			return nil
		},
	}
	s.restoreLiveEventsIndex(t.Context(), &repairs)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("TTL index repair did not start")
	}
	s.restoreLiveEventsIndex(t.Context(), &repairs)
	close(release)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.liveIndex.mu.Lock()
		running := s.liveIndex.running
		s.liveIndex.mu.Unlock()
		if !running && creates.Load() >= 2 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("CreateOne calls = %d, want a second repair after the drop", creates.Load())
}

// The repair stops with the subscriber. A CreateOne that fails for good must
// not keep retrying after ctx ends.
func TestLiveIndexRepair_StopsWhenContextEnds(t *testing.T) {
	var repairs sync.WaitGroup
	entered := make(chan struct{})
	release := make(chan struct{})
	var creates atomic.Int32
	s := &Store{
		liveIndexCreate: func(context.Context) error {
			if creates.Add(1) == 1 {
				close(entered)
			}
			<-release
			return errors.New("createIndexes failed")
		},
	}

	ctx, cancel := context.WithCancel(t.Context())
	s.restoreLiveEventsIndex(ctx, &repairs)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("TTL index repair did not start")
	}
	cancel()
	close(release)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.liveIndex.mu.Lock()
		running := s.liveIndex.running
		s.liveIndex.mu.Unlock()
		if !running {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("TTL index repair still running after cancel")
}

// Dropping live_events invalidates every stream on it. A subscriber must come
// back on the new collection rather than resume, forever, into the drop.
func TestLiveBus_Mongo_RecoversFromDrop(t *testing.T) {
	a, b := liveStores(t)
	got := subscribe(t, a, b)
	ctx := context.Background()

	if err := a.db.Collection(liveEventsColl).Drop(ctx); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(20 * time.Second)
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		if err := a.PublishLive(ctx, storage.LiveEvent{MessageID: "after-drop"}); err != nil {
			t.Fatal(err)
		}
		select {
		case e := <-got:
			if e.MessageID == "after-drop" {
				// The repair runs beside the reopened stream, not before it,
				// so the index can land just after the first event does.
				restored := time.Now().Add(5 * time.Second)
				for {
					ttl, err := hasTTLIndex(ctx, a)
					if err != nil {
						t.Fatal(err)
					}
					if ttl {
						return
					}
					if time.Now().After(restored) {
						t.Fatal("TTL index not restored on the re-created collection")
					}
					time.Sleep(100 * time.Millisecond)
				}
			}
		case <-tick.C:
		case <-deadline:
			t.Fatalf("no event delivered in 20s after dropping %s; restarts=%d", liveEventsColl, b.liveRestarts.Load())
		}
	}
}

// The planned reopen at the stream's lifetime must not lose events published
// around it, and is not a restart.
func TestLiveBus_Mongo_RecycleIsLossless(t *testing.T) {
	a, b := liveStores(t)
	b.liveLifetime = time.Second
	got := subscribe(t, a, b)
	ctx := context.Background()

	const n = 80 // 50 ms apart: about four recycles
	for i := range n {
		if err := a.PublishLive(ctx, storage.LiveEvent{MessageID: fmt.Sprint(i)}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	seen := map[string]bool{}
	for len(seen) < n {
		seen[expectEvent(t, got, 5*time.Second).MessageID] = true
	}
	if r := b.liveRestarts.Load(); r != 0 {
		t.Fatalf("restarts = %d across planned recycles, want 0", r)
	}
}

// An idle stream still moves its resume point (the post-batch resume token),
// so a reopen resumes from where the stream was, not from its last event or
// from "now".
func TestWatchLive_AdvancesTokenWhenIdle(t *testing.T) {
	a, _ := liveStores(t)
	a.liveLifetime = 2 * time.Second
	var token bson.Raw
	err := a.watchLive(context.Background(), &token, func(storage.LiveEvent) { t.Error("no event expected") })
	if !errors.Is(err, errStreamRecycled) {
		t.Fatalf("watchLive = %v, want errStreamRecycled", err)
	}
	if token == nil {
		t.Fatal("resume token not advanced on an idle stream")
	}
}

func hasTTLIndex(ctx context.Context, s *Store) (bool, error) {
	cur, err := s.db.Collection(liveEventsColl).Indexes().List(ctx)
	if err != nil {
		return false, err
	}
	var idx []bson.M
	if err := cur.All(ctx, &idx); err != nil {
		return false, err
	}
	for _, i := range idx {
		if _, ok := i["expireAfterSeconds"]; ok {
			return true, nil
		}
	}
	return false, nil
}
