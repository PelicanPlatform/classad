package dbrpc

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/db"
)

// Every request with an authorization check, run at each session level an HTCondor front end
// serves: READ, WRITE, ADMINISTRATOR and DAEMON. In HTCondor neither ADMINISTRATOR nor DAEMON
// implies the other; operator maintenance accepts both, and the DAEMON-only requests refuse an
// ADMINISTRATOR peer. TestAuthzTablesCoverDispatch keeps this table complete.

// authzSessionLevels are the ServeOptions an HTCondor front end serves each level with.
var authzSessionLevels = []struct {
	name string
	opts ServeOptions
}{
	{"READ", ServeOptions{ReadOnly: true}},
	{"WRITE", ServeOptions{}},
	{"ADMINISTRATOR", ServeOptions{Administrator: true}},
	{"DAEMON", ServeOptions{Privileged: true, IncludePrivate: true}},
}

// authzFixture is a server over an encrypted catalog (unless plain) holding a mutable table
// "t", an archive "h", an exporter "ex" with state, and a snapshot of "t" to restore.
type authzFixture struct {
	s    *Server
	snap []byte
}

func newAuthzFixture(t *testing.T, plain bool) *authzFixture {
	t.Helper()
	cfg := db.CatalogConfig{Dir: t.TempDir()}
	if !plain {
		cfg.PoolKeys = []db.KEK{{ID: "POOL", Material: []byte("authz-levels-test-pool-key-material")}}
	}
	cat, err := db.OpenCatalogConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	d, err := cat.CreateTable("t")
	if err != nil {
		t.Fatal(err)
	}
	tx := d.Begin()
	for _, k := range []string{"a", "b", "c"} {
		tx.NewClassAd(k, mustAd(t, "N = 1\nOwner = \"alice\"\nRegion = \"east\""))
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	a, err := cat.CreateArchiveTable("h", db.ArchiveConfig{})
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err = a.AppendOld("ClusterId = 1\nOwner = \"alice\"\nN = 1"); err != nil {
			t.Fatal(err)
		}
	}
	if err = cat.CreateExporter(db.ExporterDef{Name: "ex", Kind: "kafka",
		Config: json.RawMessage(`{"brokers":["b:9092"],"topic":"t"}`)}); err != nil {
		t.Fatal(err)
	}
	if err = cat.SaveExporterState("ex", []byte("offset=1")); err != nil {
		t.Fatal(err)
	}
	var snap bytes.Buffer
	if err = d.Snapshot(&snap); err != nil {
		t.Fatal(err)
	}
	f := &authzFixture{s: NewServerCatalog(cat), snap: snap.Bytes()}
	f.s.EnableQueryStats(QueryStatsOptions{})
	t.Cleanup(func() { f.s.Close(); cat.Close() })
	return f
}

func (f *authzFixture) serve(t *testing.T, opts ServeOptions) *Client {
	t.Helper()
	cconn, sconn := netPipe()
	go func() { _ = f.s.ServeConnOpts(sconn, opts) }()
	c := NewClient(cconn)
	t.Cleanup(func() { c.Close() })
	return c
}

// authzRow is one gated request. need is "operator" (ADMINISTRATOR or DAEMON) or "daemon".
// subject is how its refusal names it. plain runs it against an unencrypted catalog.
// domainErr, if set, is an error the request may return once authorized, because the fixture
// is too small for it to do its work.
type authzRow struct {
	name      string
	subject   string
	need      string
	plain     bool
	domainErr string
	run       func(ctx context.Context, c *Client) error
}

// adminRow is an admin action on table ("t" or the archive "h").
func adminRow(action, need, table string, args ...string) authzRow {
	kind := "table"
	if table == "h" {
		kind = "archive"
	}
	return authzRow{
		name:    "admin " + action + " on " + kind,
		subject: `admin action "` + action + `"`,
		need:    need,
		run: func(ctx context.Context, c *Client) error {
			_, err := c.AdminTable(ctx, table, action, args...)
			return err
		},
	}
}

