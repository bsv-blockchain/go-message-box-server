// Command migrate-sql-to-mongo copies a MessageBox server's records from its
// SQL database (PostgreSQL or SQLite, in sqlstore's schema) into a MongoDB
// one: messages, permissions and device registrations, with their original
// timestamps. Delivery fees are compared and reported, never written.
//
// It never overwrites. A record whose key already exists in MongoDB is
// counted as "same" when it matches and "conflict" when it does not, and the
// MongoDB one is kept either way. A second run inserts nothing.
//
// It is a dry run unless -apply is given: then it only reads both sides and
// prints what it would do. The source is read in one read-only transaction.
//
//	migrate-sql-to-mongo -source-driver postgres -source-dsn "$SOURCE_DSN" \
//	  -mongo-uri "$MONGO_URI" -mongo-database messagebox_mainnet [-apply]
//
// Exit status: 0 when nothing conflicts, 2 when a message or permission
// conflicts (the rest is still imported), 1 on error.
package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	_ "github.com/lib/pq"           // registers the "postgres" database/sql driver
	_ "github.com/mattn/go-sqlite3" // registers the "sqlite3" database/sql driver

	"github.com/bsv-blockchain/go-message-box-server/pkg/storage/mongostore"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	fs := flag.NewFlagSet("migrate-sql-to-mongo", flag.ContinueOnError)
	driver := fs.String("source-driver", "postgres", `source database/sql driver: "postgres" or "sqlite3"`)
	dsn := fs.String("source-dsn", os.Getenv("SOURCE_DSN"), "source DSN (default $SOURCE_DSN)")
	mongoURI := fs.String("mongo-uri", os.Getenv("MONGO_URI"), "target MongoDB URI (default $MONGO_URI)")
	mongoDB := fs.String("mongo-database", os.Getenv("MONGO_DATABASE"), "target database (default $MONGO_DATABASE)")
	apply := fs.Bool("apply", false, "write to MongoDB; without it, only report what would be written")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	if *dsn == "" || *mongoURI == "" || *mongoDB == "" {
		fmt.Fprintln(os.Stderr, "migrate-sql-to-mongo: -source-dsn, -mongo-uri and -mongo-database are required (or SOURCE_DSN, MONGO_URI, MONGO_DATABASE)")
		return 1
	}
	if *driver != "postgres" && *driver != "sqlite3" {
		fmt.Fprintf(os.Stderr, "migrate-sql-to-mongo: unknown -source-driver %q\n", *driver)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	src, err := sql.Open(*driver, *dsn)
	if err != nil {
		fmt.Fprintln(os.Stderr, "open source:", err)
		return 1
	}
	defer func() { _ = src.Close() }()
	if perr := src.PingContext(ctx); perr != nil {
		fmt.Fprintln(os.Stderr, "ping source:", perr)
		return 1
	}

	dst, err := mongostore.New(ctx, *mongoURI, *mongoDB)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() { _ = dst.Close() }()
	if *apply {
		// The indexes the import relies on for duplicate detection. A dry run
		// skips this: it writes nothing, not even indexes.
		if serr := dst.EnsureSchema(ctx); serr != nil {
			fmt.Fprintln(os.Stderr, "ensure target schema:", serr)
			return 1
		}
	}

	mode := "dry run: nothing written"
	if *apply {
		mode = "applying"
	}
	_, _ = fmt.Fprintf(os.Stdout, "migrate-sql-to-mongo: %s (source %s, target %s)\n", mode, *driver, *mongoDB)

	r, err := migrate(ctx, src, *driver == "postgres", dst, *apply)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	r.write(os.Stdout, *apply)
	if n := r.conflicts(); n > 0 {
		fmt.Fprintf(os.Stderr, "%d conflicting record(s): the target's were kept\n", n)
		return 2
	}
	return 0
}
