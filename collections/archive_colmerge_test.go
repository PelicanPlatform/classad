package collections

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections/vm"
)

// The concatenating merge (archive_colmerge.go) is checked against the row-form rewrite it replaces:
// the same archive is copied twice, merged once each way, and every read either can give is compared,
// live and after a reopen, with the archive as it was before the merge as the reference.

// colMergeAdText is a job-shaped ad that exercises every part of a columnarized record: schema'd
// literals, an attribute only some ads carry, an expression in a schema'd field, a repeated expression
// (a remnant dictionary entry), a list, a nested record, and a value an encrypted archive seals.
func colMergeAdText(i int) string {
	base := colsealAdText(i)
	base = strings.TrimSuffix(base, " ]")
	if i%50 == 7 {
		// A record defining CurrentTime: its segment's proof that none does fails, and the merge must
		// carry that across.
		base += fmt.Sprintf("; CurrentTime = %d", 1700000000+i)
	}
	return base + fmt.Sprintf(`; Requirements = (TARGET.Memory >= RequestMemory) && (TARGET.Arch == "X86_64"); `+
		`Hosts = {"h%d", "h%d"}; Nested = [ A = %d; B = "x" ]; Secret = "s%d"; Req%d = MY.ProcId + %d ]`,
		i%5, i%3, i%4, i, i%2, i%3)
}

// colMergeAdTextOther is a second ad shape, for an archive whose schema changes part way.
func colMergeAdTextOther(i int) string {
	return fmt.Sprintf(`[ ClusterId = %d; Site = "site%d"; Slots = %d; CompletionDate = %d; `+
		`Requirements = TARGET.Slots > %d ]`, i, i%11, i%40, 1700000000+i, i%4)
}

// colMergeAdTextDictOrder is the shape appendDictOrderShape writes, without the padding.
func colMergeAdTextDictOrder(i int) string {
	nattr := ""
	if i%3 != 0 {
		nattr = "NAttr = ClusterId * 7; "
	}
	return fmt.Sprintf(`[ ClusterId = %d; %sOwner = "user%d"; CompletionDate = %d; Cmd = "c%d" ]`, i, nattr, i%7, 1700000000+i, i%3)
}

// colMergeAdTextLiteral is an ad every attribute of which a column takes, so each remnant is a few
// bytes and stored raw.
func colMergeAdTextLiteral(i int) string {
	return fmt.Sprintf(`[ ClusterId = %d; ProcId = %d; Owner = "user%d"; JobStatus = %d; CompletionDate = %d ]`,
		i, i%10, i%7, 1+i%5, 1700000000+i)
}

// colMergeGroupPair appends to ad text the optional attributes a group column takes: present together
// in every fourth ad. other picks a second pair, for an archive whose group schema changes part way.
func colMergeGroupPair(text string, i int, other bool) string {
	if i%4 != 0 {
		return text
	}
	a, b := "GHost", "GSite"
	if other {
		a, b = "GSlot", "GPool"
	}
	return strings.TrimSuffix(text, " ]") + fmt.Sprintf(`; %s = "slot%d@site"; %s = "site%d" ]`, a, i%7, b, i%3)
}

// Which of the sources' remnants are stored raw, for colMergeCase.raw.
const (
	rawAny  = iota // not checked
	rawAll         // every remnant is raw
	rawNone        // no remnant is raw
	rawBoth        // some remnants are raw and some compressed
)

type colMergeCase struct {
	name string
	// opts are the archive's options (Dir is filled in).
	opts ArchiveOptions
	n    int
	// retrain resealls the archive, interned, after the first quarter of the records, before any
	// schema exists: the merge then sees interned and inline sources together.
	retrain bool
	// intern interns the sealed segments after the first quarter, before any schema exists, as
	// retrain does but without training a dictionary (which needs varied records).
	intern bool
	// reschema appends the second half in another shape and installs a schema derived over both shapes
	// part way through it, so the sources carry different schemas.
	reschema bool
	// reopen closes and reopens the archive half way, so the two halves' globally-keyed cold tails
	// carry ids from two numberings, and the second half introduces its rare attributes in another
	// order so the numberings disagree.
	reopen bool
	// literal appends ads whose remnants are all tiny (colMergeAdTextLiteral).
	literal bool
	// heldMixed columnarizes the first half without held sections, as a build before them did, so the
	// merges mix sources with and without them.
	heldMixed bool
	// rawSwitch writes the first half with RawRecords negative (every remnant compressed, payload
	// version 3 or older) and reopens with the case's own RawRecords for the second half.
	rawSwitch bool
	// raw is what the sources' remnants must be before the merge (rawAll, rawNone, rawBoth).
	raw int
	// groups adds a pair of optional attributes the group schemas take (colMergeGroupPair), and
	// requires every source of the merge to carry group columns.
	groups bool
	// groupsChange switches the optional pair half way and re-derives the schema, so the sources'
	// group schemas differ.
	groupsChange bool
	// dictOrders first appends records that leave three adjacent interned segments X, Y, Z whose
	// dictionaries are X, a reordering of Z, and Z, an extension of X (see appendDictOrderShape), and
	// the rest in the same shape, so the merged dictionary holds no name Z lacks.
	dictOrders bool
	// retrainLate retrains the compression dictionary half way, after the schema exists: the segments
	// sealed before keep the old codec, so a merge across the two recompresses.
	retrainLate bool
	// markers writes a time checkpoint every so many records.
	markers bool
	// migrate runs the seal migration to completion before the merge, which certifies the archive.
	migrate bool
	// migratePartial then widens the policy to an attribute no record holds and runs the seal
	// migration only until every sealed segment is verified, so the store is not certified but every
	// source of a merge is.
	migratePartial bool
	// widen adds an attribute to the sealing policy after the fixture is built.
	widen bool
	// wantConcat and wantFallback say which paths the merge pass must have taken at least once
	// (and, for a false wantFallback, never).
	wantConcat, wantFallback bool
	// wantReason is a refusal at least one merge must have given.
	wantReason string
	// target is the merge pass's TargetSegments (default 3). One forces runs across every boundary.
	target int
	// maxRun is the merge pass's MaxRun (default unbounded).
	maxRun int
	// concatEither skips the check that no merge concatenated when wantConcat is false.
	concatEither bool
	// wantTranscode, wantRekey and wantRecompress say the concatenating merges must have transcoded
	// records, rekeyed cold tails, and stored records afresh under the merged codec.
	wantTranscode, wantRekey, wantRecompress bool
}