// retrainRow is codec.retrain on table: ZSTD refuses to train a dictionary on a sample as small
// as the fixture's, after authorization.
func retrainRow(table string) authzRow {
	r := adminRow("codec.retrain", "operator", table)
	r.domainErr = "literals found"
	return r
}

// authzRows lists every request with an authorization check and the level it needs.
func authzRows() []authzRow {
	rows := []authzRow{
		// Mutable-table admin actions.
		adminRow("index.add.categorical", "operator", "t", "Owner"),
		adminRow("index.add.value", "operator", "t", "N"),
		adminRow("index.drop", "operator", "t", "N"),
		adminRow("index.add.text", "operator", "t", "Owner"),
		adminRow("index.drop.text", "operator", "t", "Owner"),
		adminRow("index.reindex", "operator", "t"),
		adminRow("hot.add", "operator", "t", "N"),
		adminRow("hot.refresh", "operator", "t", "1000", "8"),
		adminRow("analyze", "operator", "t"),
		adminRow("compact", "operator", "t"),
		adminRow("rewrite", "operator", "t"),
		retrainRow("t"),
		adminRow("schema.fit", "operator", "t"),
		adminRow("schema.groups", "operator", "t"),
		adminRow("schema.groups.agree", "operator", "t"),
		adminRow("schema.rebuild", "operator", "t"),
		adminRow("schema.require", "operator", "t"),
		adminRow("schema.require.add", "operator", "t", "N"),
		adminRow("schema.require.drop", "operator", "t", "N"),
		adminRow("timetravel.enable", "operator", "t", "60"),
		adminRow("timetravel.disable", "operator", "t"),
		adminRow("truncate", "operator", "t"),
		adminRow("encrypt.set", "daemon", "t", "Region"),
		adminRow("backup.key", "daemon", "t"),

		// Archive admin actions.
		adminRow("index.add.categorical", "operator", "h", "Owner"),
		adminRow("index.add.value", "operator", "h", "N"),
		adminRow("index.drop", "operator", "h", "N"),
		adminRow("index.add.text", "operator", "h", "Owner"),
		adminRow("index.drop.text", "operator", "h", "Owner"),
		adminRow("index.reindex", "operator", "h"),
		adminRow("hot.add", "operator", "h", "N"),
		adminRow("hot.refresh", "operator", "h", "1000", "8"),
		adminRow("analyze", "operator", "h"),
		adminRow("rewrite", "operator", "h"),
		retrainRow("h"),
		adminRow("schema.fit", "operator", "h"),
		adminRow("schema.groups", "operator", "h"),
		adminRow("schema.groups.agree", "operator", "h"),
		adminRow("schema.rebuild", "operator", "h"),
		adminRow("schema.require", "operator", "h"),
		adminRow("schema.require.add", "operator", "h", "N"),
		adminRow("schema.require.drop", "operator", "h", "N"),
		adminRow("retention.set", "operator", "h", "100", "1GiB"),
		adminRow("rotate", "operator", "h"),
		adminRow("truncate", "operator", "h"),
		adminRow("encrypt.set", "daemon", "h", "Region"),

		// An action no table type has: a peer below operator level must not learn that.
		{name: "admin unknown action", subject: `admin action "no.such.action"`, need: "operator",
			run: func(ctx context.Context, c *Client) error {
				_, err := c.AdminTable(ctx, "t", "no.such.action")
				if err != nil && strings.Contains(err.Error(), "unknown admin action") {
					return nil // authorized; the dispatch then refuses the name
				}
				return err
			}},

		{name: "ConvertTableToMemory", subject: "ConvertTableToMemory", need: "operator",
			run: func(ctx context.Context, c *Client) error { return c.ConvertTableToMemory(ctx, "t") }},
		{name: "snapshot of an encrypted table", subject: "snapshot", need: "operator",
			run: func(ctx context.Context, c *Client) error {
				return c.SnapshotTable(ctx, "t", &bytes.Buffer{})
			}},
		{name: "snapshot of an unencrypted table", subject: "snapshot", need: "daemon", plain: true,
			run: func(ctx context.Context, c *Client) error {
				return c.SnapshotTable(ctx, "t", &bytes.Buffer{})
			}},
		{name: "resetting query statistics", subject: "resetting query statistics", need: "operator",
			run: func(ctx context.Context, c *Client) error {
				_, err := c.ResetQueryStats(ctx, "")
				return err
			}},

		{name: "CreateExporter", subject: "CreateExporter", need: "daemon",
			run: func(ctx context.Context, c *Client) error {
				return c.CreateExporter(ctx, db.ExporterDef{Name: "ex2", Kind: "kafka",
					Config: json.RawMessage(`{"brokers":["b:9092"],"topic":"t2"}`)})
			}},
		{name: "DropExporter", subject: "DropExporter", need: "daemon",
			run: func(ctx context.Context, c *Client) error { return c.DropExporter(ctx, "ex") }},
		{name: "GetExporter", subject: "GetExporter", need: "daemon",
			run: func(ctx context.Context, c *Client) error {
				_, _, err := c.GetExporter(ctx, "ex")
				return err
			}},
		{name: "PutExporterState", subject: "PutExporterState", need: "daemon",
			run: func(ctx context.Context, c *Client) error {
				return c.PutExporterState(ctx, "ex", []byte("offset=2"))
			}},
		{name: "GetExporterState", subject: "GetExporterState", need: "daemon",
			run: func(ctx context.Context, c *Client) error {
				_, _, err := c.GetExporterState(ctx, "ex")
				return err
			}},
	}
	// restore needs the fixture's snapshot, so it is built per fixture in the test.
	return rows
}

