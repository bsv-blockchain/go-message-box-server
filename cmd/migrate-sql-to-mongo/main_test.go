package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/bsv-blockchain/go-message-box-server/pkg/storage"
	"github.com/bsv-blockchain/go-message-box-server/pkg/storage/mongostore"
)

// Bad flags exit 1 before anything is opened.
func TestRun_FlagValidation(t *testing.T) {
	for _, env := range []string{"SOURCE_DSN", "MONGO_URI", "MONGO_DATABASE"} {
		t.Setenv(env, "")
	}
	full := []string{"-source-dsn", "x", "-mongo-uri", "mongodb://127.0.0.1:1", "-mongo-database", "d"}
	for name, args := range map[string][]string{
		"no flags":       nil,
		"no source DSN":  {"-mongo-uri", "mongodb://127.0.0.1:1", "-mongo-database", "d"},
		"no mongo URI":   {"-source-dsn", "x", "-mongo-database", "d"},
		"no database":    {"-source-dsn", "x", "-mongo-uri", "mongodb://127.0.0.1:1"},
		"unknown driver": append([]string{"-source-driver", "mysql"}, full...),
		"unknown flag":   append([]string{"-bogus"}, full...),
	} {
		if got := run(args); got != 1 {
			t.Errorf("%s: exit %d, want 1", name, got)
		}
	}
}

// The environment stands in for the flags.
func TestRun_FlagsFromEnvironment(t *testing.T) {
	t.Setenv("SOURCE_DSN", filepath.Join(t.TempDir(), "missing", "source.db"))
	t.Setenv("MONGO_URI", "mongodb://127.0.0.1:1")
	t.Setenv("MONGO_DATABASE", "d")
	// Past validation, it fails opening a source in a missing directory: still 1,
	// but from the ping, not from the flags.
	if got := run([]string{"-source-driver", "sqlite3"}); got != 1 {
		t.Errorf("exit %d, want 1", got)
	}
}

// Against MongoDB: 0 with nothing conflicting, also on a second run; 2 when
// the target holds a different message under a source message's ID.
func TestRun_ExitStatus(t *testing.T) {
	uri := os.Getenv("MONGO_TEST_URI")
	if uri == "" {
		t.Skip("MONGO_TEST_URI not set")
	}
	ctx := context.Background()
	const database = "migrate_sql_to_mongo_run_test"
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

	path := filepath.Join(t.TempDir(), "source.db")
	seedSource(t, "sqlite3", path)
	args := []string{"-source-driver", "sqlite3", "-source-dsn", path, "-mongo-uri", uri, "-mongo-database", database}

	drop()
	t.Cleanup(drop)
	if got := run(args); got != 0 {
		t.Errorf("dry run into an empty target: exit %d, want 0", got)
	}
	if got := run(append(args, "-apply")); got != 0 {
		t.Errorf("apply into an empty target: exit %d, want 0", got)
	}
	if got := run(append(args, "-apply")); got != 0 {
		t.Errorf("second apply: exit %d, want 0", got)
	}

	drop()
	dst, err := mongostore.New(ctx, uri, database)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dst.Close() }()
	if err = dst.EnsureSchema(ctx); err != nil {
		t.Fatal(err)
	}
	if err = dst.InsertMessage(ctx, storage.NewMessage{MessageID: "m-2", Recipient: alice, MessageBox: "mandate", Sender: bob, Body: `"other"`}); err != nil {
		t.Fatal(err)
	}
	if got := run(args); got != 2 {
		t.Errorf("dry run with a conflicting message: exit %d, want 2", got)
	}
	if got := run(append(args, "-apply")); got != 2 {
		t.Errorf("apply with a conflicting message: exit %d, want 2", got)
	}
}
