package db

import (
	"sort"
	"strings"
	"time"

	"github.com/PelicanPlatform/classad/collections"
)

// Runtime index/hot-set configuration is persisted next to the ClassAd log so
// that indexes and hot attributes created at runtime (AddIndex / AddHotAttrs /
// RefreshHotSet, e.g. via a daemon's admin commands) survive a restart. The
// file records the *current* set; on open it is reconciled so the live
// configuration matches exactly what was last persisted, and the indexes are
// rebuilt over the loaded ads. In-memory databases (no directory) do not persist.
const indexConfigFile = "indexcfg.json"

type persistedIndexConfig struct {
	Categorical []string `json:"categorical,omitempty"`
	Value       []string `json:"value,omitempty"`
	// Auto lists the indexes created by the auto-tuner (a subset of Categorical/Value);
	// restoring this provenance keeps the memory-budget trimmer able to remove them and
	// keeps human-created indexes exempt across restarts.
	Auto []string `json:"auto,omitempty"`
	// Hot is the HUMAN tier of the hot set: what Config.HotAttrs asked for at open plus
	// whatever AddHotAttrs named since. AutoHot is what the demand-driven RefreshHotSet put
	// on top. The live set is their union, and each is restored separately on reopen.
	//
	// They were one field, holding the whole live set, which is the same mistake the Auto
	// field above exists to avoid: a sampled attribute came back from a restart
	// indistinguishable from one an operator pinned, so nothing downstream could tell a
	// guess from an instruction -- and the operator's list was whatever the last sample
	// happened to agree with.
	//
	// A file written before the split has `hot` and no `autoHot`, and every entry in it is
	// read as human. That direction is chosen because the two errors are not comparable:
	// reading an auto entry as human leaves an attribute pinned that a refresh could
	// otherwise have dropped, which costs a few bytes in each record's hot header and is
	// undone by naming it; reading a human entry as auto discards an operator's pin the
	// first time a sample disagrees, silently and with no record that it was ever asked
	// for. The first is visible and reversible, the second is neither.
	Hot     []string `json:"hot,omitempty"`
	AutoHot []string `json:"autoHot,omitempty"`
	// AutoComposites lists the composite (multi-column) indexes the auto-tuner created, as
	// attribute tuples. It is the composite half of Auto above, and it is needed for the same
	// reason: a composite that comes back unmarked is exempt from the memory-budget trim and
	// from the unused-drop for the rest of its life, having been created by a guess.
	//
	// Only the auto tier, where Categorical/Value carry the whole index set. Nothing
	// configures a composite on a mutable table -- Config names none and there is no runtime
	// add for one -- so every composite here is the tuner's and listing the set twice would
	// say nothing. If a configured tier is added later it comes back from Config on the next
	// open, as HotAttrs does, and this field still means what it says.
	AutoComposites [][]string `json:"autoComposites,omitempty"`
	// Text lists the full-text indexes, each as its attribute list. Like Categorical/Value it
	// is the whole live set, so a runtime add or drop survives a restart.
	Text [][]string `json:"text,omitempty"`
	// Encrypted lists the explicitly encrypted attributes (the human-toggled set, not
	// the always-on private attributes). Restoring it keeps a runtime encryption-policy
	// change consistent across restarts -- and, in HA, lets a follower converge on the
	// policy by reloading, since there is no op-stream replication of config.
	Encrypted []string `json:"encrypted,omitempty"`
	// SchemaRequire lists the required schema attributes added AT RUNTIME (the configured tier
	// comes back from Config.SchemaRequireAttrs on the next open, so persisting it too would
	// freeze a configuration change out -- the same provenance split the Auto field above makes
	// for indexes). Restoring it keeps a runtime addition from silently resetting on restart,
	// which is exactly the kind of loss nothing surfaces: the attribute just stops being a
	// column, and queries get slower with no sign of why.
	SchemaRequire []string `json:"schemaRequire,omitempty"`
	// PrimaryKey names the attributes whose values derive a row's storage key; empty means
	// none is declared. See db/primarykey.go for what it governs.
	//
	// It is the second field (after Hot) that deriveIndexConfig cannot read back from the
	// collection, and for a different reason than Hot's: the storage layer does not know
	// this declaration exists. It is carried through the derive from the held config, which
	// is the ONLY thing keeping it: a save that rebuilt the struct without it would drop a
	// table's key on the next index change, and the table would silently go back to
	// refusing every INSERT ... SELECT with "no primary key is declared".
	PrimaryKey []string `json:"primaryKey,omitempty"`
	// Time-travel (point-in-time / AS OF) settings, a runtime-toggled per-table policy
	// persisted like Encrypted. TimeTravel off (default) leaves the others inert.
	TimeTravel                bool `json:"timeTravel,omitempty"`
	TimeTravelMaxSeconds      int  `json:"timeTravelMaxSeconds,omitempty"`
	TimeTravelCheckpointSeced int  `json:"timeTravelCheckpointSeconds,omitempty"`
}