// TestMaintenanceAuthorizationByLevel runs every gated request at every session level and
// checks it is allowed or refused per the split: operator maintenance at ADMINISTRATOR or
// DAEMON, the rest at DAEMON alone, nothing at READ or WRITE. A refusal must name the levels
// that would have been accepted.
func TestMaintenanceAuthorizationByLevel(t *testing.T) {
	rows := append(authzRows(), authzRow{name: "restore", subject: "restore", need: "operator"})
	for _, row := range rows {
		for _, lvl := range authzSessionLevels {
			t.Run(row.name+"/"+lvl.name, func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				f := newAuthzFixture(t, row.plain)
				c := f.serve(t, lvl.opts)
				run := row.run
				if row.name == "restore" {
					run = func(ctx context.Context, c *Client) error {
						return c.RestoreTable(ctx, "t", bytes.NewReader(f.snap))
					}
				}
				err := run(ctx, c)

				var allowed bool
				var levels string
				switch row.need {
				case "operator":
					allowed = lvl.name == "ADMINISTRATOR" || lvl.name == "DAEMON"
					levels = "ADMINISTRATOR or DAEMON"
				case "daemon":
					allowed = lvl.name == "DAEMON"
					levels = "DAEMON"
				default:
					t.Fatalf("row %q: need %q", row.name, row.need)
				}
				refusal := row.subject + " requires " + levels + " authorization"

				switch {
				case allowed:
					if err != nil && (row.domainErr == "" || !strings.Contains(err.Error(), row.domainErr)) {
						t.Fatalf("%s at %s: err = %v, want it allowed", row.name, lvl.name, err)
					}
				case err == nil:
					t.Fatalf("%s at %s: allowed, want %q", row.name, lvl.name, refusal)
				case lvl.opts.ReadOnly && strings.Contains(err.Error(), "read-only"):
					// A READ session is turned away from a mutating request before its level
					// is consulted.
				case !strings.Contains(err.Error(), refusal):
					t.Fatalf("%s at %s: err = %v, want %q", row.name, lvl.name, err, refusal)
				}
			})
		}
	}
}
