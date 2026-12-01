package collections

import (
	"context"
	"fmt"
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
	return base + fmt.Sprintf(`; Requirements = (TARGET.Memory >= RequestMemory) && (TARGET.Arch == "X86_64"); `+
		`Hosts = {"h%d", "h%d"}; Nested = [ A = %d; B = "x" ]; Secret = "s%d"; Req%d = MY.ProcId + %d ]`,
		i%5, i%3, i%4, i, i%2, i%3)
}

// colMergeAdTextOther is a second ad shape, for an archive whose schema changes part way.
func colMergeAdTextOther(i int) string {
	return fmt.Sprintf(`[ ClusterId = %d; Site = "site%d"; Slots = %d; CompletionDate = %d; `+
		`Requirements = TARGET.Slots > %d ]`, i, i%11, i%40, 1700000000+i, i%4)
}

type colMergeCase struct {
	name string
	// opts are the archive's options (Dir is filled in).
	opts ArchiveOptions
	n    int
	// retrain resealls the archive, interned, after the first quarter of the records, before any
	// schema exists: the merge then sees interned and inline sources together.
	retrain bool
	// reschema appends the second half in another shape and installs a schema derived over both shapes
	// part way through it, so the sources carry different schemas.
	reschema bool
	// reopen closes and reopens the archive half way, so the two halves' globally-keyed cold tails
	// carry ids from two numberings, and the second half introduces its rare attributes in another
	// order so the numberings disagree.
	reopen bool
	// retrainLate retrains the compression dictionary half way, after the schema exists: the segments
	// sealed before keep the old codec, so a merge across the two recompresses.
	retrainLate bool
	// markers writes a time checkpoint every so many records.
	markers bool
	// migrate runs the seal migration to completion before the merge, which certifies the archive.
	migrate bool
	// widen adds an attribute to the sealing policy after the fixture is built.
	widen bool
	// wantConcat and wantFallback say which paths the merge pass must have taken at least once
	// (and, for a false wantFallback, never).
	wantConcat, wantFallback bool
	// concatEither skips the check that no merge concatenated when wantConcat is false.
	concatEither bool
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
	groups.GroupSchemaCount = 2
	noGroups := base()
	noGroups.GroupSchemaCount = -1
	return []colMergeCase{
		{name: "inline", opts: noGroups, n: 3000, markers: true, wantConcat: true},
		{name: "inline, two numberings", opts: noGroups, n: 3000, reopen: true, wantConcat: true},
		{name: "two codecs", opts: noGroups, n: 3000, retrainLate: true, markers: true, wantConcat: true},
		{name: "interned+inline", opts: noGroups, n: 3000, retrain: true, markers: true, wantConcat: true},
		{name: "groups", opts: groups, n: 3000, retrain: true, wantConcat: true},
		{name: "encrypted, certified", opts: enc, n: 2000, migrate: true, wantConcat: true},
		// A transcode cannot rewrite a sealed value, so interned and inline sources fall back.
		{name: "encrypted, certified, interned+inline", opts: enc, n: 2000, retrain: true, migrate: true, wantFallback: true, concatEither: true},
		{name: "encrypted, uncertified", opts: enc, n: 2000, wantFallback: true},
		{name: "encrypted, widened", opts: enc, n: 2000, migrate: true, widen: true, wantFallback: true},
		{name: "schema change", opts: noGroups, n: 3000, reschema: true, wantConcat: true, wantFallback: true},
	}
}

