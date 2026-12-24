package wire

import (
	"bytes"
	"errors"
	"testing"

	"github.com/PelicanPlatform/classad/collections/crypt"
)

// AppendAdInlineSealedErr seals the unsealed entries the predicate names and copies the rest, and what
// it produces decodes, with the key, to the same ad.
func TestAppendAdInlineSealedErr(t *testing.T) {
	dek, err := crypt.NewDEK()
	if err != nil {
		t.Fatal(err)
	}
	sealer := dekSealer{dek}
	encrypt := func(name string) bool { return name == "ClaimId" }

	clearAd := EncodeInlineWithHotEnc(nil, mkAd(), nil, nil, nil)
	if !bytes.Contains(clearAd, []byte("secret-capability-1234")) {
		t.Fatal("fixture: the value should be stored unsealed")
	}
	prefix := []byte("keep")
	out, sealed, err := AppendAdInlineSealedErr(append([]byte(nil), prefix...), Ad(clearAd), encrypt, sealer)
	if err != nil {
		t.Fatal(err)
	}
	if sealed != 1 {
		t.Errorf("sealed %d entries, want 1", sealed)
	}
	if !bytes.HasPrefix(out, prefix) {
		t.Fatal("dst's existing bytes were not kept")
	}
	got := out[len(prefix):]
	if bytes.Contains(got, []byte("secret-capability-1234")) {
		t.Fatal("the value is still unsealed in the copy")
	}
	ad, err := DecodeInlineEnc(got, sealer)
	if err != nil {
		t.Fatal(err)
	}
	vals := map[string]string{}
	for _, a := range ad.Attributes {
		vals[a.Name] = a.Value.String()
	}
	if vals["Owner"] != `"alice"` || vals["Cpus"] != "8" || vals["ClaimId"] != `"secret-capability-1234"` {
		t.Fatalf("copy decodes to %v", vals)
	}

	// Already sealed: copied unchanged.
	again, n, err := AppendAdInlineSealedErr(nil, Ad(got), encrypt, sealer)
	if err != nil || n != 0 || !bytes.Equal(again, got) {
		t.Fatalf("resealing a sealed copy: n=%d err=%v equal=%v", n, err, bytes.Equal(again, got))
	}

	// The delta flag survives.
	delta := EncodeInlineDelta(nil, mkAd(), nil, nil, nil)
	dout, _, err := AppendAdInlineSealedErr(nil, Ad(delta), encrypt, sealer)
	if err != nil {
		t.Fatal(err)
	}
	if dout[2]&flagDelta == 0 {
		t.Error("the delta flag was dropped")
	}

	// A value that will not seal: nothing is produced.
	keep := []byte("x")
	res, _, err := AppendAdInlineSealedErr(keep, Ad(clearAd), encrypt, refusingSealer{})
	if !errors.Is(err, ErrSealFailed) {
		t.Fatalf("err = %v, want ErrSealFailed", err)
	}
	if !bytes.Equal(res, keep) {
		t.Fatal("a failed seal appended to dst")
	}

	// An interned ad is refused.
	if _, _, err := AppendAdInlineSealedErr(nil, Ad(Encode(nil, mkAd(), NewInternTable())), encrypt, sealer); !errors.Is(err, ErrMalformed) {
		t.Fatalf("interned src: err = %v, want ErrMalformed", err)
	}
}