// timeTravelOptions converts the persisted seconds to a collections option set, or nil
// when disabled. The checkpoint interval defaults inside collections if left zero.
func (p persistedIndexConfig) timeTravelOptions() *collections.TimeTravelOptions {
	if !p.TimeTravel || p.TimeTravelMaxSeconds <= 0 {
		return nil
	}
	return &collections.TimeTravelOptions{
		MaxDistance:        time.Duration(p.TimeTravelMaxSeconds) * time.Second,
		CheckpointInterval: time.Duration(p.TimeTravelCheckpointSeced) * time.Second,
	}
}

// readPersistedTimeTravel reads just the time-travel settings from dir's index-config
// file, before the collection is opened, so recovery can rebuild the time index. Nil
// when there is no dir, no file, or time travel is off.
func readPersistedTimeTravel(dir string) *collections.TimeTravelOptions {
	cfg, _, ok := readConfigFile[persistedIndexConfig](dir, indexConfigFile)
	if !ok {
		return nil
	}
	return cfg.timeTravelOptions()
}

// openSealing is the sealing policy and configured index set a mutable table opens with.
type openSealing struct {
	// encrypted is the explicit encrypted-attribute set.
	encrypted []string
	// categorical and value are cfg's configured indexes without the attributes encrypted seals;
	// sealedIndexes names the ones left out.
	categorical, value, sealedIndexes []string
	// widened reports that configuration added names to a persisted set, which the open then
	// persists, so that removing them from configuration later does not narrow the policy.
	widened bool
}

// openSealingFor resolves the policy dir's collection opens with: the configured explicit set
// together with the persisted one, which a runtime SetEncryptedAttrs wrote.
//
// The open has to start under the policy the table will run under. Open certifies the store against
// the seal-migration marker and NARROWS the marker to the set it was given, since records written
// under a narrower set may hold the dropped attributes in the clear. When the open used one set and
// loadIndexConfig then installed another, the marker was narrowed and widened back on every open, and
// the migration found it covering less than the policy and rewrote every segment on a trained
// dictionary each time. So the whole policy is decided here, and loadIndexConfig leaves it alone.
//
// The two sets are united. Configuration can widen the policy -- an attribute added to it is sealed,
// and the next open's migration seals what was stored before -- but cannot narrow what an operator set
// at runtime; narrowing is an explicit SetEncryptedAttrs. The persisted set is left out only when it
// names an attribute the persisted index set also names, which SetEncryptedAttrs never produces and
// loadIndexConfig always refused.
//
// Sealing wins over a configured index, as it does on an archive's open: a sealed value is stored
// opaque and can never satisfy an index, Open refuses the overlap outright, and loadIndexConfig would
// drop the index anyway (its reconciliation keeps only the persisted index set, and addIndex skips a
// sealed attribute).
func openSealingFor(cfg Config) openSealing {
	pol := openSealing{encrypted: cfg.EncryptedAttrs}
	if cfg.Dir != "" {
		if p, _, ok := readConfigFile[persistedIndexConfig](cfg.Dir, indexConfigFile); ok && len(p.Encrypted) > 0 &&
			!anyIndexed(p.Encrypted, p.Categorical, p.Value) {
			pol.encrypted = mergeNames(append([]string(nil), p.Encrypted...), cfg.EncryptedAttrs)
			pol.widened = len(pol.encrypted) > len(p.Encrypted)
		}
	}
	policy := sealingPolicy(pol.encrypted)
	sealed := func(n string) bool {
		root, _, _ := strings.Cut(n, ".") // a path index reads through its root attribute
		return policy(root)
	}
	pol.categorical, pol.sealedIndexes = splitSealed(cfg.CategoricalAttrs, sealed, nil)
	pol.value, pol.sealedIndexes = splitSealed(cfg.ValueAttrs, sealed, pol.sealedIndexes)
	return pol
}

