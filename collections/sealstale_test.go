package collections

import (
	"os"
	"path/filepath"
	"testing"
)

// A write encoded before the policy is widened is stored under the widened policy, so the store must
// seal it as it lands: a seal migration may already have certified the store clean under that policy,
// and nothing would look at the record again.

func TestWriteEncodedBeforeAWidenIsSealedWhenStored(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	_, key := deriveDataKey(t)
	dir := t.TempDir()
	c, err := Open(Options{Shards: 1, Dir: dir, DataKey: key})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if err := c.Put([]byte("other"), mustAd(t, `[Owner="o"]`)); err != nil {
		t.Fatal(err)
	}
	const marker = "StaleEncodeUnsealedMarker"
	tx := c.Begin()
	if !tx.PutOld([]byte("k"), "Owner = \"a\"\nSecretX = \""+marker+"\"\n") {
		t.Fatal("PutOld refused a well-formed ad")
	}
	if err := c.SetEncryptedAttrs([]string{"SecretX"}); err != nil {
		t.Fatal(err)
	}
	r := c.MigrateSealedAttrsWith(MigrateSealedOptions{Workers: 1})
	if !r.Complete {
		t.Fatalf("the pass before the commit: %+v", r)
	}
	resealed0 := resealedAtApply.Load()
	if res := tx.Commit(); len(res.Conflicts) > 0 || len(res.Unapplied) > 0 {
		t.Fatalf("commit: %+v", res)
	}
	if resealedAtApply.Load() == resealed0 {
		t.Error("the write was stored without being sealed under the widened policy")
	}
	r = c.MigrateSealedAttrsWith(MigrateSealedOptions{Workers: 1})
	if segs := unsealedSegments(c); len(segs) > 0 {
		t.Errorf("Complete=%v with values left unsealed in %v", r.Complete, segs)
	}
	ad, ok := c.Get([]byte("k"))
	if !ok {
		t.Fatal("k missing")
	}
	if s, _ := ad.EvaluateAttr("SecretX").StringValue(); s != marker {
		t.Fatalf("SecretX = %q", s)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if hits := diskBytesContaining(t, dir, marker); len(hits) > 0 {
		t.Errorf("unsealed bytes on disk: %v", hits)
	}
}

// A store whose certification is withdrawn loses its marker, seals on copy again, and is not certified
// by a pass that began before the withdrawal.
func TestUncertifySealWithdrawsTheMarker(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	_, key := deriveDataKey(t)
	dir := t.TempDir()
	c, err := Open(Options{Shards: 1, Dir: dir, DataKey: key})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if err := c.Put([]byte("k"), mustAd(t, `[Owner="o"]`)); err != nil {
		t.Fatal(err)
	}
	if r := c.MigrateSealedAttrsWith(MigrateSealedOptions{Workers: 1}); !r.Complete {
		t.Fatalf("pass: %+v", r)
	}
	gen, stamp := c.sealGen.Load(), c.sealMigrationStamp()
	c.uncertifySeal()
	if _, err := os.Stat(filepath.Join(dir, sealMigrationMarker)); err == nil {
		t.Error("the marker survived")
	}
	if !c.sealCopyPending() {
		t.Error("the copy paths still treat the store as certified")
	}
	if c.certifySealMigration(stamp, gen) {
		t.Error("a pass that began before the withdrawal certified the store")
	}
	if r := c.MigrateSealedAttrsWith(MigrateSealedOptions{Workers: 1}); !r.Complete || c.sealCopyPending() {
		t.Errorf("the next pass: %+v, pending=%v", r, c.sealCopyPending())
	}
}