func colMergeKey() []byte {
	k := make([]byte, 32)
	for i := range k {
		k[i] = byte(i*7 + 3)
	}
	return k
}

func colMergeCases() []colMergeCase {
	zstdCodec := func() Codec {
		c, err := NewZSTDCodec(nil)
		if err != nil {
			panic(err)
		}
		return c
	}
	base := func() ArchiveOptions {
		return ArchiveOptions{SegmentSize: 1 << 14, ZoneAttrs: []string{"CompletionDate"}, CategoricalAttrs: []string{"Owner"},
			ValueAttrs: []string{"ClusterId"}, Codec: zstdCodec()}
	}
	enc := base()
	enc.DataKey, enc.EncryptedAttrs = colMergeKey(), []string{"Secret"}
	groups := base()
	groups.GroupSchemaCount, groups.GroupStabilityRuns = 2, 1
	noGroups := base()
	noGroups.GroupSchemaCount = -1
	compressed := noGroups
	compressed.RawRecords = -1
	// Each fixture is as small as still gives the merge pass several runs to merge and each case the
	// path it is there for, which the case asserts.
	return []colMergeCase{
		{name: "inline", opts: noGroups, n: 900, markers: true, wantConcat: true},
		{name: "inline, two numberings", opts: groups, n: 900, reopen: true, groups: true, wantConcat: true, wantRekey: true},
		{name: "two codecs", opts: compressed, n: 900, retrainLate: true, markers: true, raw: rawNone, wantConcat: true,
			wantRecompress: true},
		{name: "raw remnants", opts: noGroups, n: 900, literal: true, raw: rawAll, wantConcat: true},
		{name: "compressed remnants", opts: compressed, n: 900, raw: rawNone, wantConcat: true},
		{name: "raw and compressed remnants", opts: noGroups, n: 900, rawSwitch: true, literal: true, raw: rawBoth, wantConcat: true},
		{name: "raw and compressed remnants, two codecs", opts: noGroups, n: 900, rawSwitch: true, retrainLate: true,
			raw: rawBoth, wantConcat: true, wantRecompress: true},
		{name: "interned+inline", opts: noGroups, n: 2000, retrain: true, wantConcat: true, wantTranscode: true,
			wantRekey: true},
		{name: "groups", opts: groups, n: 2000, retrain: true, groups: true, wantConcat: true, wantTranscode: true},
		{name: "groups, raw remnants", opts: groups, n: 900, intern: true, literal: true, groups: true, raw: rawAll,
			wantConcat: true, wantTranscode: true},
		{name: "groups change", opts: groups, n: 900, groups: true, groupsChange: true, target: 1, maxRun: 2,
			wantConcat: true, wantFallback: true, wantReason: "group schemas differ"},
		{name: "reordered dictionaries", opts: noGroups, n: 300, dictOrders: true, wantConcat: true, wantTranscode: true},
		{name: "encrypted, certified", opts: enc, n: 600, migrate: true, wantConcat: true},
		// A transcode cannot rewrite a sealed value, so interned and inline sources fall back.
		{name: "encrypted, certified, interned+inline", opts: enc, n: 2000, retrain: true, migrate: true, wantFallback: true,
			concatEither: true},
		{name: "encrypted, uncertified", opts: enc, n: 600, wantFallback: true},
		{name: "encrypted, widened", opts: enc, n: 600, migrate: true, widen: true, wantFallback: true},
		{name: "encrypted, migration in progress", opts: enc, n: 600, migrate: true, migratePartial: true, wantConcat: true},
		{name: "schema change", opts: noGroups, n: 900, reschema: true, target: 1, maxRun: 2, wantConcat: true, wantFallback: true},
		{name: "held sections mixed", opts: groups, n: 2000, retrain: true, groups: true, heldMixed: true, wantConcat: true,
			wantTranscode: true},
	}
}

