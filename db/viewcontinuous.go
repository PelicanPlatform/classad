package db

import (
	"context"
	"encoding/json"
	"iter"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections"
)

// viewArchiveSegmentSize overrides the sealed-segment size of a continuous aggregate's
// archive; 0 uses the archive default (8 MiB). Tests set it small to exercise segment
// rotation with little data.
var viewArchiveSegmentSize int

// Continuous aggregates: a materialized view whose GROUP BY includes a time_bucket. Recent
// buckets live in the in-memory backing (updated in place, so late data lands correctly);
// once a bucket's window has closed (wall-clock past start+width+grace) it is SEALED --
// appended once to a per-view append-only archive and evicted from memory -- so history is
// unbounded and cheap to read while memory stays bounded to recent buckets. The watermark
// (highest sealed bucket start) makes sealing idempotent across late data and reload: a row
// whose bucket start is <= watermark is dropped rather than resurrecting a sealed bucket.

const viewArchiveSubdir = "archive"

// initContinuous prepares a continuous-aggregate view before its build goroutine starts: it
// loads the persisted watermark and opens the per-view archive, so the build's replay drops
// already-sealed buckets (start <= watermark) instead of re-appending them. stateDir is the
// view's catalog directory (<catalog>/views/<name>); "" for an in-memory catalog, in which
// case the view still buckets but never seals (bounded by the cardinality cap). No-op for a
// gauge view.
func (v *View) initContinuous(stateDir string) error {
	if v.bucketWidth == 0 || stateDir == "" {
		return nil
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return err
	}
	st, err := loadViewState(stateDir)
	if err != nil {
		return err
	}
	v.watermark = st.Watermark
	v.stateDir = stateDir

	timeAlias := v.spec.Groups[v.bucketIdx].Alias
	cfg := ArchiveConfig{ZoneAttrs: []string{timeAlias}, SegmentSize: viewArchiveSegmentSize}
	if v.spec.Retention > 0 {
		cfg.Retention = collections.Retention{MaxAgeAttr: timeAlias, MaxAge: float64(v.spec.Retention)}
	}
	// No key: the view's rows are aggregates built with no key for every reader (see View), so there
	// is nothing in them to seal and nothing to withhold.
	arch, err := openArchiveTable(filepath.Join(stateDir, viewArchiveSubdir), cfg, nil)
	if err != nil {
		return err
	}
	v.archive = arch
	return nil
}

// sealAged appends and evicts every live bucket whose window has closed (now past
// start+width+grace), advancing the watermark, forgetting the base-key contributions that
// fed the sealed buckets, applying archive retention, and persisting the watermark. The
// caller holds v.mu. No-op for a gauge view or an in-memory catalog (no archive).
func (v *View) sealAged(now int64) {
	if v.archive == nil {
		return
	}
	sealAtOrBelow := now - v.bucketWidth - v.grace // seal buckets whose start <= this
	// Collect the aged buckets and seal them in bucket-start order, so the archive stays
	// time-ordered: each segment then carries a contiguous time range, which keeps zone-map
	// pruning and age-based retention (drop a segment whose max time is old) precise.
	type agedBucket struct {
		key   string
		start int64
	}
	var toSeal []agedBucket
	for gk, g := range v.groups {
		start, err := strconv.ParseInt(g.labels[v.bucketIdx], 10, 64)
		if err != nil || start > sealAtOrBelow {
			continue // unparsable, or the bucket window is still open
		}
		toSeal = append(toSeal, agedBucket{gk, start})
	}
	sort.Slice(toSeal, func(i, j int) bool { return toSeal[i].start < toSeal[j].start })

	advanced := false
	for _, a := range toSeal {
		if err := v.archive.Append(v.renderGroupAd(v.groups[a.key])); err != nil {
			continue // keep the bucket live and retry on the next tick
		}
		delete(v.groups, a.key)
		_, _ = v.backing.Delete(a.key) //nolint:errcheck // in-memory backing, single writer under v.mu
		if a.start > v.watermark {
			v.watermark = a.start
			advanced = true
		}
	}
	if !advanced {
		return
	}
	// Base keys whose bucket is now sealed will never change it again; forget them so
	// contrib stays bounded to the live window.
	for k, c := range v.contrib {
		if c.bucketStart <= v.watermark {
			delete(v.contrib, k)
		}
	}
	if v.spec.Retention > 0 {
		_, _ = v.archive.Rotate(float64(now)) //nolint:errcheck // retention trim is best effort; the next tick tries again
	}
	if v.stateDir != "" {
		_ = saveViewState(v.stateDir, viewState{Watermark: v.watermark}) //nolint:errcheck // an unwritten watermark re-seals from the last saved one, which is safe
	}
}

