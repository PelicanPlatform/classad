package db

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/PelicanPlatform/classad/collections"
)

// A Catalog is a set of named tables, each an independent ClassAd store (its own
// keyspace, indexes, hot set, and persisted index config). Tables give the
// database more than one collection to work with -- e.g. separate machine and
// job ads -- without joins. A persistent catalog keeps each table in its own
// subdirectory (<dir>/tables/<name>), so tables are isolated on disk and the set
// is recovered by enumerating those subdirectories on open.
type Catalog struct {
	dir string // "" = in-memory (tables are ephemeral)

	// Encryption at rest applied uniformly to every table: each table is an independent
	// encrypted store whose own master key is wrapped by these pool keys, and whose
	// default explicitly-encrypted attributes are encAttrs. Empty poolKeys ⇒ no encryption AT REST;
	// private attributes are sealed either way.
	poolKeys []KEK
	encAttrs []string

	// deltaMax and deltaMaxFor are carried from CatalogConfig so every table this catalog opens --
	// at startup as well as on demand -- gets the same delta-record setting. See CatalogConfig.
	deltaMax    int
	deltaMaxFor map[string]int
	// watchRetain and watchRetainFor are carried from CatalogConfig for the same reason
	// deltaMax is. See CatalogConfig.WatchRetain.
	watchRetain    time.Duration
	watchRetainFor map[string]time.Duration
	// disableReadVerify is CatalogConfig.DisableReadVerification, applied to every table.
	disableReadVerify bool

	// snapVersion is the snapshot format every table of this catalog writes, 0 for the latest;
	// shared with each table (see SetSnapshotWriteVersion).
	snapVersion atomic.Int32

	// onSealMigration and sealWorkers are carried from CatalogConfig so every table opened through this
	// catalog reports its one-off migration, named (see CatalogConfig.OnSealMigration).
	onSealMigration       func(table string, segments int)
	onSealMigrationResult func(table string, r collections.MigrateSealedResult)
	sealWorkers           int

	mu       sync.Mutex
	tables   map[string]*DB
	archives map[string]*ArchiveTable
	views    map[string]*View

	// exporters are external-sink definitions (e.g. a Kafka change-data exporter). The
	// catalog only persists each one's opaque per-kind config and an opaque resume-state
	// blob; it never runs an exporter or interprets its config/state. See db/exporter.go.
	exporters map[string]ExporterDef
	// memExporterState holds exporter resume-state blobs for an in-memory catalog
	// (dir == ""), where there is no disk to persist to. Unused when dir is set.
	memExporterState map[string][]byte
	// queryPar is the catalog-wide Options.QueryParallelism applied to each table.
	queryPar int
	// joinSem bounds pair-loop walkers across concurrent joins on this catalog. See
	// newJoinSem for why the join's walkers and its reads are budgeted separately.
	joinSem chan struct{}
}

// tablesSubdir / archivesSubdir are where a persistent catalog keeps its per-table
// directories, split by table type.
const (
	tablesSubdir    = "tables"
	archivesSubdir  = "archives"
	viewsSubdir     = "views"
	exportersSubdir = "exporters"
)