// buildColMergeArchive builds the case's archive in dir, every sealed segment columnar, and closes it.
func buildColMergeArchive(t *testing.T, dir string, tc colMergeCase) (ArchiveOptions, int) {
	t.Helper()
	opts := tc.opts
	opts.Dir = dir
	first := opts
	if tc.rawSwitch {
		first.RawRecords = -1
	}
	a, cerr := CreateArchive(first)
	if cerr != nil {
		t.Fatal(cerr)
	}
	a.c.heldBitmapsOff.Store(tc.heldMixed)
	gen := colMergeAdText
	if tc.dictOrders {
		gen = colMergeAdTextDictOrder
	}
	if tc.literal {
		gen = colMergeAdTextLiteral
	}
	otherPair := false
	if tc.groups {
		base := gen
		gen = func(i int) string { return colMergeGroupPair(base(i), i, otherPair) }
	}
	appendRange := func(lo, hi int) {
		for i := lo; i < hi; i++ {
			text := gen(i)
			ad, err := classad.Parse(text)
			if err != nil {
				t.Fatalf("%s: %v", text, err)
			}
			if err := a.Append(ad); err != nil {
				t.Fatal(err)
			}
			if tc.markers && i%97 == 0 {
				sh := a.c.shards[0]
				sh.mu.Lock()
				sh.writeMarker(sh.commitSeq, uint64(1700000000000+i))
				sh.mu.Unlock()
			}
		}
	}
	total := tc.n
	if tc.dictOrders {
		total += appendDictOrderShape(t, a)
		a.c.maintMu.Lock()
		a.c.internSealedLocked()
		a.c.maintMu.Unlock()
	}
	q := tc.n / 4
	appendRange(0, q)
	if tc.retrain {
		if _, err := a.RetrainDict(0); err != nil {
			t.Fatal(err)
		}
	}
	if tc.intern {
		a.c.maintMu.Lock()
		a.c.internSealedLocked()
		a.c.maintMu.Unlock()
	}
	if !a.BuildAndEnableSchemaScan(4096, 8) {
		t.Fatal("schema scan did not enable")
	}
	if tc.reschema {
		appendRange(q, tc.n/2)
		a.c.waitColSeal()
		gen = colMergeAdTextOther
		appendRange(tc.n/2, tc.n/2+q)
		a.c.waitColSeal()
		before := a.c.schemaScan.Load().schema
		a.c.waitColSeal()
		// Installed without the schema review, which would converge the sealed segments onto it: the
		// segments sealed before keep the old schema, and the ones after take the new.
		installFixtureSchema(t, a.c)
		if a.c.schemaScan.Load().schema == before {
			t.Fatal("setup: the reschema kept the schema")
		}
		appendRange(tc.n/2+q, tc.n)
	} else if tc.groupsChange {
		appendRange(q, tc.n/2)
		a.c.waitColSeal()
		otherPair = true
		appendRange(tc.n/2, tc.n/2+q)
		a.c.waitColSeal()
		// Re-derived as maintenance does, without converging the sealed segments onto the new set: the
		// segments sealed before keep the old group set, and the ones after take the new.
		// The new pair's group, derived from the recent records and committed as maintenance commits a
		// changed set (refreshGroupSchemas), skipping the recurrence gate a fixture cannot wait for.
		a.c.schemaMu.Lock()
		st := a.c.schemaScan.Load()
		var next []*colGroup
		for _, g := range a.c.deriveGroupSchemas(a.c.normalizeSamples(a.c.CollectSamplesRecentN(defaultSampleMax)), st.schema, 64) {
			for _, f := range g.schema.fields {
				if nm, _ := a.c.intern.Name(f.id); nm == "GSlot" {
					next = append(next, &colGroup{schema: g.schema, ids: g.ids})
					break
				}
			}
		}
		if len(next) == 0 {
			a.c.schemaMu.Unlock()
			t.Fatal("setup: no group derived for the second pair")
		}
		a.c.schemaScan.Store(&schemaScanState{schema: st.schema, hot: st.hot, cache: st.cache, groups: next})
		a.c.schemaMu.Unlock()
		appendRange(tc.n/2+q, tc.n)
	} else if tc.retrainLate || tc.rawSwitch {
		appendRange(q, tc.n/2)
		a.c.waitColSeal()
		if tc.retrainLate {
			if _, err := a.RetrainDict(0); err != nil {
				t.Fatal(err)
			}
		}
		if tc.rawSwitch {
			if err := a.Close(); err != nil {
				t.Fatal(err)
			}
			var oerr error
			if a, oerr = OpenArchive(opts); oerr != nil {
				t.Fatal(oerr)
			}
		}
		appendRange(tc.n/2, tc.n)
	} else if tc.heldMixed {
		appendRange(q, tc.n/2)
		a.c.waitColSeal()
		a.c.heldBitmapsOff.Store(false)
		appendRange(tc.n/2, tc.n)
	} else if tc.reopen {
		appendRange(q, tc.n/2)
		a.c.waitColSeal()
		if err := a.Close(); err != nil {
			t.Fatal(err)
		}
		var oerr error
		if a, oerr = OpenArchive(opts); oerr != nil {
			t.Fatal(oerr)
		}
		// Intern the rare attributes in the opposite order before any record names them.
		for _, nm := range []string{"Rare2", "Wide", "Rare1", "Rare0", "Req1", "Req0"} {
			a.c.intern.Intern(nm)
		}
		appendRange(tc.n/2, tc.n)
	} else {
		appendRange(q, tc.n)
	}
	a.c.waitColSeal()
	if sealed, col := colsealCensus(a.c); sealed < 6 || col != sealed {
		t.Fatalf("setup: %d of %d sealed segments columnar", col, sealed)
	}
	if tc.groups && !tc.groupsChange {
		if segs, grouped := colMergeGroupCensus(a.c); grouped != segs {
			t.Fatalf("setup: %d of %d sealed segments carry group columns", grouped, segs)
		}
	}
	if f, u, _ := requireHeldSectionsExact(t, "setup", a.c); tc.heldMixed && (f == 0 || u == 0) {
		t.Fatalf("setup: %d segments with held sections and %d without; the case needs both", f, u)
	}
	if raw, comp := colMergeRemnantCensus(a.c); (tc.raw == rawAll && (raw == 0 || comp != 0)) ||
		(tc.raw == rawNone && (raw != 0 || comp == 0)) || (tc.raw == rawBoth && (raw == 0 || comp == 0)) {
		t.Fatalf("setup: %d raw and %d compressed remnants", raw, comp)
	}
	if tc.migrate {
		for range 100 {
			if a.SealMigratePass(SealMigrateOptions{MaxSegments: 1000}).Done {
				break
			}
		}
		if !a.c.sealMarkerCertifies(a.c.sealMigrationStamp()) {
			t.Fatal("setup: the seal migration did not certify the archive")
		}
		a.c.waitColSeal()
	}
	if tc.widen {
		if err := a.SetEncryptedAttrs([]string{"Secret", "Cmd"}); err != nil {
			t.Fatal(err)
		}
	}
	if tc.migratePartial {
		if err := a.SetEncryptedAttrs([]string{"Secret", "Unused"}); err != nil {
			t.Fatal(err)
		}
		verified := func() bool {
			a.c.maintMu.Lock()
			defer a.c.maintMu.Unlock()
			return a.c.colMergeSealClean(a.c.shards[0], sealedRun(t, a, 1<<20), a.c.captureSealRewrite())
		}
		for range 200 {
			if verified() {
				break
			}
			if a.SealMigratePass(SealMigrateOptions{MaxSegments: 1}).Done {
				t.Fatal("setup: the seal migration finished before stopping part way")
			}
		}
		a.c.waitColSeal()
		if !verified() || a.c.sealMarkerCertifies(a.c.sealMigrationStamp()) {
			t.Fatal("setup: the migration is not part way with every sealed segment verified")
		}
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if tc.widen {
		opts.EncryptedAttrs = []string{"Secret", "Cmd"}
	}
	if tc.migratePartial {
		opts.EncryptedAttrs = []string{"Secret", "Unused"}
	}
	return opts, total
}

// appendDictOrderShape appends records that seal into adjacent segments X, Y and Z, and returns how many
// it appended. A segment dictionary lists names in first-seen order, and NAttr is an attribute some
// records carry:
//
//	X  no record has NAttr                    ClusterId Owner CompletionDate Cmd
//	Y  its first record has NAttr             ClusterId NAttr Owner CompletionDate Cmd Pad
//	Z  NAttr first appears after its first    ClusterId Owner CompletionDate Cmd Pad NAttr
//
// X is a prefix of Z, and Y holds Z's names in another order, so a merge of the three copies X and Z
// and transcodes Y. Each segment is ended by a record too large for what is left of it. The caller
// interns the sealed segments to give them their dictionaries.
func appendDictOrderShape(t *testing.T, a *Archive) int {
	t.Helper()
	rng := rand.New(rand.NewSource(1))
	pad := func() string {
		const al = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
		b := make([]byte, 4000)
		for i := range b {
			b[i] = al[rng.Intn(len(al))]
		}
		return string(b)
	}
	n := 0
	put := func(withN, big bool) {
		n++
		var sb strings.Builder
		fmt.Fprintf(&sb, "[ ClusterId = %d; ", 100000+n)
		if withN {
			sb.WriteString("NAttr = ClusterId * 7; ")
		}
		fmt.Fprintf(&sb, `Owner = "u%d"; CompletionDate = %d; Cmd = "c%d"`, n%5, 1600000000+n, n%3)
		if big {
			fmt.Fprintf(&sb, `; Pad = "%s"`, pad())
		}
		sb.WriteString(" ]")
		ad, err := classad.Parse(sb.String())
		if err != nil {
			t.Fatal(err)
		}
		if err := a.Append(ad); err != nil {
			t.Fatal(err)
		}
	}
	free := func() int {
		sh := a.c.shards[0]
		sh.mu.RLock()
		defer sh.mu.RUnlock()
		if sh.act == nil {
			return 1 << 20
		}
		return len(sh.act.data) - sh.act.used
	}
	for range 200 {
		put(false, false)
	}
	for free() > 1500 { // X
		put(false, false)
	}
	put(true, true) // Y
	for free() > 1500 {
		put(true, false)
	}
	put(false, true) // Z
	for free() > 1500 {
		put(true, false)
	}
	put(false, true) // seals Z
	return n
}

// colMergeExprs are the scans compared: full, zone-prunable ranges, index probes, a string equality,
// a disjunction, and predicates on an expression-valued field, an escaped attribute, a list and a
// nested record.
var colMergeExprs = []string{
	"true",
	"CompletionDate >= 1700000500",
	"CompletionDate < 1700000100",
	"CompletionDate >= 1700000300 && CompletionDate < 1700000400",
	"ClusterId == 234",
	"ClusterId > 700",
	`Owner == "user3"`,
	"ProcId < 2 || ProcId > 7",
	"RequestMemory > 4096",
	"Wide > 1000000",
	`member("h2", Hosts)`,
	"Nested.A == 3",
	`Site == "site4"`,
	"CompletionDate < CurrentTime",
}

// colMergeProjected are the scans whose projections colMergeReads also compares: a full scan, a
// zone-pruned range, an index probe and a disjunction.
var colMergeProjected = map[string]bool{
	"true": true, "CompletionDate >= 1700000300 && CompletionDate < 1700000400": true,
	"ClusterId == 234": true, "ProcId < 2 || ProcId > 7": true,
}

// colMergeReads is every read the differential compares, keyed by a description of the read.
func colMergeReads(t *testing.T, a *Archive, midSeq uint64) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	parse := func(e string) *vm.Query {
		q, err := vm.Parse(e)
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	for _, e := range colMergeExprs {
		q := parse(e)
		// Every ad, rendered whole, in the order the scan returns them.
		var ads []string
		for ad := range a.Query(q) {
			ads = append(ads, ad.StringWithPrivate())
		}
		out["ads "+e] = ads
		var red []string
		for ad := range a.QueryLimitRedacted(q, 0) {
			red = append(red, ad.String())
		}
		out["redacted "+e] = red
		raw := readAll(t, a.c, e)
		sort.Strings(raw)
		out["wire "+e] = raw
		if n, ok := a.CountConstraint(e); ok {
			out["count "+e] = []string{fmt.Sprint(n)}
		}
		if st, ok := a.NumStatsQuery(q, "CompletionDate"); ok {
			out["numstats "+e] = []string{fmt.Sprintf("%+v", st)}
		}
		if !colMergeProjected[e] {
			continue
		}
		for _, p := range [][]string{{"ClusterId", "Owner"}, {"RequestMemory", "Requirements"}, {"Wide", "Hosts", "Nested"}} {
			var proj []string
			for w := range a.c.QueryRawWire(q, p, false) {
				proj = append(proj, adSummary(t, a.c, w))
			}
			sort.Strings(proj)
			out[fmt.Sprintf("project %v where %s", p, e)] = proj
			var vals []string
			for row := range a.QueryProject(q, p) {
				vals = append(vals, fmt.Sprint(row))
			}
			sort.Strings(vals)
			out[fmt.Sprintf("values %v where %s", p, e)] = vals
		}
	}
	if gc, ok := a.GroupCountAll("Owner"); ok {
		var rows []string
		for _, g := range gc {
			rows = append(rows, fmt.Sprintf("%+v", g))
		}
		sort.Strings(rows)
		out["groupcount Owner"] = rows
	}
	if gs, ok := a.GroupStatsAll("Owner", []string{"CompletionDate", "ProcId"}); ok {
		var rows []string
		for _, g := range gs {
			rows = append(rows, fmt.Sprintf("%+v", g))
		}
		sort.Strings(rows)
		out["groupstats Owner"] = rows
	}
	// A watch replaying everything, and one catching up from the middle of the merged range.
	out["watch replay"] = colMergeWatch(t, a, nil)
	out["watch catch-up"] = colMergeWatch(t, a, encodeCursor(a.c.hub.epoch, []uint64{midSeq}))
	return out
}

// colMergeWatch collects a watch's events up to WatchSynced, rendered.
func colMergeWatch(t *testing.T, a *Archive, cursor []byte) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	events, err := a.Watch(ctx, cursor)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for ev := range events {
		switch ev.Kind {
		case WatchSynced:
			return out
		case WatchUpsert:
			out = append(out, fmt.Sprintf("upsert %x %s", ev.Key, ev.Ad.StringWithPrivate()))
		default:
			out = append(out, fmt.Sprintf("kind %d %x", ev.Kind, ev.Key))
		}
	}
	t.Fatal("watch ended before WatchSynced")
	return nil
}

