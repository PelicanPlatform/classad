package collections

import (
	"errors"
	"fmt"
	"sync"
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

// TestAtomicCommitAfterCloseAppliesNothing: an all-or-nothing batch reaching a closed collection
// is reported unapplied as a whole, never as committed.
func TestAtomicCommitAfterCloseAppliesNothing(t *testing.T) {
	ad, _ := classad.Parse(`[ A = 1 ]`)
	c, err := Open(Options{Dir: t.TempDir(), Shards: 4})
	if err != nil {
		t.Fatal(err)
	}
	tx := c.Begin()
	tx.SetAtomic(true)
	for i := 0; i < 8; i++ {
		tx.Put([]byte(fmt.Sprint("a", i)), ad)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	res := tx.Commit()
	if res.Committed != 0 || len(res.Unapplied) != 8 || len(res.Conflicts) != 0 {
		t.Fatalf("atomic commit after Close: %d committed, %d unapplied, %d conflicts; want 0, 8, 0",
			res.Committed, len(res.Unapplied), len(res.Conflicts))
	}
	for _, e := range res.UnappliedErrs {
		if !errors.Is(e, ErrClosed) {
			t.Errorf("unapplied error %v, want ErrClosed", e)
		}
	}
}

// TestClosedShardWritePublishesNothing: a write that reaches a shard Close emptied advances no
// commit sequence, so no watch event is published for it.
func TestClosedShardWritePublishesNothing(t *testing.T) {
	ad, _ := classad.Parse(`[ A = 1 ]`)
	c := New(Options{Shards: 1})
	if err := c.Put([]byte("k"), ad); err != nil {
		t.Fatal(err)
	}
	sh := c.shards[0]
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	before := sh.commitSeq
	p := pendingPut{hash: c.h.Hash([]byte("x")), key: []byte("x"), ad: []byte{0}, codec: c.currentCodec()}
	sh.applyOne(p)
	sh.applyWrites([]pendingPut{p})
	sh.applyBatch([]*commitReq{{writes: []pendingPut{p}}})
	if sh.commitSeq != before {
		t.Errorf("a write to a closed shard advanced its commit sequence %d -> %d (and was published)", before, sh.commitSeq)
	}
}

// TestWriteRacingCloseLosesNothingReported: Puts and commits, plain and atomic across shards,
// racing Close never panic, fail only with ErrClosed, and every write reported as done is there
// after reopen.
func TestWriteRacingCloseLosesNothingReported(t *testing.T) {
	ad, _ := classad.Parse(`[ A = 1 ]`)
	for round := 0; round < 10; round++ {
		dir := t.TempDir()
		c, err := Open(Options{Dir: dir, Shards: 4})
		if err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		done := map[string]bool{}
		var wg sync.WaitGroup
		start := make(chan struct{})
		for g := 0; g < 6; g++ {
			wg.Add(1)
			go func(g int) {
				defer wg.Done()
				<-start
				for i := 0; i < 200; i++ {
					k := fmt.Sprintf("g%d-%d", g, i)
					if g%3 == 0 {
						if perr := c.Put([]byte(k), ad); perr == nil {
							mu.Lock()
							done[k] = true
							mu.Unlock()
						} else if !errors.Is(perr, ErrClosed) {
							t.Errorf("put: %v", perr)
						}
						continue
					}
					tx := c.Begin()
					tx.SetAtomic(g%3 == 2)
					tx.Put([]byte(k), ad)
					tx.Put([]byte(k+"b"), ad)
					res := tx.Commit()
					un := map[string]bool{}
					for i, u := range res.Unapplied {
						un[string(u)] = true
						if !errors.Is(res.UnappliedErrs[i], ErrClosed) {
							t.Errorf("unapplied: %v", res.UnappliedErrs[i])
						}
					}
					if g%3 == 2 && len(un) == 1 {
						t.Errorf("an atomic batch was half applied: %v unapplied", un)
					}
					mu.Lock()
					for _, kk := range []string{k, k + "b"} {
						if !un[kk] {
							done[kk] = true
						}
					}
					mu.Unlock()
				}
			}(g)
		}
		close(start)
		_ = c.Close()
		wg.Wait()
		c2, err := Open(Options{Dir: dir, Shards: 4})
		if err != nil {
			t.Fatal(err)
		}
		missing := 0
		for k := range done {
			if _, ok := c2.Get([]byte(k)); !ok {
				missing++
			}
		}
		_ = c2.Close()
		if missing > 0 {
			t.Fatalf("round %d: %d of %d writes reported done are missing after reopen", round, missing, len(done))
		}
	}
}
