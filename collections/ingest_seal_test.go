package collections

import (
	"bytes"
	"testing"
)

// An old-ClassAd ad streams straight to the wire form unless it names an attribute the collection
// seals; only such an ad takes the parser and the sealing encoder.
func TestOldIngestDefersOnlyAdsWithASealedAttribute(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	_, key := deriveDataKey(t)
	c, err := Open(Options{Shards: 1, Dir: t.TempDir(), DataKey: key, EncryptedAttrs: []string{"SecretX"}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()

	const marker = "OldIngestUnsealedMarker"
	for _, tc := range []struct {
		name      string
		text      string
		wantDefer bool
	}{
		{"nothing sealed", "Owner = \"alice\"\nCpus = 4\nRequirements = Cpus > 2\n", false},
		{"private attribute", "Owner = \"alice\"\nClaimId = \"" + marker + "\"\n", true},
		{"explicit attribute", "Owner = \"alice\"\nSecretX = \"" + marker + "\"\n", true},
		{"explicit attribute, other case", "Owner = \"alice\"\nsecretx = \"" + marker + "\"\n", true},
		{"expression value", "Owner = \"alice\"\nSecretX = strcat(\"" + marker + "\", \"x\")\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enc := c.newStreamEncoder()
			seen := map[uint32]struct{}{}
			var unesc []byte
			before := oldSealDeferrals.Load()
			w, err := c.encodeOld(tc.text, enc, seen, &unesc)
			if err != nil {
				t.Fatal(err)
			}
			if deferred := oldSealDeferrals.Load() != before; deferred != tc.wantDefer {
				t.Errorf("deferred to the sealing encoder = %v, want %v", deferred, tc.wantDefer)
			}
			if bytes.Contains(w, []byte(marker)) {
				t.Error("the encoded ad holds the value unsealed")
			}
		})
	}

	tx := c.Begin()
	if !tx.PutOld([]byte("k1"), "Owner = \"a\"\nClaimId = \""+marker+"\"\n") {
		t.Fatal("PutOld refused a well-formed ad")
	}
	if !tx.PutOld([]byte("k2"), "Owner = \"b\"\nCpus = 2\n") {
		t.Fatal("PutOld refused a well-formed ad")
	}
	tx.Commit()
	ad, ok := c.Get([]byte("k1"))
	if !ok {
		t.Fatal("k1 missing")
	}
	if s, _ := ad.EvaluateAttr("ClaimId").StringValue(); s != marker {
		t.Errorf("k1 ClaimId = %q", s)
	}
	if segs := unsealedSegments(c); len(segs) > 0 {
		t.Errorf("values left unsealed in %v", segs)
	}
}