// colMergeGroupCensus counts the columnar sealed segments, and those whose payload carries at least one
// group schema with a built group block.
func colMergeGroupCensus(c *Collection) (segs, grouped int) {
	for _, sh := range c.shards {
		sh.mu.RLock()
		for _, s := range sh.segs {
			if s == nil || s == sh.act || !s.columnarized() {
				continue
			}
			segs++
			cs := s.colNative.Load().seg
			built := false
			for _, g := range cs.groups {
				for _, gb := range g.blocks {
					if gb != nil && gb.blk != nil && gb.blk.n > 0 {
						built = true
					}
				}
			}
			if len(cs.groups) > 0 && built {
				grouped++
			}
		}
		sh.mu.RUnlock()
	}
	return segs, grouped
}

// colMergeRemnantCensus counts the remnants of the sealed segments stored raw and compressed.
func colMergeRemnantCensus(c *Collection) (raw, compressed int) {
	for _, sh := range c.shards {
		sh.mu.RLock()
		for _, s := range sh.segs {
			if s == nil || s == sh.act || !s.columnarized() {
				continue
			}
			for off := 0; off < s.used; {
				o := uint32(off)
				tl := recTotalLen(s.data, o)
				if tl == 0 {
					break
				}
				if !recIsMarker(s.data, o) {
					if recIsRaw(s.data, o) {
						raw++
					} else {
						compressed++
					}
				}
				off += int(tl)
			}
		}
		sh.mu.RUnlock()
	}
	return raw, compressed
}

