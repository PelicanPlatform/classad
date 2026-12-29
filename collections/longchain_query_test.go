package collections

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
)

// TestLongChainQueryResults runs long `||` and `&&` chains, of every shape the planner treats
// differently, against an indexed store and checks the answer against evaluating each ad.
func TestLongChainQueryResults(t *testing.T) {
	t.Parallel()
	// Cpus is unique per ad, so a chain naming a few dozen of its values is selective enough
	// for the index to be used.
	c := New(Options{Shards: 4, CategoricalAttrs: []string{"Arch", "Owner"}, ValueAttrs: []string{"Cpus", "Memory"}})
	src := map[int]*classad.ClassAd{}
	for i := range 1000 {
		ad := mustAd(t, fmt.Sprintf(`[ ID = %d; Cpus = %d; Memory = %d; Owner = "u%d"; Arch = %q ]`,
			i, i, (i%50)*512, i%7, []string{"X86_64", "aarch64"}[i%2]))
		if err := c.Put(fmt.Appendf(nil, "k%d", i), ad); err != nil {
			t.Fatal(err)
		}
		src[i] = ad
	}
	c.Reindex()

	const n = 2000
	chain := func(op string, term func(i int) string) string {
		parts := make([]string, n)
		for i := range parts {
			parts[i] = term(i)
		}
		return strings.Join(parts, " "+op+" ")
	}
	for _, tc := range []struct {
		name, query string
	}{
		// One "in" probe on Cpus.
		{"or-of-==", chain("||", func(i int) string { return fmt.Sprintf("Cpus == %d", 13*i) })},
		// One group per disjunct.
		{"or-of-=?=", chain("||", func(i int) string { return fmt.Sprintf("Cpus =?= %d", 13*i+1) })},
		{"or-mixed-attrs", chain("||", func(i int) string {
			if i%2 == 0 {
				return fmt.Sprintf("Cpus == %d", 13*i+2)
			}
			return fmt.Sprintf("Memory == %d", (i+49)*512)
		})},
		// Runs of equalities on one attribute, broken by a disjunct on another.
		{"or-runs", chain("||", func(i int) string {
			if i%5 == 4 {
				return fmt.Sprintf("Owner =?= %q", fmt.Sprintf("nobody%d", i))
			}
			return fmt.Sprintf("Cpus == %d", 13*i+3)
		})},
		{"or-of-and", chain("||", func(i int) string { return fmt.Sprintf(`(Cpus == %d && Arch == "X86_64")`, 13*i+4) })},
		{"and-of-!=", chain("&&", func(i int) string { return fmt.Sprintf("Cpus != %d", i+5) })},
		{"and-over-or", `Owner == "u1" && (` + chain("||", func(i int) string { return fmt.Sprintf("Cpus =?= %d", 13*i+6) }) + `)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := mustQuery(t, tc.query)
			ex := c.ExplainQuery(q)
			t.Logf("plan %s: %s", ex.Plan, ex.Reason)
			got, want := queryIDs(t, c, q), bruteIDs(src, q)
			if len(want) == 0 || len(want) == len(src) {
				t.Fatalf("fixture: %d of %d ads match, so the query tests nothing", len(want), len(src))
			}
			if !slices.Equal(got, want) {
				t.Errorf("store returned %d ads, evaluation matches %d\n got %v\nwant %v", len(got), len(want), got, want)
			}
		})
	}
}