// CatalogConfig configures a catalog, including encryption at rest applied to every
// table. Dir empty is in-memory.
type CatalogConfig struct {
	// OnOpenStep, when set, is called once per table and archive opened by OpenCatalogConfig, with how long
	// that one took. Catalog open is a loop over directories, so without it the whole thing is a single
	// number -- which is how a 15s startup stayed unattributed: every other phase reported 0s and this one
	// reported all of it, with nothing inside.
	//
	// kind is "table" or "archive". MAY BE CALLED CONCURRENTLY, from whichever goroutine opened that table --
	// opens run in parallel -- so a handler must be safe for concurrent use and must not block. It is still
	// called once per open, which is what keeps per-table attribution intact under parallelism: only the SUM
	// stops matching the wall clock.
	OnOpenStep func(kind, name string, d time.Duration)
	Dir        string
	// DeltaMax sets the delta-record chain bound (see Config.DeltaMax) for every table this
	// catalog opens, and DeltaMaxFor overrides it per table name. Zero takes DefaultDeltaMax --
	// delta records are ON by default -- and DeltaMaxOff turns them off.
	//
	// Both belong on the CATALOG rather than on CreateTableOpts: OpenCatalogConfig opens every
	// existing table directory at startup, so by the time a caller reaches CreateTable the table
	// is already open and per-call options are not re-applied. A per-table option would
	// therefore take effect the first time a table was created and be silently ignored on every
	// restart after -- a knob that works once.
	//
	// Note that a store which has written even one delta record replays them for the rest of its
	// life (the on-disk marker says so), so this is not reversible for data already written;
	// DeltaMaxOff stops NEW deltas and leaves the old ones readable.
	DeltaMax    int
	DeltaMaxFor map[string]int

	// DisableReadVerification turns off the per-record checksum check on reads for
	// EVERY table in this catalog. See Config.DisableReadVerification; this is the
	// catalog-wide form, because an operator reaching for it is reacting to a
	// whole-database read cost, not to one table.
	DisableReadVerification bool
	// PoolKeys enables encryption at rest for every table (each table's master key is
	// wrapped under these keys). EncryptedAttrs is the default explicit encrypted-attr
	// set for each table (private attributes are always encrypted); its values must not
	// refer to other attributes (see Config.EncryptedAttrs). See db/encrypt.go.
	PoolKeys       []KEK
	EncryptedAttrs []string

	// OnSealMigration, when set, is called for each table whose open rewrote segments to seal private
	// attributes that predate sealing, with how many segments it rewrote. It carries the TABLE NAME
	// because a catalog opens many, and "some table rewrote 400 segments" does not tell an operator
	// which one to expect the cost from.
	//
	// The per-table Config hook exists too, but a catalog builds those configs itself, so without this
	// the hook was unreachable for every table a daemon actually opens -- the only place the one-off
	// startup cost needs explaining.
	//
	// Called from the goroutine that opened that table, so it may run concurrently (see OnOpenStep).
	OnSealMigration func(table string, segments int)

	// OnSealMigrationResult, when set, is called for each table whose open ran a seal migration, with its
	// full report (see Config.OnSealMigrationResult): a pass that did not finish is resumed by the next
	// open, which a daemon calling the cost one-time needs to know. Called concurrently, like
	// OnSealMigration.
	OnSealMigrationResult func(table string, r collections.MigrateSealedResult)

	// SealMigrationWorkers bounds the concurrent segment rewrites within one table's migration (see
	// collections.MigrateSealedAttrs). 0 takes a per-table default. Tables are already opened in
	// parallel, so this multiplies with that.
	SealMigrationWorkers int
	// QueryParallelism applies Config.QueryParallelism to every table the catalog opens.
	QueryParallelism int

	// WatchRetain sets Config.WatchRetain -- how far back in time a table keeps its delete
	// markers, so a watcher that reconnects after a restart can be told which keys went away
	// instead of being sent back for a full replay -- for every table this catalog opens.
	// WatchRetainFor overrides it per table name, as DeltaMaxFor does. 0 (the default) keeps
	// nothing extra; the window is paid for in segments that cannot be reclaimed yet.
	//
	// Both belong on the CATALOG for the reason DeltaMax does: catalog open reopens every
	// existing table directory at startup, so a per-CreateTable option would take effect the
	// first time a table was created and be silently ignored on every restart after -- which
	// is exactly when a resuming watcher needs the window.
	//
	// This reaches MUTABLE tables only. An archive is append-only, has no deletes to retain,
	// and already carries its watch epoch across a clean shutdown unconditionally (see
	// collections/watchepoch.go); a name in WatchRetainFor that belongs to an archive has no
	// effect.
	WatchRetain    time.Duration
	WatchRetainFor map[string]time.Duration
}

// OpenCatalog opens the catalog rooted at dir with no encryption. See OpenCatalogConfig
// to enable encryption at rest.
func OpenCatalog(dir string) (*Catalog, error) {
	return OpenCatalogConfig(CatalogConfig{Dir: dir})
}