// Seal appends and evicts every bucket whose window has closed as of now (unix seconds)
// into the archive, advancing the watermark. It is what the periodic tick invokes; exported
// so an operator (or a test) can force sealing at a chosen instant.
func (v *View) Seal(now int64) {
	v.mu.Lock()
	v.sealAged(now)
	v.mu.Unlock()
}

// tickLoop periodically seals aged buckets until ctx is cancelled. Only continuous
// aggregates with an archive start one.
func (v *View) tickLoop(ctx context.Context) {
	if v.tickEvery <= 0 {
		return
	}
	t := time.NewTicker(v.tickEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			v.mu.Lock()
			v.sealAged(v.nowFn())
			v.mu.Unlock()
		}
	}
}

// SealedQuery streams this continuous aggregate's sealed (archived) rows matching the
// constraint. It returns an empty sequence for a gauge view or an in-memory continuous
// aggregate (no archive). Reads union this with the live backing so a view read returns the
// full series, not just the unsealed buckets.
func (v *View) SealedQuery(constraint string) (iter.Seq[*classad.ClassAd], error) {
	v.mu.Lock()
	arch := v.archive // the archive is internally synchronized; don't hold v.mu during the scan
	v.mu.Unlock()
	if arch == nil {
		return func(yield func(*classad.ClassAd) bool) {}, nil
	}
	return arch.Query(constraint)
}

// SealedArchive returns the continuous aggregate's sealed history as an archive table, and
// whether it has one (a gauge view and an in-memory catalog do not).
//
// SealedQuery streams its rows, which is all a whole-ad read needs. A projected read, a
// top-K and an aggregate each need to run their OWN operation over the sealed half rather
// than re-derive it from rows, which is what this exposes: the sealed half is an ordinary
// archive table and answers the same reads as one.
//
// The caller must treat the two halves as one table. A view that seals holds its rows in
// two places -- the live backing and this -- and a read that consults only one of them is
// silently short, not merely stale.
func (v *View) SealedArchive() (*ArchiveTable, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.archive, v.archive != nil
}

// LateDrops reports how many base rows were dropped because their time bucket was already
// sealed (out-of-window late data).
func (v *View) LateDrops() int64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.lateDrops
}

// viewState is a continuous aggregate's mutable persisted state (the immutable ViewSpec is
// saved separately). Only the watermark is durable; sealed history lives in the archive and
// the live window is rebuilt from the base table on reload.
type viewState struct {
	Watermark int64 `json:"watermark"`
}

func saveViewState(stateDir string, st viewState) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	tmp := filepath.Join(stateDir, "state.json.tmp")
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(stateDir, "state.json"))
}

func loadViewState(stateDir string) (viewState, error) {
	b, err := os.ReadFile(filepath.Join(stateDir, "state.json"))
	if os.IsNotExist(err) {
		return viewState{Watermark: -1}, nil // nothing sealed yet
	}
	if err != nil {
		return viewState{}, err
	}
	var st viewState
	if err := json.Unmarshal(b, &st); err != nil {
		return viewState{}, err
	}
	return st, nil
}

// TopK answers a top-K over the WHOLE view: the live backing and, for a continuous
// aggregate that has sealed, its archive too.
//
// It is not a top-K of the backing with the archive's rows appended. The k best of a union
// are within the union of each half's k best, so each half runs its own top-K -- keeping the
// columnar cutoff scan that makes a top-K cheaper than a sort -- and the two results are
// merged through the same heap the single-table path uses. Reusing that heap is the point:
// a merge with its own comparator would order the union by one rule and a single half by
// another, and the difference would show only once a view started sealing.
func (v *View) TopK(constraint string, attrs []string, orderAttr string, desc bool, k int) ([][]classad.Value, error) {
	return v.topKUnion(constraint, attrs, orderAttr, desc, k, nil)
}

// TopKStats is TopK that also returns the scan breakdown, summed over both halves.
func (v *View) TopKStats(constraint string, attrs []string, orderAttr string, desc bool, k int) ([][]classad.Value, collections.ScanStats, error) {
	var stats collections.ScanStats
	rows, err := v.topKUnion(constraint, attrs, orderAttr, desc, k, &stats)
	return rows, stats, err
}

