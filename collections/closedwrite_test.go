package collections

import (
	"errors"
	"fmt"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
)

// TestWriteAfterCloseIsAnError: a Put, a transaction commit and a Delete on a closed collection
// return an error (or nothing) rather than panicking on the emptied shards, persistent or not.
func TestWriteAfterCloseIsAnError(t *testing.T) {
	ad, err := classad.Parse(`[ A = 1 ]`)
	if err != nil {
		t.Fatal(err)
	}
	for name, open := range map[string]func() *Collection{
		"memory": func() *Collection { return New(Options{Shards: 2}) },
		"persistent": func() *Collection {
			c, err := Open(Options{Dir: t.TempDir(), Shards: 2})
			if err != nil {
				t.Fatal(err)
			}
			return c
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := open()
			for i := 0; i < 10; i++ {
				if err := c.Put([]byte(fmt.Sprint("k", i)), ad); err != nil {
					t.Fatal(err)
				}
			}
			tx := c.Begin() // a transaction begun before the close commits after it
			tx.Put([]byte("k1"), ad)
			tx.Put([]byte("new"), ad)
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
			if err := c.Put([]byte("k2"), ad); !errors.Is(err, ErrClosed) {
				t.Errorf("Put after Close: %v, want ErrClosed", err)
			}
			res := tx.Commit()
			if res.Committed != 0 || len(res.Unapplied) != 2 {
				t.Fatalf("Commit after Close: %+v, want both writes unapplied", res)
			}
			for _, e := range res.UnappliedErrs {
				if !errors.Is(e, ErrClosed) {
					t.Errorf("unapplied error %v, want ErrClosed", e)
				}
			}
			if c.Delete([]byte("k3")) {
				t.Error("Delete after Close reported a removal")
			}
		})
	}
}