// catalogOpen is one table or archive directory OpenCatalogConfig opens, and what opening it produced.
type catalogOpen struct {
	kind, name string // kind is "table" or "archive", as OnOpenStep reports it
	table      *DB
	archive    *ArchiveTable
}

func (o catalogOpen) close() {
	if o.table != nil {
		_ = o.table.Close()
	}
	if o.archive != nil {
		_ = o.archive.Close()
	}
}

// openConcurrently opens every entry with open, bounded, and returns the results in input order.
//
// Catalog open used to be a serial loop, and it was the whole of one deployment's 15s startup. Nothing in the
// loop depends on the previous iteration, and each open is I/O plus mmap plus a key-directory load -- latency
// that overlaps rather than CPU that contends -- so the wall clock is the slowest table instead of the sum.
//
// Tables and archives share one pool. They were opened as two -- every table, then every archive -- so a
// table whose open ran long (a seal migration rewriting it, minutes on a large job queue) held every archive
// back until it finished, and the start took the sum of the slowest of each instead of the slowest of all.
//
// Bounded rather than one goroutine per table: a few hundred tables opening at once would storm the page cache
// and the file-descriptor table for no gain, since past a handful the work is queued at the device anyway. The
// bound has a floor, because it is a count of opens in flight and not of CPUs: with GOMAXPROCS at 1 or 2 (a
// CPU quota) one long CPU-bound open would otherwise leave no slot for the others, which are mostly waiting
// on I/O.
//
// Once one open fails the catalog is not opening, so entries not yet started are skipped. Ones already running
// are waited for: an open takes no context to cancel it, and the handle it returns has to be closed.
//
// On failure it closes whatever it already opened, because those handles are not in the catalog's maps yet and
// closeAll cannot reach them, and it returns the error from the LOWEST index that failed (rather than was
// skipped), so the message a caller sees does not depend on which goroutine lost the race.
func openConcurrently(entries []catalogOpen, onStep func(kind, name string, d time.Duration),
	open func(e *catalogOpen) error) ([]catalogOpen, error) {
	out := append([]catalogOpen(nil), entries...)
	errs := make([]error, len(entries))
	limit := runtime.GOMAXPROCS(0)
	if limit > catalogOpenMax {
		limit = catalogOpenMax
	}
	if limit < catalogOpenMin {
		limit = catalogOpenMin
	}
	sem := make(chan struct{}, limit)
	var wg sync.WaitGroup
	var failed atomic.Bool
	// Started in input order, each once a slot is free, so a failure stops the ones not yet started.
	for i := range out {
		sem <- struct{}{}
		if failed.Load() {
			// The catalog is not opening: do not start an open only to close it. Ones already
			// running are waited for below -- an open takes no context, and its handle has to be
			// closed.
			<-sem
			for j := i; j < len(out); j++ {
				errs[j] = errOpenSkipped
			}
			break
		}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			start := time.Now()
			err := open(&out[i])
			errs[i] = err
			if err != nil {
				failed.Store(true) // before the slot is released, so the next start sees it
			}
			if onStep != nil {
				onStep(out[i].kind, out[i].name, time.Since(start))
			}
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err == nil || errors.Is(err, errOpenSkipped) {
			continue
		}
		for j := range out {
			if errs[j] == nil {
				out[j].close()
			}
		}
		return nil, fmt.Errorf("%s %q: %w", out[i].kind, out[i].name, err)
	}
	return out, nil
}

// errOpenSkipped marks an entry openConcurrently did not open because another had already failed.
var errOpenSkipped = errors.New("catalog: open skipped after another failed")

// catalogOpenHook is a test seam, run at the start of each table's or archive's open in
// OpenCatalogConfig. Production leaves it nil.
var catalogOpenHook func(kind, name string)

// The bounds on catalog opens in flight (see openConcurrently).
const (
	catalogOpenMin = 4
	catalogOpenMax = 8
)