// TopKWithStats is TopKStats filling the caller's stats (may be nil), so a caller can hand in a
// phase sink (see ArchiveTable.TopKWithStats). Each half's passes are recorded as its steps.
func (v *View) TopKWithStats(constraint string, attrs []string, orderAttr string, desc bool, k int, stats *collections.ScanStats) ([][]classad.Value, error) {
	return v.topKUnion(constraint, attrs, orderAttr, desc, k, stats)
}

func (v *View) topKUnion(constraint string, attrs []string, orderAttr string, desc bool, k int, stats *collections.ScanStats) ([][]classad.Value, error) {
	arch, sealed := v.SealedArchive()
	// Project the order attribute explicitly, so neither half trims it and the merge below
	// can still see what to order by. withOrderAttr then reports added=false for each half,
	// and the trimming happens once, here.
	proj, orderIdx, added := withOrderAttr(attrs, orderAttr)

	var live [][]classad.Value
	var err error
	if stats != nil {
		s := collections.ScanStats{Phases: stats.Phases}
		live, err = v.backing.TopKWithStats(constraint, proj, orderAttr, desc, k, &s)
		stats.Add(s)
	} else {
		live, err = v.backing.TopK(constraint, proj, orderAttr, desc, k)
	}
	if err != nil {
		return nil, err
	}
	if !sealed {
		return trimOrderCol(live, added), nil
	}

	var old [][]classad.Value
	if stats != nil {
		s := collections.ScanStats{Phases: stats.Phases}
		old, err = arch.TopKWithStats(constraint, proj, orderAttr, desc, k, &s)
		stats.Add(s)
	} else {
		old, err = arch.TopK(constraint, proj, orderAttr, desc, k)
	}
	if err != nil {
		return nil, err
	}
	return topKResult(func(yield func([]classad.Value) bool) {
		for _, row := range live {
			if !yield(row) {
				return
			}
		}
		for _, row := range old {
			if !yield(row) {
				return
			}
		}
	}, orderIdx, desc, k, added), nil
}

// trimOrderCol drops the order column that withOrderAttr appended, when it appended one.
func trimOrderCol(rows [][]classad.Value, added bool) [][]classad.Value {
	if !added {
		return rows
	}
	for i, row := range rows {
		rows[i] = row[:len(row)-1]
	}
	return rows
}

// AggregateColsStats reduces an aggregate over the WHOLE view: the live backing and, for a
// continuous aggregate that has sealed, its archive too.
//
// Unlike the top-K above, this does NOT reduce each half and combine the results, because
// not every aggregate can be combined from finished ones. SUM, MIN, MAX and COUNT can; AVG
// cannot (an average of averages is not the average), and COUNT(DISTINCT) cannot at all,
// since a count has thrown away the values it would have to compare. Special-casing the
// mergeable ones would leave the other two either wrong or refused.
//
// So the union is reduced ONCE, in a single pass over both halves' projected rows, through
// the same reducer the scanning path uses. That gives up the columnar fast paths, and the
// reason it is still the right trade is that only a continuous aggregate seals: its
// materialized rows are one per bucket per series and bounded by the view's cardinality cap,
// so the scan is small by construction. A gauge view never reaches here -- it has no archive,
// and falls through to the backing's own ladder with every fast path intact.
func (v *View) AggregateColsStats(constraint string, groupCols []GroupCol, aggs []AggSpec, stats *collections.ScanStats, stop func() bool) ([]AggRow, error) {
	arch, sealed := v.SealedArchive()
	if !sealed {
		return v.backing.AggregateColsStats(constraint, groupCols, aggs, stats, stop)
	}
	attrs, groupCol, aggCol := AggProjection(groupCols, aggs)
	live, err := v.backing.QueryProject(constraint, attrs)
	if err != nil {
		return nil, err
	}
	old, err := arch.QueryProject(constraint, attrs)
	if err != nil {
		return nil, err
	}
	return AggregateValues(func(yield func([]classad.Value) bool) {
		for row := range live {
			if !yield(row) {
				return
			}
		}
		for row := range old {
			if !yield(row) {
				return
			}
		}
	}, attrs, groupCols, aggs, groupCol, aggCol, stop)
}
