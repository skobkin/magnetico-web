package app

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/skobkin/magnetico-web/internal/buildinfo"
	"github.com/skobkin/magnetico-web/internal/schemamig"
	"github.com/skobkin/magnetico-web/internal/schemaset"
	"github.com/skobkin/magnetico-web/opflags"
	"github.com/skobkin/magnetico-web/persistence"
)

// runMigrateSchemaInit implements `magnetico migrate schema-init`: it creates
// the 0.8.0 schema on a fresh database from the versioned migrations, strictly
// non-destructively (legacy databases are refused, never modified), and brings
// an existing 0.8.0 schema up to date.
func runMigrateSchemaInit(opFlags *opflags.SchemaInitOptions) {
	if err := persistence.InitSchemaWith(context.Background(), opFlags.DatabaseURL, cliMigrateOptions()); err != nil {
		log.Fatalln(schemaInitFailureMessage(opFlags.DatabaseURL, err))
	}
	// The redacted URL carries no credentials by construction.
	log.Printf("the database schema on %s is ready (created now or already up to date)",
		redactDatabaseURL(opFlags.DatabaseURL))
}

// cliMigrateOptions are the runner options of the explicit commands: progress
// lines on the standard logger, no bound on the lock wait.
func cliMigrateOptions() schemamig.Options {
	return schemamig.Options{AppVersion: buildinfo.Info().Version, Log: log.Default()}
}

// selectedSets resolves --schema (empty: every schema, in the fixed order).
func selectedSets(schema string) ([]*schemamig.Set, error) {
	if schema == "" {
		return schemaset.All(), nil
	}
	if s := schemaset.Lookup(schema); s != nil {
		return []*schemamig.Set{s}, nil
	}
	var names []string
	for _, s := range schemaset.All() {
		names = append(names, s.Schema())
	}
	return nil, fmt.Errorf("unknown schema %q; known schemas: %s", schema, strings.Join(names, ", "))
}

func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

// schemaStatusJSON is one schema in `migrate schema status --json`.
type schemaStatusJSON struct {
	Schema     string          `json:"schema"`
	State      string          `json:"state"`
	Applied    []appliedJSON   `json:"applied"`
	Pending    []migrationJSON `json:"pending"`
	Unknown    []string        `json:"unknown"`
	Mismatched []string        `json:"mismatched"`
	Missing    []string        `json:"missing"`
	Problem    string          `json:"problem,omitempty"`
}

type appliedJSON struct {
	ID         string `json:"id"`
	AppliedAt  string `json:"applied_at"`
	DurationMS int64  `json:"duration_ms"`
	AppVersion string `json:"app_version"`
	Adopted    bool   `json:"adopted"`
	Checksum   string `json:"checksum"`
}

type migrationJSON struct {
	ID          string `json:"id"`
	Description string `json:"description"`
}

// runMigrateSchemaStatus implements `magnetico migrate schema status`: the
// read-only status of every (or the selected) schema. It exits 0 only when
// every present schema is up to date.
func runMigrateSchemaStatus(o *opflags.SchemaStatusOptions) {
	sets, err := selectedSets(o.Schema)
	if err != nil {
		log.Fatalln("migrate schema status: " + err.Error())
	}
	ctx, stop := signalContext()
	defer stop()
	conn, err := pgx.Connect(ctx, o.DatabaseURL)
	if err != nil {
		log.Fatalf("migrate schema status: database %s. %s", redactDatabaseURL(o.DatabaseURL), controlledErrorDetail(err))
	}
	defer closeQuietly(conn)

	current := true
	var out []schemaStatusJSON
	for _, s := range sets {
		rep, err := schemamig.StatusReadOnly(ctx, conn, s)
		if err != nil {
			log.Fatalf("migrate schema status: %s: %s", s.Schema(), controlledErrorDetail(err))
		}
		js := schemaStatusJSON{Schema: s.Schema(), State: rep.State.String(), Applied: []appliedJSON{}, Pending: []migrationJSON{},
			Unknown: nonNil(rep.Unknown), Mismatched: nonNil(rep.Mismatched), Missing: nonNil(rep.Missing)}
		for _, a := range rep.Applied {
			js.Applied = append(js.Applied, appliedJSON{ID: a.ID, AppliedAt: a.AppliedAt.UTC().Format(time.RFC3339), DurationMS: a.DurationMS,
				AppVersion: a.AppVersion, Adopted: a.Adopted, Checksum: hex.EncodeToString(a.Checksum)})
		}
		for _, m := range rep.Pending {
			js.Pending = append(js.Pending, migrationJSON{ID: m.ID(), Description: m.Description()})
		}
		if rep.State != schemamig.StateAbsent && rep.State != schemamig.StateCurrent {
			current = false
			if err := rep.Err(); err != nil {
				js.Problem = err.Error()
			}
		}
		out = append(out, js)
	}
	if o.JSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(out); err != nil {
			log.Fatalln("migrate schema status: " + err.Error())
		}
	} else {
		for _, js := range out {
			printSchemaStatus(js)
		}
	}
	if !current {
		os.Exit(1)
	}
}