// OpenCatalogConfig opens the catalog rooted at cfg.Dir, recovering any tables from
// <dir>/tables/ and archives from <dir>/archives/, and applying cfg's encryption at rest to
// each. Dir == "" makes an in-memory catalog whose tables do not persist.
func OpenCatalogConfig(cfg CatalogConfig) (*Catalog, error) {
	cat := &Catalog{
		dir: cfg.Dir, tables: map[string]*DB{}, archives: map[string]*ArchiveTable{},
		joinSem:          newJoinSem(),
		views:            map[string]*View{},
		exporters:        map[string]ExporterDef{},
		memExporterState: map[string][]byte{},
		poolKeys:         cfg.PoolKeys, encAttrs: cfg.EncryptedAttrs,
		queryPar:              cfg.QueryParallelism,
		disableReadVerify:     cfg.DisableReadVerification,
		onSealMigration:       cfg.OnSealMigration,
		onSealMigrationResult: cfg.OnSealMigrationResult,
		sealWorkers:           cfg.SealMigrationWorkers,
		deltaMax:              cfg.DeltaMax,
		deltaMaxFor:           cfg.DeltaMaxFor,
		watchRetain:           cfg.WatchRetain,
		watchRetainFor:        cfg.WatchRetainFor,
	}
	if cfg.Dir == "" {
		return cat, nil
	}
	root := filepath.Join(cfg.Dir, tablesSubdir)
	if err := os.MkdirAll(root, 0o750); err != nil {
		return nil, fmt.Errorf("catalog: creating tables dir: %w", err)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, fmt.Errorf("catalog: reading tables dir: %w", err)
	}
	var todo []catalogOpen
	for _, e := range entries {
		if !e.IsDir() || !ValidTableName(e.Name()) {
			continue // ignore stray directories
		}
		todo = append(todo, catalogOpen{kind: "table", name: e.Name()})
	}
	// Archive (history) tables, from <dir>/archives/, opened alongside the tables.
	aroot := filepath.Join(cfg.Dir, archivesSubdir)
	aentries, err := os.ReadDir(aroot)
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("catalog: reading archives dir: %w", err)
	}
	for _, e := range aentries {
		if !e.IsDir() || !ValidTableName(e.Name()) {
			continue
		}
		todo = append(todo, catalogOpen{kind: "archive", name: e.Name()})
	}
	opened, err := openConcurrently(todo, cfg.OnOpenStep, func(o *catalogOpen) error {
		if catalogOpenHook != nil {
			catalogOpenHook(o.kind, o.name)
		}
		var oerr error
		if o.kind == "table" {
			o.table, oerr = OpenConfig(cat.tableConfig(filepath.Join(root, o.name)))
		} else {
			o.archive, oerr = openArchiveTable(filepath.Join(aroot, o.name), ArchiveConfig{}, cat.archiveSealing())
		}
		return oerr
	})
	if err != nil {
		cat.closeAll() //nolint:errcheck // already failing; the open error is the one worth reporting
		return nil, fmt.Errorf("catalog: opening %w", err)
	}
	for _, o := range opened {
		if o.table != nil {
			cat.tables[o.name] = o.table
		} else {
			cat.archives[o.name] = o.archive
		}
	}
	// Recover materialized views from <dir>/views/. A view's DATA is not persisted; only
	// its definition is, so each view is rebuilt from its base table here. This runs after
	// tables are loaded so a view's base table exists. A view whose rebuild fails (e.g.
	// cardinality) or whose base table is absent does NOT fail catalog open -- it loads in
	// the failed/stale state and can be fixed by the operator.
	if err := cat.recoverViews(); err != nil {
		cat.closeAll() //nolint:errcheck // already failing; the open error is the one worth reporting
		return nil, err
	}
	// Recover external-sink exporter definitions from <dir>/exporters/. These are inert
	// records: the catalog holds each definition (and, on disk, its opaque resume state)
	// but never runs the exporter. A corrupt definition is skipped, not fatal.
	if err := cat.recoverExporters(); err != nil {
		cat.closeAll() //nolint:errcheck // already failing; the open error is the one worth reporting
		return nil, err
	}
	return cat, nil
}