// requireRawPayloadVersions fails unless every columnar sealed segment's payload is version 4 exactly
// when one of its records is stored raw: a raw record under an older payload is read as damage by a
// build that predates raw records, and a version 4 payload with none refuses such a build for nothing.
func requireRawPayloadVersions(t *testing.T, what string, c *Collection) {
	t.Helper()
	for _, sh := range c.shards {
		sh.mu.RLock()
		for _, s := range sh.segs {
			cn := (*colNative)(nil)
			if s != nil && s != sh.act {
				cn = s.colNative.Load()
			}
			if cn == nil {
				continue
			}
			hasRaw := false
			for off := 0; off < s.used; {
				o := uint32(off)
				tl := recTotalLen(s.data, o)
				if tl == 0 {
					break
				}
				if !recIsMarker(s.data, o) && recIsRaw(s.data, o) {
					hasRaw = true
				}
				off += int(tl)
			}
			// The payload says the records may be raw exactly when some are.
			_, v, err := splitColPayload(recPayload(s.data, cn.rec))
			if err != nil || v != colPayloadMaxVersion || cn.seg.rawRecords != hasRaw {
				t.Errorf("%s: segment %d payload version %d (err %v) marked raw %v with raw records %v", what, s.id, v, err, cn.seg.rawRecords, hasRaw)
			}
		}
		sh.mu.RUnlock()
	}
}

// requireCleanFsck fails unless an fsck of the closed store at dir finds nothing damaged or undecodable.
func requireCleanFsck(t *testing.T, what, dir string) {
	t.Helper()
	rep, err := Fsck(dir)
	if err != nil {
		t.Fatal(err)
	}
	if recs, runs, bad := rep.Totals(); runs != 0 || bad != 0 || recs == 0 {
		t.Errorf("%s: fsck: %d records, %d damaged runs, %d damaged records\n%s", what, recs, runs, bad, rep)
	}
	if segs, recs := rep.Undecodable(); segs != 0 || recs != 0 {
		t.Errorf("%s: fsck: %d undecodable segments, %d records\n%s", what, segs, recs, rep)
	}
}

func diffColMergeReads(t *testing.T, what string, want, got map[string][]string) {
	t.Helper()
	bad := 0
	names := make([]string, 0, len(want))
	for k := range want {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		w, g := want[k], got[k]
		if slices.Equal(w, g) {
			continue
		}
		bad++
		if bad > 6 {
			continue
		}
		first := -1
		for i := range min(len(w), len(g)) {
			if w[i] != g[i] {
				first = i
				break
			}
		}
		if first >= 0 {
			t.Errorf("%s: %s: row %d differs:\n  want %s\n  got  %s", what, k, first, w[first], g[first])
		} else {
			t.Errorf("%s: %s: %d rows, want %d", what, k, len(g), len(w))
		}
	}
	for k := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("%s: read %q answered only after the merge", what, k)
		}
	}
	if bad > 6 {
		t.Errorf("%s: %d reads differ in all", what, bad)
	}
}

