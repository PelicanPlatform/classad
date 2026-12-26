package collections

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A seal migration may report Complete, and write its marker, only when no value the policy seals is
// left unsealed anywhere in the store -- including the segments that came into being while the pass
// ran, which its job list never named.

// unsealedSegments names every segment of c holding a value the policy seals stored unsealed.
func unsealedSegments(c *Collection) []string {
	var out []string
	for si, sh := range c.shards {
		sh.mu.RLock()
		for _, sg := range sh.segs {
			if sg != nil && sg.used > 0 && c.segmentHasUnsealedValue(sg, sg.used) {
				out = append(out, fmt.Sprintf("shard %d segment %d (active=%v)", si, sg.id, sg == sh.act))
			}
		}
		sh.mu.RUnlock()
	}
	return out
}

// unsealedChainAd is a job ad whose ClaimId carries marker, padded so a few hundred patches roll a
// 64 KiB segment.
func unsealedChainAd(t *testing.T, i int, marker string) string {
	t.Helper()
	return fmt.Sprintf(`[ClusterId=%d; ProcId=0; Owner="u%d"; JobStatus=1; ClaimId="%s-%d"; Pad=%q]`,
		i, i%5, marker, i, strings.Repeat("p", 200))
}

// writeUnsealedStore writes n ads with no data key, so their ClaimId values are stored unsealed, and
// returns the options to reopen it with one.
func writeUnsealedStore(t *testing.T, dir, marker string, n, deltaMax int) Options {
	t.Helper()
	base := Options{Shards: 1, Dir: dir, SegmentSize: 1 << 16, DeltaMax: deltaMax}
	c, err := Open(base)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		if err := c.Put([]byte(fmt.Sprintf("k.%d", i)), mustAd(t, unsealedChainAd(t, i, marker))); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if len(diskBytesContaining(t, dir, marker)) == 0 {
		t.Fatal("the fixture stored no unsealed ClaimId, so the migration has nothing to do")
	}
	_, key := deriveDataKey(t)
	base.DataKey = key
	return base
}

// patchOnly patches attrs on key, failing the test on a conflict.
func patchOnly(t *testing.T, c *Collection, key string, status int, pad string) {
	t.Helper()
	tx := c.Begin()
	p := mustAd(t, fmt.Sprintf(`[JobStatus=%d; Pad=%q]`, status, pad))
	tx.PatchAttrs([]byte(key), p, nil)
	if r := tx.Commit(); len(r.Conflicts) > 0 {
		t.Fatalf("conflict on %s: %v", key, r.Conflicts)
	}
}

// checkCompleteMeansSealed fails the test when r reports Complete but a segment, or any file in dir,
// still holds an unsealed value; and when the marker's presence disagrees with r.
func checkCompleteMeansSealed(t *testing.T, c *Collection, dir, marker string, r MigrateSealedResult, when string) {
	t.Helper()
	_, statErr := os.Stat(filepath.Join(dir, sealMigrationMarker))
	if r.Complete != (statErr == nil) {
		t.Errorf("%s: Complete=%v but marker present=%v", when, r.Complete, statErr == nil)
	}
	if !r.Complete {
		return
	}
	if segs := unsealedSegments(c); len(segs) > 0 {
		t.Errorf("%s: the pass reported Complete with values left unsealed in %v", when, segs)
	}
	if hits := diskBytesContaining(t, dir, marker); len(hits) > 0 {
		t.Errorf("%s: the pass reported Complete with unsealed bytes on disk in %v", when, hits)
	}
}

// migrateUntilComplete runs passes until one reports Complete, at most limit of them.
func migrateUntilComplete(t *testing.T, c *Collection, dir, marker string, limit int) {
	t.Helper()
	for i := 0; i < limit; i++ {
		r := c.MigrateSealedAttrsWith(MigrateSealedOptions{Workers: 1})
		checkCompleteMeansSealed(t, c, dir, marker, r, fmt.Sprintf("follow-up pass %d", i+1))
		if r.Complete {
			return
		}
	}
	t.Fatalf("no pass completed in %d follow-up passes; unsealed segments: %v", limit, unsealedSegments(c))
}