// tableConfig builds a per-table Config carrying the catalog-wide encryption settings.
func (cat *Catalog) tableConfig(dir string) Config {
	cfg := Config{
		Dir:                     dir,
		DisableReadVerification: cat.disableReadVerify,
		PoolKeys:                cat.poolKeys,
		EncryptedAttrs:          cat.encAttrs,
		SealMigrationWorkers:    cat.sealWorkers,
		QueryParallelism:        cat.queryPar,
		DeltaMax:                cat.deltaMaxForDir(dir),
		WatchRetain:             cat.watchRetainForDir(dir),
		snapVersion:             &cat.snapVersion,
	}
	if cat.onSealMigration != nil {
		// Name the table the count belongs to: the per-table hook cannot know it, and the catalog can.
		name := filepath.Base(dir)
		if dir == "" {
			name = "(in-memory)"
		}
		cfg.OnSealMigration = func(segments int) { cat.onSealMigration(name, segments) }
	}
	if cat.onSealMigrationResult != nil {
		name := filepath.Base(dir)
		cfg.OnSealMigrationResult = func(r collections.MigrateSealedResult) { cat.onSealMigrationResult(name, r) }
	}
	return cfg
}

// archiveSealing is what every archive table this catalog opens seals with: the catalog's pool keys and
// its default explicit set, as tableConfig gives each mutable table.
func (cat *Catalog) archiveSealing() *archiveSealing {
	return &archiveSealing{poolKeys: cat.poolKeys, encAttrs: cat.encAttrs}
}

// deltaMaxForDir returns the delta-record bound for the table living in dir: its per-table
// override if one is configured, else the catalog-wide setting. The table name is the directory's
// base name, which is how the catalog lays tables out.
func (cat *Catalog) deltaMaxForDir(dir string) int {
	if len(cat.deltaMaxFor) > 0 && dir != "" {
		if v, ok := cat.deltaMaxFor[filepath.Base(dir)]; ok {
			return v
		}
	}
	return cat.deltaMax
}

// watchRetainForDir returns the watch retention window for the table living in dir: its
// per-table override if one is configured, else the catalog-wide setting. As for
// deltaMaxForDir, the table name is the directory's base name.
func (cat *Catalog) watchRetainForDir(dir string) time.Duration {
	if len(cat.watchRetainFor) > 0 && dir != "" {
		if v, ok := cat.watchRetainFor[filepath.Base(dir)]; ok {
			return v
		}
	}
	return cat.watchRetain
}

// ValidTableName reports whether name is usable as a table (and a directory):
// it must start with a letter or underscore and contain only letters, digits,
// underscores, and hyphens.
func ValidTableName(name string) bool {
	if name == "" || len(name) > 128 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z'):
		case c >= '0' && c <= '9' || c == '-':
			if i == 0 {
				return false // must not start with a digit or hyphen
			}
		default:
			return false
		}
	}
	return true
}

// Table returns the table named name.
func (cat *Catalog) Table(name string) (*DB, bool) {
	cat.mu.Lock()
	defer cat.mu.Unlock()
	d, ok := cat.tables[name]
	return d, ok
}

// TableOptions tunes how a table is created. The zero value creates a normal
// table (persistent when the catalog has a directory).
type TableOptions struct {
	// InMemory makes the table's data live only in RAM even in a persistent
	// catalog: no <dir>/tables/<name> directory is created, so the table is not
	// recovered across restarts (it reappears empty). Useful for high-churn,
	// reconstructible data (e.g. frequently-replaced ads) that is not worth the
	// disk I/O of persistence. In an already-in-memory catalog it is a no-op.
	InMemory bool
}

// CreateTable creates (or returns the existing) table named name. Its data
// persists under <dir>/tables/<name> for a persistent catalog.
func (cat *Catalog) CreateTable(name string) (*DB, error) {
	return cat.CreateTableOpts(name, TableOptions{})
}

// CreateTableOpts is CreateTable with options; see TableOptions. If the table
// already exists it is returned as-is (options are not re-applied).
func (cat *Catalog) CreateTableOpts(name string, opts TableOptions) (*DB, error) {
	if !ValidTableName(name) {
		return nil, fmt.Errorf("catalog: invalid table name %q", name)
	}
	cat.mu.Lock()
	defer cat.mu.Unlock()
	if d, ok := cat.tables[name]; ok {
		return d, nil
	}
	if _, ok := cat.archives[name]; ok {
		return nil, fmt.Errorf("catalog: %q already exists as an archive table", name)
	}
	if _, ok := cat.views[name]; ok {
		return nil, fmt.Errorf("catalog: %q already exists as a materialized view", name)
	}
	cfgDir := ""
	if cat.dir != "" && !opts.InMemory {
		cfgDir = filepath.Join(cat.dir, tablesSubdir, name)
	}
	d, err := OpenConfig(cat.tableConfig(cfgDir))
	if err != nil {
		return nil, fmt.Errorf("catalog: creating table %q: %w", name, err)
	}
	cat.tables[name] = d
	return d, nil
}