// renderZones renders a zone map with attribute names, in name order.
func renderZones(c *Collection, z map[uint32]zoneRange) string {
	var parts []string
	for id, r := range z {
		nm, _ := c.intern.Name(id)
		parts = append(parts, fmt.Sprintf("%s=%+v", strings.ToLower(nm), r))
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

// requireExactZones fails unless every sealed segment's zone map is exactly what its records give: a
// merge assembles the map from its sources', and a map that under-reports prunes real matches.
func requireExactZones(t *testing.T, what string, c *Collection) {
	t.Helper()
	for _, sh := range c.shards {
		sh.mu.RLock()
		attrs, inline := sh.zoneAttrs, sh.zoneInline
		var segs []*segment
		for _, s := range sh.segs {
			if s != nil && s != sh.act && s.used > 0 {
				segs = append(segs, s)
			}
		}
		sh.mu.RUnlock()
		for _, s := range segs {
			got := renderZones(c, s.zones)
			want := renderZones(c, computeSegZones(c, s, s.used, attrs, inline, sh.sealsName))
			if got != want {
				t.Errorf("%s: segment %d zone map %s, its records give %s", what, s.id, got, want)
			}
		}
	}
}

// colMergeOutcome is what the merge pass over one copy of a case's archive did and read back.
type colMergeOutcome struct {
	live, reopened                    map[string][]string
	concatenated, fellBack            int
	transcoded, recompressed, rekeyed int
	reasons                           []string
	// segs and grouped are colMergeGroupCensus after the merge.
	segs, grouped int
	// heldWith and heldWithout count the merged archive's segments with and without held sections, and
	// heldMixedRuns the concatenated merges whose sources had both.
	heldWith, heldWithout, heldMixedRuns int
}

// mergeColMergeArchive opens the archive at opts.Dir, runs a merge pass with the concatenating path
// enabled or not, and returns what it did and the reads after it, live and reopened.
func mergeColMergeArchive(t *testing.T, opts ArchiveOptions, tc colMergeCase, midSeq uint64, concat bool) colMergeOutcome {
	t.Helper()
	a, oerr := OpenArchive(opts)
	if oerr != nil {
		t.Fatal(oerr)
	}
	var o colMergeOutcome
	a.c.colMergeSeams.Store(&colMergeSeams{
		disabled: !concat,
		refused:  func(r string) { o.fellBack++; o.reasons = append(o.reasons, r) },
		built: func(st colMergeStats) {
			o.concatenated++
			o.transcoded += st.transcoded
			o.recompressed += st.recompressed
			o.rekeyed += st.rekeyed
			if st.heldCarried > 0 && st.heldLearned > 0 {
				o.heldMixedRuns++
			}
		},
	})
	target := tc.target
	if target == 0 {
		target = 3
	}
	if n := a.MergePass(MergeOptions{TargetSegments: target, TriggerSegments: target, MinMergeBytes: 1, KeepRecent: 1,
		MaxRun: tc.maxRun}); n == 0 {
		t.Fatal("no merges ran")
	}
	t.Logf("concat=%v: %d concatenated (transcoded %d records, recompressed %d, rekeyed %d sources), %d fell back %q",
		concat, o.concatenated, o.transcoded, o.recompressed, o.rekeyed, o.fellBack, o.reasons)
	requireColumnar(t, "merged", a.c)
	requireRawPayloadVersions(t, "merged", a.c)
	o.segs, o.grouped = colMergeGroupCensus(a.c)
	o.heldWith, o.heldWithout, _ = requireHeldSectionsExact(t, "merged", a.c)
	o.live = colMergeReads(t, a, midSeq)
	requireExactZones(t, "merged", a.c)
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	requireCleanFsck(t, "merged", opts.Dir)
	r, err := OpenArchive(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	requireColumnar(t, "merged, reopened", r.c)
	requireHeldSectionsExact(t, "merged, reopened", r.c)
	requireRawPayloadVersions(t, "merged, reopened", r.c)
	o.reopened = colMergeReads(t, r, midSeq)
	return o
}

// runColMergeCase builds the named case's archive once and, each on its own copy of it:
//   - merges it with the concatenating path, requires the paths the case names to have run, and
//     compares every read with the archive before the merge, live and after a reopen;
//   - merges it with the row-form rewrite and compares the same way, and the two merges with each other;
//   - for a case whose merges all concatenate, stages a concatenated merge of every sealed segment,
//     abandons it as a crash after its intent marker and before the rename would, and requires the next
//     open to finish the merge from the staged file alone with every read unchanged.
func runColMergeCase(t *testing.T, name string) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	t.Parallel()
	cases := colMergeCases()
	i := slices.IndexFunc(cases, func(c colMergeCase) bool { return c.name == name })
	if i < 0 {
		t.Fatalf("no case %q", name)
	}
	tc := cases[i]
	src := t.TempDir()
	opts, total := buildColMergeArchive(t, src, tc)

	// The reference: the archive as built, before any merge.
	opts.Dir = src
	a, err := OpenArchive(opts)
	if err != nil {
		t.Fatal(err)
	}
	midSeq := a.c.shards[0].commitSeq / 2
	want := colMergeReads(t, a, midSeq)
	if err = a.Close(); err != nil {
		t.Fatal(err)
	}
	if len(want["ads true"]) != total {
		t.Fatalf("reference reads %d ads, want %d", len(want["ads true"]), total)
	}

	opts.Dir = copyTree(t, src)
	o := mergeColMergeArchive(t, opts, tc, midSeq, true)
	switch {
	case tc.wantConcat && o.concatenated == 0:
		t.Errorf("no merge concatenated (refusals: %q)", o.reasons)
	case !tc.wantConcat && !tc.concatEither && o.concatenated != 0:
		t.Errorf("%d merges concatenated; the case must fall back", o.concatenated)
	}
	if tc.wantFallback && o.fellBack == 0 {
		t.Error("no merge fell back")
	}
	if !tc.wantFallback && o.fellBack != 0 {
		t.Errorf("%d merges fell back: %q", o.fellBack, o.reasons)
	}
	if tc.wantReason != "" && !slices.Contains(o.reasons, tc.wantReason) {
		t.Errorf("no merge was refused with %q: %q", tc.wantReason, o.reasons)
	}
	if tc.groups && !tc.groupsChange {
		// The merged segments carry group columns as their sources did.
		if segs, grouped := o.segs, o.grouped; grouped != segs {
			t.Errorf("after the merge %d of %d sealed segments carry group columns", grouped, segs)
		}
	}
	if tc.wantTranscode && o.transcoded == 0 {
		t.Error("no record was transcoded")
	}
	if tc.wantRekey && o.rekeyed == 0 {
		t.Error("no cold tail was rekeyed")
	}
	if tc.wantRecompress && o.recompressed == 0 {
		t.Error("no record was stored afresh under the merged codec")
	}
	if tc.heldMixed {
		// Every concatenated merge carried its sources' held sections or learned them, and a segment
		// left without one is a source no merge reached.
		_, before, _ := requireHeldSectionsExact(t, "before", mustOpenArchive(t, opts, src).c)
		t.Logf("held sections: %d segments without before the merge, %d with and %d without after", before,
			o.heldWith, o.heldWithout)
		if o.heldWithout >= before {
			t.Errorf("the merge left %d segments without held sections, of %d", o.heldWithout, before)
		}
		if o.heldMixedRuns == 0 {
			t.Error("no concatenated merge mixed sources with and without held sections")
		}
	}
	diffColMergeReads(t, "concatenated", want, o.live)
	diffColMergeReads(t, "concatenated, reopened", want, o.reopened)

	opts.Dir = copyTree(t, src)
	row := mergeColMergeArchive(t, opts, tc, midSeq, false)
	if row.concatenated != 0 {
		t.Fatalf("the row-form merge concatenated %d runs", row.concatenated)
	}
	diffColMergeReads(t, "row-form", want, row.live)
	diffColMergeReads(t, "row-form, reopened", want, row.reopened)
	diffColMergeReads(t, "concatenated vs row-form", row.live, o.live)

	if tc.wantConcat && !tc.wantFallback {
		opts.Dir = copyTree(t, src)
		colMergeCrashBeforeCommit(t, opts, midSeq, want)
	}
}

// colMergeCaseNames lists the cases a TestColumnarMerge_ function runs; TestColumnarMergeEveryCaseRuns
// holds it to colMergeCases, so a case added to the table without a test fails.
var colMergeCaseNames = []string{
	"inline", "inline, two numberings", "two codecs", "raw remnants", "compressed remnants",
	"raw and compressed remnants", "raw and compressed remnants, two codecs", "interned+inline", "groups", "groups, raw remnants", "groups change",
	"reordered dictionaries", "encrypted, certified", "encrypted, certified, interned+inline",
	"encrypted, uncertified", "encrypted, widened", "encrypted, migration in progress", "schema change",
	"held sections mixed",
}

func TestColumnarMergeEveryCaseRuns(t *testing.T) {
	t.Parallel()
	var names []string
	for _, c := range colMergeCases() {
		names = append(names, c.name)
	}
	if !slices.Equal(names, colMergeCaseNames) {
		t.Errorf("cases %q, tests %q", names, colMergeCaseNames)
	}
}

// One top-level test per case, so the suite's shard packer can place each on its own.
func TestColumnarMerge_Inline(t *testing.T)        { runColMergeCase(t, "inline") }
func TestColumnarMerge_TwoNumberings(t *testing.T) { runColMergeCase(t, "inline, two numberings") }
func TestColumnarMerge_TwoCodecs(t *testing.T)     { runColMergeCase(t, "two codecs") }
func TestColumnarMerge_RawRemnants(t *testing.T)   { runColMergeCase(t, "raw remnants") }
func TestColumnarMerge_CompressedRemnants(t *testing.T) {
	runColMergeCase(t, "compressed remnants")
}
func TestColumnarMerge_RawAndCompressed(t *testing.T) {
	runColMergeCase(t, "raw and compressed remnants")
}
func TestColumnarMerge_RawAndCompressedTwoCodecs(t *testing.T) {
	runColMergeCase(t, "raw and compressed remnants, two codecs")
}
func TestColumnarMerge_InternedAndInline(t *testing.T) { runColMergeCase(t, "interned+inline") }
func TestColumnarMerge_Groups(t *testing.T)            { runColMergeCase(t, "groups") }
func TestColumnarMerge_GroupsRawRemnants(t *testing.T) { runColMergeCase(t, "groups, raw remnants") }
func TestColumnarMerge_GroupsChange(t *testing.T)      { runColMergeCase(t, "groups change") }
func TestColumnarMerge_ReorderedDictionaries(t *testing.T) {
	runColMergeCase(t, "reordered dictionaries")
}
func TestColumnarMerge_EncryptedCertified(t *testing.T) { runColMergeCase(t, "encrypted, certified") }
func TestColumnarMerge_EncryptedInternedAndInline(t *testing.T) {
	runColMergeCase(t, "encrypted, certified, interned+inline")
}
func TestColumnarMerge_EncryptedUncertified(t *testing.T) {
	runColMergeCase(t, "encrypted, uncertified")
}
func TestColumnarMerge_EncryptedWidened(t *testing.T) { runColMergeCase(t, "encrypted, widened") }
func TestColumnarMerge_EncryptedMigrating(t *testing.T) {
	runColMergeCase(t, "encrypted, migration in progress")
}
func TestColumnarMerge_SchemaChange(t *testing.T) { runColMergeCase(t, "schema change") }
func TestColumnarMerge_HeldMixed(t *testing.T)    { runColMergeCase(t, "held sections mixed") }

// mustOpenArchive opens a copy of the archive at src with opts, closed at the test's end.
func mustOpenArchive(t *testing.T, opts ArchiveOptions, src string) *Archive {
	t.Helper()
	opts.Dir = copyTree(t, src)
	a, err := OpenArchive(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a
}

// colMergeCrashBeforeCommit stages a concatenated merge of every sealed segment of the archive at
// opts.Dir, abandons it as a crash after its intent marker and before the rename would, and requires
// the next open to finish the merge from the staged file alone with every read equal to want: the staged
// file must be a whole segment by itself.
func colMergeCrashBeforeCommit(t *testing.T, opts ArchiveOptions, midSeq uint64, want map[string][]string) {
	t.Helper()
	dir := opts.Dir
	a, oerr := OpenArchive(opts)
	if oerr != nil {
		t.Fatal(oerr)
	}
	run := sealedRun(t, a, 1<<20)
	var srcNames []string
	for _, s := range run {
		srcNames = append(srcNames, filepath.Base(s.path))
	}
	shardDir := filepath.Dir(run[0].path)
	var staged string
	var reasons []string
	keep := filepath.Join(t.TempDir(), "staged")
	a.c.colMergeSeams.Store(&colMergeSeams{
		refused: func(r string) { reasons = append(reasons, r) },
		staged: func(out *segment) bool {
			staged = filepath.Base(out.path)
			copyFile(t, out.path, keep)
			return false
		},
	})
	a.c.maintMu.Lock()
	ok := a.c.mergeSegments(a.c.shards[0], run)
	a.c.maintMu.Unlock()
	if ok {
		t.Fatal("the merge committed though the staged hook abandoned it")
	}
	if staged == "" {
		t.Fatalf("the merge was not concatenated: %q", reasons)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	// The crash: the staged output and the marker naming its sources are on disk, nothing else moved.
	copyFile(t, keep, filepath.Join(shardDir, staged))
	if err := writeFileSync(filepath.Join(shardDir, staged+mergeMarkerSuffix), []byte(strings.Join(srcNames, "\n"))); err != nil {
		t.Fatal(err)
	}
	r, oerr := OpenArchive(opts)
	if oerr != nil {
		t.Fatal(oerr)
	}
	final := mergedFinalName(staged)
	for _, n := range srcNames {
		if _, err := os.Stat(filepath.Join(shardDir, n)); err == nil && n != final {
			t.Errorf("source %s survived the recovered merge", n)
		}
	}
	if got := len(sealedRun(t, r, 1<<20)); got != 1 {
		t.Errorf("%d sealed segments after recovery, want the 1 merged one", got)
	}
	requireColumnar(t, "recovered", r.c)
	requireRawPayloadVersions(t, "recovered", r.c)
	diffColMergeReads(t, "recovered", want, colMergeReads(t, r, midSeq))
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	requireCleanFsck(t, "recovered", dir)
}

// TestColumnarMergeTakesBaseDictionary merges an X, Y, Z run (appendDictOrderShape) directly: X and Z are
// copied, Y is transcoded, and the merged dictionary is Z's. Y's dictionary has Z's length but not its
// order, and was once written in Z's place, so records keyed by Z's ids read the wrong attributes.
func TestColumnarMergeTakesBaseDictionary(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	t.Parallel()
	c, err := NewZSTDCodec(nil)
	if err != nil {
		t.Fatal(err)
	}
	opts := ArchiveOptions{Dir: t.TempDir(), SegmentSize: 1 << 14, GroupSchemaCount: -1, Codec: c}
	a, err := CreateArchive(opts)
	if err != nil {
		t.Fatal(err)
	}
	appendDictOrderShape(t, a)
	a.c.maintMu.Lock()
	a.c.internSealedLocked()
	a.c.maintMu.Unlock()
	if !a.BuildAndEnableSchemaScan(4096, 8) {
		t.Fatal("schema scan did not enable")
	}
	a.c.waitColSeal()

	dictOf := func(s *segment) []string {
		d := s.dict.Load()
		if d == nil {
			return nil
		}
		var out []string
		for id := uint32(0); id < d.count(); id++ {
			out = append(out, string(d.name(id)))
		}
		return out
	}
	segs := sealedRun(t, a, 1<<20)
	var run []*segment
	for k := 0; k+2 < len(segs); k++ {
		x, y, z := dictOf(segs[k]), dictOf(segs[k+1]), dictOf(segs[k+2])
		if x != nil && len(y) == len(z) && !slices.Equal(y, z) && isPrefix(x, z) && !isPrefix(x, y) {
			run = segs[k : k+3]
			break
		}
	}
	if run == nil {
		t.Fatal("setup: no X, Y, Z run of segments")
	}
	for _, s := range run {
		if !s.columnarized() {
			t.Fatal("setup: the run is not columnar")
		}
	}
	render := func(a *Archive) []string {
		var out []string
		q, perr := vm.Parse("true")
		if perr != nil {
			t.Fatal(perr)
		}
		for ad := range a.Query(q) {
			out = append(out, ad.StringWithPrivate())
		}
		return out
	}
	diff := func(what string, want, got []string) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s: %d ads, want %d", what, len(got), len(want))
		}
		bad := 0
		for i := range want {
			if want[i] != got[i] {
				bad++
				if bad <= 3 {
					t.Errorf("%s: ad %d differs:\n  want %s\n  got  %s", what, i, want[i], got[i])
				}
			}
		}
		if bad > 0 {
			t.Errorf("%s: %d of %d ads differ", what, bad, len(want))
		}
	}
	want := render(a)
	base := dictOf(run[2]) // read now: the merge unmaps its sources
	var st colMergeStats
	built := false
	a.c.colMergeSeams.Store(&colMergeSeams{built: func(s colMergeStats) { st, built = s, true }})
	concat0, transcoded0, _, _ := ColumnarMerges()
	a.c.maintMu.Lock()
	ok := a.c.mergeSegments(a.c.shards[0], run)
	a.c.maintMu.Unlock()
	if !ok || !built || st.transcoded == 0 {
		t.Fatal("the run was not merged by concatenation with Y transcoded")
	}
	// The process-wide counters only grow, so other tests running alongside cannot hide this merge.
	if concat1, transcoded1, _, _ := ColumnarMerges(); concat1 <= concat0 || transcoded1-transcoded0 < int64(st.transcoded) {
		t.Errorf("ColumnarMerges did not count the merge: concatenated %d -> %d, transcoded %d -> %d",
			concat0, concat1, transcoded0, transcoded1)
	}
	sh := a.c.shards[0]
	sh.mu.RLock()
	merged := dictOf(sh.segs[run[0].id])
	sh.mu.RUnlock()
	if !isPrefix(base, merged) {
		t.Errorf("merged dictionary %q does not extend the base %q", merged, base)
	}
	diff("merged", want, render(a))
	if err = a.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := OpenArchive(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	diff("merged, reopened", want, render(r))
}

// TestColumnarMergeCompressedIntoRawSource merges a segment sealed with RawRecords negative (compressed
// remnants, a payload not marked raw) with the next one, sealed by default (raw remnants, marked raw).
// The output carries both kinds of remnant as they were stored, so its payload must be marked raw, every
// read must be unchanged, and an fsck of the store must be clean.
func TestColumnarMergeCompressedIntoRawSource(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	t.Parallel()
	var tc colMergeCase
	for _, c := range colMergeCases() {
		if c.name == "raw and compressed remnants, two codecs" {
			tc = c
		}
	}
	if !tc.rawSwitch {
		t.Fatal("setup: the raw-and-compressed case is gone")
	}
	tc.retrainLate = false // one codec, so the only difference between the two sources is raw or not
	dir := t.TempDir()
	opts, _ := buildColMergeArchive(t, dir, tc)
	opts.Dir = dir
	a, err := OpenArchive(opts)
	if err != nil {
		t.Fatal(err)
	}
	midSeq := a.c.shards[0].commitSeq / 2
	want := colMergeReads(t, a, midSeq)
	// Whether the stored payload is marked raw, read from its bytes rather than the published segment.
	markedRaw := func(s *segment) bool {
		cs, perr := unmarshalColPayload(recPayload(s.data, s.colNative.Load().rec), identityCodec{}, a.c.intern.Intern)
		if perr != nil {
			t.Fatal(perr)
		}
		return cs.rawRecords
	}
	segs := sealedRun(t, a, 1<<20)
	var run []*segment
	for k := 0; k+1 < len(segs); k++ {
		if !markedRaw(segs[k]) && markedRaw(segs[k+1]) {
			run = segs[k : k+2]
			break
		}
	}
	if run == nil {
		t.Fatal("setup: no compressed segment followed by a raw one")
	}
	built := false
	a.c.colMergeSeams.Store(&colMergeSeams{built: func(colMergeStats) { built = true }})
	a.c.maintMu.Lock()
	ok := a.c.mergeSegments(a.c.shards[0], run)
	a.c.maintMu.Unlock()
	if !ok || !built {
		t.Fatal("the pair was not merged by concatenation")
	}
	sh := a.c.shards[0]
	sh.mu.RLock()
	out := sh.segs[run[0].id]
	sh.mu.RUnlock()
	if !markedRaw(out) {
		t.Error("merged payload is not marked raw")
	}
	raw, comp := 0, 0
	for off := 0; off < out.used; {
		o := uint32(off)
		tl := recTotalLen(out.data, o)
		if tl == 0 {
			break
		}
		if !recIsMarker(out.data, o) {
			if recIsRaw(out.data, o) {
				raw++
			} else {
				comp++
			}
		}
		off += int(tl)
	}
	if raw == 0 || comp == 0 {
		t.Errorf("merged segment holds %d raw and %d compressed remnants, want both", raw, comp)
	}
	requireRawPayloadVersions(t, "merged", a.c)
	diffColMergeReads(t, "merged", want, colMergeReads(t, a, midSeq))
	if err = a.Close(); err != nil {
		t.Fatal(err)
	}
	requireCleanFsck(t, "merged", dir)
	r, err := OpenArchive(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	diffColMergeReads(t, "merged, reopened", want, colMergeReads(t, r, midSeq))
}