// anyIndexed reports whether any of names (case-insensitive) is an index in one of the lists, or the
// root of a path index there.
func anyIndexed(names []string, lists ...[]string) bool {
	indexed := map[string]struct{}{}
	for _, list := range lists {
		for _, n := range list {
			indexed[strings.ToLower(n)] = struct{}{}
			if root, _, isPath := strings.Cut(n, "."); isPath {
				indexed[strings.ToLower(root)] = struct{}{}
			}
		}
	}
	for _, n := range names {
		if _, ok := indexed[strings.ToLower(n)]; ok {
			return true
		}
	}
	return false
}

// saveIndexConfig writes the current index + hot-set configuration atomically.
// Best-effort: a write failure is ignored (the configuration is still live for
// this run; only its persistence is lost).
//
// The whole file is derived from the live collection on every save rather than
// accumulated in the held struct, because the collection is where this table tracks
// index provenance (AutoIndexNames) and the runtime required tier. The archive tracks
// its own provenance in the held struct instead; see ArchiveTable.
//
// The derive runs inside the store's critical section, so that two savers cannot each
// snapshot the collection and then write in the opposite order -- which drops whichever
// change the older snapshot had not seen.
//
// pinHot names attributes to fold into the human hot tier as part of the same write -- what
// AddHotAttrs passes, so the name someone asked for and the save that records it cannot be
// split by another saver. Every other caller passes none.
func (db *DB) saveIndexConfig(pinHot ...string) {
	_ = db.cfg.update(func(cfg *persistedIndexConfig) { //nolint:errcheck // best-effort: the change stays live for this run, unpersisted
		*cfg = db.deriveIndexConfig(mergeNames(cfg.Hot, pinHot), cfg.PrimaryKey)
	})
}

// deriveIndexConfig reads the collection's current index set, hot set, encryption policy,
// runtime required tier and time-travel setting into the persisted shape. Called with the
// config store's lock held.
//
// humanHot is the human tier carried over from the held config, because the collection does
// not track hot provenance -- it knows only the live set. Everything live and not in that
// tier is what a refresh added.
//
// primaryKey is carried over for a stronger reason: the collection has no notion of it at
// all, so there is nothing to read back and a derive that omitted it would erase the
// declaration on the next save. Both are threaded through rather than read here because
// this function's contract is that everything it does NOT take from the collection arrives
// as an argument -- which is what makes a new field's omission a compile error rather than
// a silent loss on the next index change.
func (db *DB) deriveIndexConfig(humanHot, primaryKey []string) persistedIndexConfig {
	cat, val := db.c.IndexedAttrs()
	cfg := persistedIndexConfig{
		Categorical: cat, Value: val, Auto: db.c.AutoIndexNames(),
		AutoComposites: db.c.AutoCompositeNames(),
		Text:           db.c.TextIndexes(),
		Hot:            humanHot, AutoHot: autoHotNames(humanHot, db.c.HotAttrNames()),
		Encrypted: db.c.EncryptedAttrNames(), SchemaRequire: db.c.SchemaRequireRuntimeAttrs(),
		PrimaryKey: primaryKey,
	}
	if o, on := db.c.TimeTravelConfig(); on {
		cfg.TimeTravel = true
		cfg.TimeTravelMaxSeconds = int(o.MaxDistance / time.Second)
		cfg.TimeTravelCheckpointSeced = int(o.CheckpointInterval / time.Second)
	}
	return cfg
}