// CreateTableInMemory creates (or returns the existing) table named name as RAM-only,
// even in a persistent catalog -- shorthand for CreateTableOpts with InMemory set. If the
// table already exists its backing is unchanged (options are not re-applied); use
// ConvertTableToMemory to drop an existing persistent table's on-disk backing.
func (cat *Catalog) CreateTableInMemory(name string) (*DB, error) {
	return cat.CreateTableOpts(name, TableOptions{InMemory: true})
}

// ConvertTableToMemory drops the on-disk backing of an existing persistent table, keeping
// its current contents live in RAM only. It copies the table through a consistent snapshot
// into a fresh in-memory table (preserving ads, index configuration, hot set, codec, and
// encryption policy), swaps that in, then closes and deletes the on-disk original.
//
// It is a no-op when the catalog itself is in-memory or the table is already RAM-only. Like
// Rewrite, it takes a consistent snapshot but does not globally quiesce writers, so a write
// that races the swap can be lost -- run it during low write activity. ADMINISTRATOR- or
// DAEMON-level: it changes a table's durability, so callers gate it above ordinary WRITE.
func (cat *Catalog) ConvertTableToMemory(name string) error {
	cat.mu.Lock()
	defer cat.mu.Unlock()
	old, ok := cat.tables[name]
	if !ok {
		if _, isArch := cat.archives[name]; isArch {
			return fmt.Errorf("catalog: %q is an archive table, not a mutable table", name)
		}
		return fmt.Errorf("catalog: no such table %q", name)
	}
	if cat.dir == "" || old.InMemory() {
		return nil // whole catalog is in-memory, or this table is already RAM-only
	}

	// Build the RAM replacement with the same table configuration (crucially the same
	// pool keys, so the encrypted snapshot round-trips), then copy the full contents in
	// via a snapshot -- the same consistent mechanism backups/HA use.
	mem, err := OpenConfig(cat.tableConfig(""))
	if err != nil {
		return fmt.Errorf("catalog: creating in-memory replacement for %q: %w", name, err)
	}
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(old.Snapshot(pw)) }()
	if err := mem.Restore(pr); err != nil {
		_ = pr.CloseWithError(err)
		_ = mem.Close()
		return fmt.Errorf("catalog: copying %q into memory: %w", name, err)
	}

	// Swap in the RAM table and retire the on-disk original. A reader still holding the
	// old *DB keeps its mappings until it is done (dropClose), so the removal below cannot
	// pull the ground out from under it.
	cat.tables[name] = mem
	_ = old.dropClose()
	if err := os.RemoveAll(filepath.Join(cat.dir, tablesSubdir, name)); err != nil {
		return fmt.Errorf("catalog: removing on-disk data for %q: %w", name, err)
	}
	return nil
}

// DropTable closes and removes the table named name, deleting its on-disk data.
//
// A query already streaming out of the table keeps reading it: the drop marks the table
// closed (nothing new may start reading it, and it is out of the catalog before anything
// else happens) and the actual unmap is handed to the last reader on its way out. Without
// that, unmapping under a slow consumer faulted the whole process -- a Go runtime fault, so
// not something a per-connection recover could contain. DropTable itself never waits: the
// reader is an iterator whose end it cannot see, and the catalog lock is held here.
//
// The directory goes immediately regardless. Unlinking a mapped file does not disturb the
// mapping, and a deferred teardown writes nothing (DB.dropClose discards rather than
// flushes), so a table recreated under the same name afterwards cannot have its fresh files
// deleted or overwritten by the old one's tail.
func (cat *Catalog) DropTable(name string) error {
	cat.mu.Lock()
	defer cat.mu.Unlock()
	d, ok := cat.tables[name]
	if !ok {
		return fmt.Errorf("catalog: no such table %q", name)
	}
	delete(cat.tables, name)
	_ = d.dropClose()
	if cat.dir != "" {
		if err := os.RemoveAll(filepath.Join(cat.dir, tablesSubdir, name)); err != nil {
			return fmt.Errorf("catalog: removing table %q data: %w", name, err)
		}
	}
	return nil
}

