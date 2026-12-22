package db

import (
	"strings"
	"testing"
)

// ClassAd attribute names are case-insensitive, so a transaction's set and delete of one
// attribute must compose the same way however each call spells the name. The patch path kept
// its removal set keyed by the name as given, so `DeleteAttribute(k,"a"); SetAttribute(k,"A",..)`
// left "a" in the set, the removal was applied after the patch at commit, and the set was lost.
//
// Each case is a list of transactions over a key whose ad is [ A = 0; B = 1; Secret = "s" ], run
// in every store shape that composes a patch differently, and checked inside the last
// transaction (read-your-writes), after commit, and after a reopen.

type caseOp struct {
	del  bool
	name string
	expr string
}

func caseDel(name string) caseOp       { return caseOp{del: true, name: name} }
func caseSet(name, expr string) caseOp { return caseOp{name: name, expr: expr} }

type caseStore struct {
	name   string
	cfg    func(dir string) Config
	redact bool
}

func TestTxnAttributeNameCaseComposes(t *testing.T) {
	cases := []struct {
		name string
		txns [][]caseOp
		want string // "" means A must be absent
	}{
		{"D,S", [][]caseOp{{caseDel("a"), caseSet("A", "2")}}, "2"},
		{"D,S upper then lower", [][]caseOp{{caseDel("A"), caseSet("a", "2")}}, "2"},
		{"S,D", [][]caseOp{{caseSet("a", "2"), caseDel("A")}}, ""},
		{"S,D,S", [][]caseOp{{caseSet("a", "2"), caseDel("A"), caseSet("a", "3")}}, "3"},
		{"S,S", [][]caseOp{{caseSet("a", "2"), caseSet("A", "3")}}, "3"},
		{"D,S,S", [][]caseOp{{caseDel("a"), caseSet("A", "2"), caseSet("a", "3")}}, "3"},
		{"D,S,D", [][]caseOp{{caseDel("a"), caseSet("A", "2"), caseDel("a")}}, ""},
		{"D,S,D,S", [][]caseOp{{caseDel("A"), caseSet("a", "2"), caseDel("A"), caseSet("a", "4")}}, "4"},
		{"S then D in a later txn", [][]caseOp{{caseSet("a", "2")}, {caseDel("A")}}, ""},
		{"D,S then S in a later txn", [][]caseOp{{caseDel("a"), caseSet("A", "2")}, {caseSet("a", "5")}}, "5"},
	}
	stores := []caseStore{
		{"whole-records", func(dir string) Config { return Config{Dir: dir} }, false},
		{"deltas", func(dir string) Config { return Config{Dir: dir, DeltaMax: 8} }, false},
		// An unprivileged transaction on an encrypted store composes a removal from the stored
		// bytes (composeKeyless) rather than from a decoded ad.
		{"redacted", func(dir string) Config {
			return Config{Dir: dir, PoolKeys: []KEK{{ID: "POOL", Material: []byte("case-test-pool-key-material-0123456789")}},
				EncryptedAttrs: []string{"Secret"}}
		}, true},
	}
	// "stored": the ad was committed earlier, so the writes take the patch path. "same txn": the
	// first transaction writes the ad whole itself, so its writes compose with it directly.
	for _, st := range stores {
		for _, base := range []string{"stored", "same txn"} {
			for _, c := range cases {
				t.Run(st.name+"/"+base+"/"+c.name, func(t *testing.T) {
					runCaseCompose(t, st, base == "same txn", c.txns, c.want)
				})
			}
		}
	}
}

func runCaseCompose(t *testing.T, st caseStore, sameTxn bool, txns [][]caseOp, want string) {
	dir := t.TempDir()
	d, err := OpenConfig(st.cfg(dir))
	if err != nil {
		t.Fatal(err)
	}
	base := mustParse(t, `[ A = 0; B = 1; Secret = "s" ]`)
	if !sameTxn {
		tx := d.Begin()
		tx.NewClassAd("k", base)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	for i, ops := range txns {
		var tx *Txn
		switch {
		case sameTxn && i == 0:
			// Privileged: the whole ad carries a sealed value.
			tx = d.Begin()
			tx.NewClassAd("k", base)
		case st.redact:
			tx = d.BeginRedacted()
		default:
			tx = d.Begin()
		}
		for _, op := range ops {
			if op.del {
				tx.DeleteAttribute("k", op.name)
			} else if err := tx.SetAttribute("k", op.name, op.expr); err != nil {
				t.Fatal(err)
			}
		}
		if i == len(txns)-1 {
			v, ok := tx.LookupAttr("k", "A")
			checkCaseAttr(t, "read-your-writes", v, ok, want)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	checkCaseAd(t, "after commit", d, want)
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	d, err = OpenConfig(st.cfg(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	checkCaseAd(t, "after reopen", d, want)
}

func checkCaseAttr(t *testing.T, when, got string, present bool, want string) {
	t.Helper()
	switch {
	case want == "" && present:
		t.Errorf("%s: A = %s, want it deleted", when, got)
	case want != "" && !present:
		t.Errorf("%s: A is absent, want %s", when, want)
	case want != "" && got != want:
		t.Errorf("%s: A = %s, want %s", when, got, want)
	}
}

func checkCaseAd(t *testing.T, when string, d *DB, want string) {
	t.Helper()
	ad, ok := d.LookupClassAd("k")
	if !ok {
		t.Fatalf("%s: key missing", when)
	}
	got, present := "", false
	if e, ok := ad.Lookup("A"); ok {
		got, present = e.String(), true
	}
	checkCaseAttr(t, when, got, present, want)
	// One attribute however it was spelled, never "a" and "A" side by side.
	n := 0
	for _, name := range ad.GetAttributes() {
		if strings.EqualFold(name, "A") {
			n++
		}
	}
	if n > 1 {
		t.Errorf("%s: %d attributes named A in different case: %v", when, n, ad.GetAttributes())
	}
	if v, _ := ad.EvaluateAttrInt("B"); v != 1 {
		t.Errorf("%s: B = %d, want 1 (untouched attribute lost)", when, v)
	}
	if v, _ := ad.EvaluateAttrString("Secret"); v != "s" {
		t.Errorf("%s: Secret = %q, want \"s\"", when, v)
	}
}