func printSchemaStatus(js schemaStatusJSON) {
	switch js.State {
	case "absent":
		fmt.Printf("%s: absent\n", js.Schema)
		return
	case "adoption pending":
		fmt.Printf("%s: 0.8.0-rc2 schema without migration history (adoption pending)\n", js.Schema)
	default:
		fmt.Printf("%s: %s (%d applied)\n", js.Schema, js.State, len(js.Applied))
	}
	for _, a := range js.Applied {
		adopted := ""
		if a.Adopted {
			adopted = " adopted"
		}
		fmt.Printf("  applied  %s%s (%s, %s)\n", a.ID, adopted, a.AppliedAt, a.AppVersion)
	}
	for _, m := range js.Pending {
		fmt.Printf("  pending  %s (%s)\n", m.ID, m.Description)
	}
	for _, id := range js.Unknown {
		fmt.Printf("  unknown  %s (written by a newer release)\n", id)
	}
	for _, id := range js.Mismatched {
		fmt.Printf("  changed  %s (checksum mismatch)\n", id)
	}
	switch {
	case js.State == "pending" || js.State == "adoption pending":
		// The state line above already says what is pending: only the next step.
		fmt.Printf("  next: %s\n", schemamig.DefaultHint(js.Schema))
	case js.Problem != "":
		fmt.Printf("  %s\n", js.Problem)
	}
}

// initHint names how an absent schema is created.
func initHint(schema string) string {
	switch schema {
	case "magneticod":
		return "create it with `magnetico migrate schema-init`"
	case "magnetico_ingest":
		return "create it with `magnetico migrate ingest-schema-init`"
	case "magnetico_stats":
		return "create it with `magnetico migrate stats-schema-init` (optional: ingest and web start without it)"
	case "magnetico_web":
		return "create it with `magnetico migrate web-schema-init`"
	case "magnetico_migration":
		return "it is created by the first `magnetico migrate torrents` run (an import into a fresh database)"
	}
	return "create it with its schema initialisation command"
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func closeQuietly(conn *pgx.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = conn.Close(ctx)
}

// runMigrateSchemaUp implements `magnetico migrate schema up`: the same runner
// as the services, for the selected (default: every present) schema, in the
// fixed order. Schema initialisation is explicit: a bulk run skips absent
// schemas, and an absent schema selected with --schema fails with its
// initialisation command. A dry run exits non-zero when a schema is refused.
func runMigrateSchemaUp(o *opflags.SchemaUpOptions) {
	sets, err := selectedSets(o.Schema)
	if err != nil {
		log.Fatalln("migrate schema up: " + err.Error())
	}
	ctx, stop := signalContext()
	defer stop()
	conn, err := pgx.Connect(ctx, o.DatabaseURL)
	if err != nil {
		log.Fatalf("migrate schema up: database %s. %s", redactDatabaseURL(o.DatabaseURL), controlledErrorDetail(err))
	}
	var present []*schemamig.Set
	refused := 0
	for _, s := range sets {
		rep, err := schemamig.StatusReadOnly(ctx, conn, s)
		if err != nil {
			closeQuietly(conn)
			log.Fatalf("migrate schema up: %s: %s", s.Schema(), controlledErrorDetail(err))
		}
		switch {
		case rep.State == schemamig.StateAbsent && o.Schema != "":
			closeQuietly(conn)
			log.Fatalln("migrate schema up: " + schemamig.WithHint(rep.Err(), initHint(s.Schema())).Error())
		case rep.State == schemamig.StateAbsent:
			log.Printf("schema migration %s: absent; skipped (%s)", s.Schema(), initHint(s.Schema()))
			continue
		case o.DryRun:
			if rep.State == schemamig.StateRefused {
				refused++
			}
			printUpPlan(rep)
			continue
		}
		present = append(present, s)
	}
	closeQuietly(conn)
	if refused > 0 {
		log.Fatalf("migrate schema up: dry run: %d schema(s) refused; nothing would be migrated there", refused)
	}
	if o.DryRun || len(present) == 0 {
		return
	}
	opts := cliMigrateOptions()
	opts.Wait = o.Wait
	if _, err := schemamig.Migrate(ctx, o.DatabaseURL, present, opts); err != nil {
		log.Fatalln("migrate schema up: " + controlledErrorDetail(err))
	}
}

func printUpPlan(rep *schemamig.Report) {
	label := "schema migration " + rep.Schema + ": dry run:"
	switch rep.State {
	case schemamig.StateCurrent:
		log.Printf("%s up to date (%d migrations); nothing to do", label, len(rep.Applied))
		return
	case schemamig.StateRefused:
		log.Printf("%s refused: %s", label, rep.Err())
		return
	case schemamig.StateAdoptionPending:
		log.Printf("%s would adopt the existing 0.8.0-rc2 schema (after verifying its exact structure)", label)
	}
	for _, m := range rep.Pending {
		log.Printf("%s would apply %s (%s)", label, m.ID(), m.Description())
	}
}

// runMigrateSchemaDown implements `magnetico migrate schema down`: the
// rollback of exactly one named migration, or the history removal of one
// schema reduced to its RC2 baseline. A repeated command is a no-op (exit 0).
func runMigrateSchemaDown(o *opflags.SchemaDownOptions) {
	ctx, stop := signalContext()
	defer stop()
	ro := schemamig.RollbackOptions{Options: cliMigrateOptions(), DryRun: o.DryRun, AllowOtherSessions: o.AllowOtherSessions}
	ro.Wait = o.Wait
	if o.DropHistory {
		sets, err := selectedSets(o.Schema)
		if err != nil {
			log.Fatalln("migrate schema down: " + err.Error())
		}
		if _, err := schemamig.DropHistory(ctx, o.DatabaseURL, sets[0], ro); err != nil {
			log.Fatalln("migrate schema down: " + controlledErrorDetail(err))
		}
		return
	}
	if _, err := schemamig.Rollback(ctx, o.DatabaseURL, schemaset.Registry(), o.Args.ID, ro); err != nil {
		if errors.Is(err, schemamig.ErrUnknownID) {
			log.Fatalln("migrate schema down: " + err.Error())
		}
		log.Fatalln("migrate schema down: " + controlledErrorDetail(err))
	}
}