// Tables returns the mutable table names, sorted.
func (cat *Catalog) Tables() []string {
	cat.mu.Lock()
	defer cat.mu.Unlock()
	names := make([]string, 0, len(cat.tables))
	for n := range cat.tables {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// ArchiveTable returns the archive (history) table named name.
func (cat *Catalog) ArchiveTable(name string) (*ArchiveTable, bool) {
	cat.mu.Lock()
	defer cat.mu.Unlock()
	a, ok := cat.archives[name]
	return a, ok
}

// ArchiveTables returns the archive table names, sorted.
func (cat *Catalog) ArchiveTables() []string {
	cat.mu.Lock()
	defer cat.mu.Unlock()
	names := make([]string, 0, len(cat.archives))
	for n := range cat.archives {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// CreateArchiveTable creates (or returns the existing) append-only archive table named
// name, persisted under <dir>/archives/<name>. cfg configures indexes / zone maps /
// retention on first creation and is ignored for an existing archive.
func (cat *Catalog) CreateArchiveTable(name string, cfg ArchiveConfig) (*ArchiveTable, error) {
	if !ValidTableName(name) {
		return nil, fmt.Errorf("catalog: invalid archive name %q", name)
	}
	cat.mu.Lock()
	defer cat.mu.Unlock()
	if a, ok := cat.archives[name]; ok {
		return a, nil
	}
	if _, ok := cat.tables[name]; ok {
		return nil, fmt.Errorf("catalog: %q already exists as a mutable table", name)
	}
	if cat.dir == "" {
		return nil, fmt.Errorf("catalog: archive tables require a persistent catalog")
	}
	at, err := openArchiveTable(filepath.Join(cat.dir, archivesSubdir, name), cfg, cat.archiveSealing())
	if err != nil {
		return nil, fmt.Errorf("catalog: creating archive %q: %w", name, err)
	}
	cat.archives[name] = at
	return at, nil
}

// DropArchiveTable closes and removes the archive named name, deleting its on-disk data.
func (cat *Catalog) DropArchiveTable(name string) error {
	cat.mu.Lock()
	defer cat.mu.Unlock()
	a, ok := cat.archives[name]
	if !ok {
		return fmt.Errorf("catalog: no such archive %q", name)
	}
	delete(cat.archives, name)
	_ = a.dropClose() // reader-aware, like DropTable
	if cat.dir != "" {
		if err := os.RemoveAll(filepath.Join(cat.dir, archivesSubdir, name)); err != nil {
			return fmt.Errorf("catalog: removing archive %q data: %w", name, err)
		}
	}
	return nil
}

// EnsureTable creates the table if it does not exist, returning it.
func (cat *Catalog) EnsureTable(name string) (*DB, error) { return cat.CreateTable(name) }

// Close closes every table.
func (cat *Catalog) Close() error {
	cat.mu.Lock()
	defer cat.mu.Unlock()
	return cat.closeAll()
}

func (cat *Catalog) closeAll() error {
	var first error
	for name, d := range cat.tables {
		if err := d.Close(); err != nil && first == nil {
			first = err
		}
		delete(cat.tables, name)
	}
	for name, a := range cat.archives {
		if err := a.Close(); err != nil && first == nil {
			first = err
		}
		delete(cat.archives, name)
	}
	for name, v := range cat.views {
		v.stop() // cancels the live updater and closes the in-memory backing
		delete(cat.views, name)
	}
	// Exporter definitions hold no runtime resources (the catalog never runs them), so
	// closing just drops the in-memory registry.
	for name := range cat.exporters {
		delete(cat.exporters, name)
	}
	return first
}