// Writes that land while the pass rewrites can roll the active segment the pass has just retired, and
// the seal-time collapse that follows writes each collapsed record into the new active segment, which
// was not in the pass's job list. A collapse of a chain whose base was written before sealing would
// copy that base's unsealed ClaimId into it. Either the collapse seals the copy (sealCopyPending) or the
// pass's check of the segments outside its job list finds it and the pass reports incomplete; whichever
// does, no pass reports Complete with a value left unsealed, and the store ends with none.
func TestMigrateSealedAttrsLeavesNothingUnsealedWhenWritesRollASegment(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	dir := t.TempDir()
	const marker = "UnsealedClaimRollMarker"
	const n = 150
	opts := writeUnsealedStore(t, dir, marker, n, 8)
	c, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()

	fired, collapsed := false, int64(0)
	sealMigrateHook = func(stage string) {
		if stage != "resealed" || fired {
			return
		}
		fired = true
		// Ordinary traffic touching only attributes that are not sealed, until a segment rolls and
		// the seal-time collapse runs.
		p0 := collapsePasses.Load()
		for r := 0; r < 40 && collapsePasses.Load() == p0; r++ {
			for i := 0; i < n; i++ {
				patchOnly(t, c, fmt.Sprintf("k.%d", i), 10+r, strings.Repeat("q", 100+r))
			}
		}
		collapsed = collapsePasses.Load() - p0
	}
	defer func() { sealMigrateHook = nil }()
	r := c.MigrateSealedAttrsWith(MigrateSealedOptions{Workers: 1})
	sealMigrateHook = nil
	if !fired || collapsed == 0 {
		t.Fatalf("hook fired=%v, collapse passes during the pass=%d: the writes never rolled a segment, so this proves nothing", fired, collapsed)
	}
	t.Logf("pass: %+v", r)
	checkCompleteMeansSealed(t, c, dir, marker, r, "first pass")
	migrateUntilComplete(t, c, dir, marker, 3)

	// Every key still reads back with its own ClaimId.
	for i := 0; i < n; i++ {
		ad, ok := c.Get([]byte(fmt.Sprintf("k.%d", i)))
		if !ok {
			t.Fatalf("k.%d missing after the migration", i)
		}
		if s, _ := ad.EvaluateAttr("ClaimId").StringValue(); s != fmt.Sprintf("%s-%d", marker, i) {
			t.Fatalf("k.%d ClaimId = %q after the migration", i, s)
		}
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if hits := diskBytesContaining(t, dir, marker); len(hits) > 0 {
		t.Errorf("unsealed bytes on disk after close: %v", hits)
	}
}

// A policy narrowed and widened back while the pass runs leaves the pass's stamp equal to the policy
// again, but a record written while it was narrower holds the attribute unsealed in a segment the
// pass never examined. The pass must not report Complete over it.
func TestMigrateSealedAttrsIncompleteAfterANarrowWindowDuringThePass(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	dir := t.TempDir()
	const marker = "UnsealedSecretNarrowMarker"
	opts := writeUnsealedStore(t, dir, "UnsealedClaimNarrowFixture", 50, 8)
	opts.EncryptedAttrs = []string{"SecretX"}
	c, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()

	fired := false
	sealMigrateHook = func(stage string) {
		if stage != "resealed" || fired {
			return
		}
		fired = true
		if err := c.SetEncryptedAttrs(nil); err != nil {
			t.Error(err)
		}
		if err := c.Put([]byte("narrow"), mustAd(t, fmt.Sprintf(`[Owner="n"; SecretX=%q]`, marker))); err != nil {
			t.Error(err)
		}
		if err := c.SetEncryptedAttrs([]string{"SecretX"}); err != nil {
			t.Error(err)
		}
	}
	defer func() { sealMigrateHook = nil }()
	found0 := migrateUnsealedAfterPass.Load()
	r := c.MigrateSealedAttrsWith(MigrateSealedOptions{Workers: 1})
	sealMigrateHook = nil
	if !fired {
		t.Fatal("the hook never fired")
	}
	if len(unsealedSegments(c)) == 0 {
		t.Fatal("the narrow window wrote nothing unsealed, so this proves nothing")
	}
	checkCompleteMeansSealed(t, c, dir, marker, r, "first pass")
	if r.Complete {
		t.Fatal("the pass reported Complete over a record written unsealed while it ran")
	}
	if migrateUnsealedAfterPass.Load() == found0 {
		t.Error("the pass did not find the unsealed record in the segment written while it ran")
	}
	migrateUntilComplete(t, c, dir, marker, 3)
	ad, ok := c.Get([]byte("narrow"))
	if !ok {
		t.Fatal("narrow missing after the migration")
	}
	if s, _ := ad.EvaluateAttr("SecretX").StringValue(); s != marker {
		t.Fatalf("SecretX = %q after the migration", s)
	}
}

// A pass that started before a narrow-and-widen of the policy does not certify the store, though its
// stamp names the policy again.
func TestCertifySealMigrationRefusesAfterAWiden(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	_, key := deriveDataKey(t)
	c, err := Open(Options{Shards: 1, Dir: t.TempDir(), DataKey: key, EncryptedAttrs: []string{"SecretX"}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	gen, stamp := c.sealGen.Load(), c.sealMigrationStamp()
	if err := c.SetEncryptedAttrs(nil); err != nil {
		t.Fatal(err)
	}
	if err := c.SetEncryptedAttrs([]string{"SecretX"}); err != nil {
		t.Fatal(err)
	}
	if c.sealMigrationStamp() != stamp {
		t.Fatal("the stamp should name the restored policy")
	}
	if c.certifySealMigration(stamp, gen) {
		t.Error("certified a pass that began before the policy was widened")
	}
	if c.sealMigrationDone() {
		t.Error("the marker was written for a pass that began before the policy was widened")
	}
	if !c.certifySealMigration(stamp, c.sealGen.Load()) {
		t.Error("did not certify a pass under the current generation")
	}
}

// A write encoded before the policy is widened, committed while the pass runs, lands unsealed in the
// active segment that replaced the one the pass retired. No copy path is involved and the policy did not
// change during the pass, so the check of the segments outside the job list is what finds it. The
// apply-time check (freshSealBody) would seal the write as it lands, so it is turned off here to reach
// the pass's own check.
func TestMigrateSealedAttrsRecheckFindsAWriteCommittedDuringThePass(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	applyResealDisabled.Store(true)
	defer applyResealDisabled.Store(false)
	dir := t.TempDir()
	opts := writeUnsealedStore(t, dir, "UnsealedClaimRecheckFixture", 50, 8)
	c, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	const marker = "UnsealedSecretRecheckMarker"
	tx := c.Begin()
	if !tx.PutOld([]byte("late"), "Owner = \"a\"\nSecretX = \""+marker+"\"\n") {
		t.Fatal("PutOld refused a well-formed ad")
	}
	if err := c.SetEncryptedAttrs([]string{"SecretX"}); err != nil {
		t.Fatal(err)
	}
	fired := false
	sealMigrateHook = func(stage string) {
		if stage != "resealed" || fired {
			return
		}
		fired = true
		if res := tx.Commit(); len(res.Conflicts) > 0 || len(res.Unapplied) > 0 {
			t.Errorf("commit: %+v", res)
		}
	}
	defer func() { sealMigrateHook = nil }()
	found0 := migrateUnsealedAfterPass.Load()
	r := c.MigrateSealedAttrsWith(MigrateSealedOptions{Workers: 1})
	sealMigrateHook = nil
	if !fired {
		t.Fatal("the hook never fired")
	}
	checkCompleteMeansSealed(t, c, dir, marker, r, "first pass")
	if r.Complete {
		t.Fatal("the pass reported Complete over a value committed unsealed while it ran")
	}
	if migrateUnsealedAfterPass.Load() == found0 {
		t.Error("the check of the segments outside the job list did not find the value")
	}
	migrateUntilComplete(t, c, dir, marker, 3)
	ad, ok := c.Get([]byte("late"))
	if !ok {
		t.Fatal("late missing after the migration")
	}
	if s, _ := ad.EvaluateAttr("SecretX").StringValue(); s != marker {
		t.Fatalf("SecretX = %q after the migration", s)
	}
}
