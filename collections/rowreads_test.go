package collections

import (
	"slices"
	"testing"

	"github.com/PelicanPlatform/classad/collections/vm"
)

// TestRowReadAttrsFoldsCase: an attribute read under several spellings, scoped MY or not, is listed
// once, under the first spelling it is read by.
func TestRowReadAttrsFoldsCase(t *testing.T) {
	for _, tc := range []struct {
		expr string
		want []string
	}{
		{"Cpus > 0 && MY.cpus > 1", []string{"Cpus"}},
		{"Cpus + cpus + CPUS", []string{"Cpus"}},
		{"MY.Memory > 0 && MY.memory < 9 && Disk > 0", []string{"Disk", "Memory"}},
		{"Owner == TARGET.owner", []string{"Owner"}},
		{"A + MY.B + b", []string{"A", "b"}},
	} {
		q, err := vm.Parse(tc.expr)
		if err != nil {
			t.Fatal(err)
		}
		if got := RowReadAttrs(q); !slices.Equal(got, tc.want) {
			t.Errorf("RowReadAttrs(%s) = %v, want %v", tc.expr, got, tc.want)
		}
	}
}