// loadIndexConfig reconciles the live index configuration to the persisted set
// and rebuilds the indexes over the loaded ads, then pins the persisted hot
// attributes. A missing/unreadable file is a no-op (first run, or in-memory).
func (db *DB) loadIndexConfig() {
	cfg, _, ok := readConfigFile[persistedIndexConfig](db.dir, indexConfigFile)
	if !ok {
		return
	}
	db.cfg.with(func(held *persistedIndexConfig) {
		// The store was seeded with Config.HotAttrs, which is configured and therefore human
		// however old the file is. Keep it: a name the application asks for at open must not
		// be filed as a sample's doing by the next save just because the file predates it.
		configured := held.Hot
		*held = cfg
		held.Hot = mergeNames(append([]string(nil), configured...), cfg.Hot)
	})

	// Desired kind per attribute (categorical wins if listed as both).
	want := map[string]string{}
	for _, n := range cfg.Value {
		want[n] = "val"
	}
	for _, n := range cfg.Categorical {
		want[n] = "cat"
	}
	// Current kind per attribute.
	curCat, curVal := db.c.IndexedAttrs()
	cur := map[string]string{}
	for _, n := range curCat {
		cur[n] = "cat"
	}
	for _, n := range curVal {
		cur[n] = "val"
	}

	autoSet := map[string]bool{}
	for _, n := range cfg.Auto {
		autoSet[n] = true
	}

	var drop []string
	var addCatH, addCatA, addValH, addValA []string // human vs auto adds, to restore provenance
	for n, k := range cur {                         // drop anything not wanted, or wanted as a different kind
		if want[n] != k {
			drop = append(drop, n)
		}
	}
	for n, k := range want { // add anything wanted that is missing or the wrong kind
		if cur[n] == k {
			continue
		}
		switch {
		case k == "cat" && autoSet[n]:
			addCatA = append(addCatA, n)
		case k == "cat":
			addCatH = append(addCatH, n)
		case autoSet[n]:
			addValA = append(addValA, n)
		default:
			addValH = append(addValH, n)
		}
	}

	changed := false
	if len(drop) > 0 {
		db.c.DropIndex(drop...)
		changed = true
	}
	if len(addCatH) > 0 || len(addValH) > 0 {
		db.c.AddIndex(addCatH, addValH)
		changed = true
	}
	if len(addCatA) > 0 || len(addValA) > 0 {
		db.c.AddAutoIndex(addCatA, addValA)
		changed = true
	}
	// After the single-attribute adds and before the rebuild: a composite is refused unless
	// every component is already indexed, and adding it here rather than afterwards folds its
	// generation bump into the one Reindex below rather than leaving every segment stale until
	// the next pass. A tuple whose component did not come back is dropped, which is what the
	// refusal is for; the next AutoTune pass re-derives it from demand if it is still wanted.
	if len(cfg.AutoComposites) > 0 && db.c.AddAutoComposites(cfg.AutoComposites) {
		changed = true
	}
	if db.reconcileTextIndexes(cfg.Text) {
		changed = true
	}
	if changed {
		db.c.Reindex() // build the reconciled indexes over the already-loaded ads
	}
	// Restore both hot tiers, human first. Each is added rather than installed over, so the
	// live set comes back as their union and neither can erase the other.
	if len(cfg.Hot) > 0 {
		db.c.AddHotAttrs(cfg.Hot...)
	}
	if len(cfg.AutoHot) > 0 {
		db.c.AddHotAttrs(cfg.AutoHot...)
	}
	// Restore the runtime-required schema attributes on top of the configured tier. Nothing is
	// re-derived here; the next maintenance pass adopts what the set produces.
	if len(cfg.SchemaRequire) > 0 {
		db.c.AddSchemaRequireAttrs(cfg.SchemaRequire...)
	}
	// The runtime encryption policy (cfg.Encrypted) is not restored here: the open already
	// installed it, together with the configured set (see openSealingFor). Installing it again
	// narrowed the configured names away and widened the marker's set back, which reran the
	// seal migration on every open.
}

// autoHotNames is the live hot set minus the human tier: what a demand-driven refresh added.
// Case-insensitive, like every other attribute-name comparison here, and sorted so the file
// does not churn on a set that has not changed.
func autoHotNames(human, live []string) []string {
	if len(live) == 0 {
		return nil
	}
	isHuman := make(map[string]bool, len(human))
	for _, n := range human {
		isHuman[strings.ToLower(n)] = true
	}
	var auto []string
	for _, n := range live {
		if !isHuman[strings.ToLower(n)] {
			auto = append(auto, n)
		}
	}
	sort.Strings(auto)
	return auto
}

// reconcileTextIndexes adds the persisted text indexes the store does not already have. It only
// adds: the indexes Config.TextIndexes configures come back on every open, as Config.HotAttrs
// does, so a file written before text indexes existed -- which lists none -- cannot drop them, and
// a runtime drop of a runtime-added index stays dropped because the next save no longer lists it.
func (db *DB) reconcileTextIndexes(want [][]string) bool {
	changed := false
	for _, l := range want {
		// A list that no longer resolves (an attribute since sealed at rest, say) is skipped
		// rather than failing the open; the next save drops it.
		if ok, err := db.c.AddTextIndex(l); err == nil && ok {
			changed = true
		}
	}
	return changed
}