// buildColMergeArchive builds the case's archive in dir, every sealed segment columnar, and closes it.
func buildColMergeArchive(t *testing.T, dir string, tc colMergeCase) ArchiveOptions {
	t.Helper()
	opts := tc.opts
	opts.Dir = dir
	a, cerr := CreateArchive(opts)
	if cerr != nil {
		t.Fatal(cerr)
	}
	gen := colMergeAdText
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
	q := tc.n / 4
	appendRange(0, q)
	if tc.retrain {
		if _, err := a.RetrainDict(0); err != nil {
			t.Fatal(err)
		}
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
	} else if tc.retrainLate {
		appendRange(q, tc.n/2)
		a.c.waitColSeal()
		if _, err := a.RetrainDict(0); err != nil {
			t.Fatal(err)
		}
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
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if tc.widen {
		opts.EncryptedAttrs = []string{"Secret", "Cmd"}
	}
	return opts
}

// colMergeExprs are the scans compared: full, zone-prunable ranges, index probes, a string equality,
// a disjunction, and predicates on an expression-valued field, an escaped attribute, a list and a
// nested record.
var colMergeExprs = []string{
	"true",
	"CompletionDate >= 1700001500",
	"CompletionDate < 1700000300",
	"CompletionDate >= 1700000900 && CompletionDate < 1700001100",
	"ClusterId == 1234",
	"ClusterId > 2500",
	`Owner == "user3"`,
	"ProcId < 2 || ProcId > 7",
	"RequestMemory > 4096",
	"Wide > 1000000",
	`member("h2", Hosts)`,
	"Nested.A == 3",
	`Site == "site4"`,
}

// colMergeReads is every read the differential compares, keyed by a description of the read.
func colMergeReads(t *testing.T, a *Archive, keys [][]byte, midSeq uint64) map[string][]string {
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
		if st, ok := a.NumStatsQuery(q, "CompletionDate"); ok {
			out["numstats "+e] = []string{fmt.Sprintf("%+v", st)}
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
	// Point reads by key.
	var gets []string
	for _, k := range keys {
		ad, ok := a.c.Get(k)
		if !ok {
			gets = append(gets, fmt.Sprintf("%x: <missing>", k))
			continue
		}
		gets = append(gets, fmt.Sprintf("%x: %s", k, ad.StringWithPrivate()))
	}
	out["get"] = gets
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

// colMergeKeys returns every record key the archive holds, from its segments.
func colMergeKeys(c *Collection) [][]byte {
	var keys [][]byte
	for _, sh := range c.shards {
		sh.mu.RLock()
		for _, s := range sh.segs {
			if s == nil {
				continue
			}
			for off := 0; off < s.used; {
				o := uint32(off)
				tl := recTotalLen(s.data, o)
				if tl == 0 {
					break
				}
				if !recIsMarker(s.data, o) {
					keys = append(keys, append([]byte(nil), recKey(s.data, o)...))
				}
				off += int(tl)
			}
		}
		sh.mu.RUnlock()
	}
	return keys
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

// mergeColMergeArchive opens dir, merges it with the concatenating path enabled or not, and returns
// the reads after the merge, live and reopened, with the zone maps after the merge.
func mergeColMergeArchive(t *testing.T, opts ArchiveOptions, keys [][]byte, midSeq uint64, concat bool) (live, reopened map[string][]string, concatenated, fellBack int64) {
	t.Helper()
	colMergeDisabled = !concat
	defer func() { colMergeDisabled = false }()
	a, oerr := OpenArchive(opts)
	if oerr != nil {
		t.Fatal(oerr)
	}
	c0, t0, r0, f0 := ColumnarMerges()
	k0 := colMergeRekeyed.Load()
	if n := a.MergePass(MergeOptions{TargetSegments: 3, TriggerSegments: 3, MinMergeBytes: 1, KeepRecent: 1}); n == 0 {
		t.Fatal("no merges ran")
	}
	c1, t1, r1, f1 := ColumnarMerges()
	t.Logf("concat=%v: transcoded %d records, recompressed %d, rekeyed %d sources", concat, t1-t0, r1-r0, colMergeRekeyed.Load()-k0)
	requireColumnar(t, "merged", a.c)
	live = colMergeReads(t, a, keys, midSeq)
	requireExactZones(t, "merged", a.c)
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := OpenArchive(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	requireColumnar(t, "merged, reopened", r.c)
	reopened = colMergeReads(t, r, keys, midSeq)
	return live, reopened, c1 - c0, f1 - f0
}

func TestColumnarMergeMatchesRowFormRewrite(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	var reasons []string
	colMergeRefuseHook = func(r string) { reasons = append(reasons, r) }
	defer func() { colMergeRefuseHook = nil }()
	for _, tc := range colMergeCases() {
		t.Run(tc.name, func(t *testing.T) {
			reasons = reasons[:0]
			src := t.TempDir()
			opts := buildColMergeArchive(t, src, tc)

			// The reference: the archive as built, before any merge.
			opts.Dir = src
			a, err := OpenArchive(opts)
			if err != nil {
				t.Fatal(err)
			}
			keys := colMergeKeys(a.c)
			midSeq := a.c.shards[0].commitSeq / 2
			want := colMergeReads(t, a, keys, midSeq)
			if err := a.Close(); err != nil {
				t.Fatal(err)
			}
			if len(want["ads true"]) != tc.n {
				t.Fatalf("reference reads %d ads, want %d", len(want["ads true"]), tc.n)
			}

			opts.Dir = copyTree(t, src)
			live, reopened, concat, fellBack := mergeColMergeArchive(t, opts, keys, midSeq, true)
			t.Logf("concatenated %d, fell back %d %q", concat, fellBack, reasons)
			if tc.wantConcat && concat == 0 {
				t.Errorf("no merge concatenated (refusals: %q)", reasons)
			}
			if !tc.wantConcat && !tc.concatEither && concat != 0 {
				t.Errorf("%d merges concatenated; the case must fall back", concat)
			}
			if tc.wantFallback && fellBack == 0 {
				t.Error("no merge fell back")
			}
			if !tc.wantFallback && fellBack != 0 {
				t.Errorf("%d merges fell back: %q", fellBack, reasons)
			}
			diffColMergeReads(t, "concatenated", want, live)
			diffColMergeReads(t, "concatenated, reopened", want, reopened)

			opts.Dir = copyTree(t, src)
			rowLive, rowReopened, rowConcat, _ := mergeColMergeArchive(t, opts, keys, midSeq, false)
			if rowConcat != 0 {
				t.Fatalf("the row-form merge concatenated %d runs", rowConcat)
			}
			diffColMergeReads(t, "row-form", want, rowLive)
			diffColMergeReads(t, "row-form, reopened", want, rowReopened)
			diffColMergeReads(t, "concatenated vs row-form", rowLive, live)
		})
	}
}

// TestColumnarMergeCrashBeforeCommit stages a concatenated merge, abandons it as a crash after its
// intent marker and before the rename would, and requires the next open to finish the merge from the
// staged file alone with every read unchanged: the staged file must be a whole segment by itself.
func TestColumnarMergeCrashBeforeCommit(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	tc := colMergeCases()[1] // interned and inline sources: the transcoded path
	dir := t.TempDir()
	opts := buildColMergeArchive(t, dir, tc)
	opts.Dir = dir
	a, oerr := OpenArchive(opts)
	if oerr != nil {
		t.Fatal(oerr)
	}
	keys := colMergeKeys(a.c)
	midSeq := a.c.shards[0].commitSeq / 2
	want := colMergeReads(t, a, keys, midSeq)
	run := sealedRun(t, a, 4)
	var srcNames []string
	for _, s := range run {
		srcNames = append(srcNames, filepath.Base(s.path))
	}
	shardDir := filepath.Dir(run[0].path)
	var staged string
	keep := filepath.Join(t.TempDir(), "staged")
	colMergeStagedHook = func(out *segment) bool {
		staged = filepath.Base(out.path)
		copyFile(t, out.path, keep)
		return false
	}
	a.c.maintMu.Lock()
	ok := a.c.mergeSegments(a.c.shards[0], run)
	a.c.maintMu.Unlock()
	colMergeStagedHook = nil
	if ok {
		t.Fatal("the merge committed though the staged hook abandoned it")
	}
	if staged == "" {
		t.Fatal("the merge was not concatenated")
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	// The crash: the staged output and the marker naming its sources are on disk, nothing else moved.
	copyFile(t, keep, filepath.Join(shardDir, staged))
	if err := writeFileSync(filepath.Join(shardDir, staged+mergeMarkerSuffix), []byte(strings.Join(srcNames, "\n"))); err != nil {
		t.Fatal(err)
	}
	r, err := OpenArchive(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for _, n := range srcNames[1:] {
		if _, err := os.Stat(filepath.Join(shardDir, n)); err == nil {
			t.Errorf("source %s survived the recovered merge", n)
		}
	}
	if got := r.c.Stats().Segments; got == 0 {
		t.Fatal("no segments after recovery")
	}
	requireColumnar(t, "recovered", r.c)
	diffColMergeReads(t, "recovered", want, colMergeReads(t, r, keys, midSeq))
}
