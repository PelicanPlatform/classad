package collections

import "time"

// The stages of a multi-pass query.
//
// QueryPhases splits a query's wall time into EXCLUSIVE phases, which add up but cannot say which
// pass of a multi-pass query a phase belonged to: a top-K's cutoff scan and its projection both
// plan, snapshot and walk records, and their phases land in the same totals. A Step is the other
// view, an INCLUSIVE interval for one pass, with whatever phases ran inside it. A query records a
// handful of them, one per pass, in the order they ran; they never overlap.
//
// Like the phases, steps cost nothing unless the caller asked for timing: every method is nil-safe
// and returns at once on a nil receiver, reading no clock.

// Step names one pass of a multi-pass query. The values are not on any wire and may be renumbered;
// Name is the stable spelling.
type Step uint8

const (
	// StepTopKCutoff is a top-K's columnar cutoff pass: the k-th order value found from the columns
	// alone, segments visited in zone order where the store allows, so the projection that follows
	// can be narrowed to the rows at or beyond it.
	StepTopKCutoff Step = iota
	// StepTopKZoneWalk is a top-K's projection walking the segments in zone order of the order
	// attribute and stopping at the first segment that cannot beat the k rows in hand. It runs
	// where the cutoff pass declined.
	StepTopKZoneWalk
	// StepTopKProject is a top-K's serial projection of every row matching the (possibly narrowed)
	// constraint, heaped to the best k.
	StepTopKProject
	// StepEncode is rendering a finished answer's rows into response frames and writing them. It is
	// inclusive: the frame writes (PhaseWrite) and the rendering between them (PhaseEncode) both
	// fall inside it.
	StepEncode

	// NumSteps is the number of steps, for iterating them.
	NumSteps
)

var stepNames = [NumSteps]string{
	StepTopKCutoff:   "topk.cutoff",
	StepTopKZoneWalk: "topk.zone_walk",
	StepTopKProject:  "topk.project",
	StepEncode:       "encode",
}

// Name is the step's stable lower-case spelling, for a span name or a log field.
func (s Step) Name() string {
	if s < NumSteps {
		return stepNames[s]
	}
	return "unknown"
}

// StepOutcome is how a step ended, where that decides what ran next.
type StepOutcome uint8

const (
	// OutcomeNone is a step with nothing to report beyond its counts.
	OutcomeNone StepOutcome = iota
	// OutcomeNarrowed is a cutoff pass that found the k-th value among more than k rows, so the
	// projection was narrowed to the rows at or beyond it.
	OutcomeNarrowed
	// OutcomeFew is a cutoff pass that saw k rows or fewer: there was nothing to narrow, and the
	// projection ran on the constraint as given.
	OutcomeFew
	// OutcomeDeclined is a pass that could not serve the query (a constraint the columns cannot
	// evaluate, an order attribute that is not a numeric column, ...), so a slower one followed.
	OutcomeDeclined
)

var outcomeNames = [...]string{
	OutcomeNone:     "",
	OutcomeNarrowed: "narrowed",
	OutcomeFew:      "few",
	OutcomeDeclined: "declined",
}

// Name is the outcome's stable spelling; "" for OutcomeNone.
func (o StepOutcome) Name() string {
	if int(o) < len(outcomeNames) {
		return outcomeNames[o]
	}
	return "unknown"
}

// MaxSteps is how many steps one query records. A query's passes are few and fixed by its shape (a
// top-K over a view that has sealed runs up to six: the passes of both halves, then the encode),
// and the array is part of QueryPhases, which is copied by value into a query log record; a step
// past the limit is counted in StepsDropped rather than recorded.
const MaxSteps = 8

// StepSpan is one recorded step.
type StepSpan struct {
	Step    Step
	Outcome StepOutcome
	// First and End are the step's bounds as offsets from QueryPhases.Start.
	First, End time.Duration
	// Rows is what the step produced: the order values a cutoff pass saw, the rows a projection
	// kept, the rows an encode wrote.
	Rows int32
	// SegmentsScanned and SegmentsSkipped are the segments the step walked and the ones it passed
	// over without reading a record (pruned by a zone map, or never reached by an ordered walk), as
	// far as the step's code path counts them; zero where it does not.
	SegmentsScanned, SegmentsSkipped int32
}

// Duration is the step's inclusive wall time.
func (s StepSpan) Duration() time.Duration { return s.End - s.First }

// AddStep records a step that began at m (from Mark) and ends now. span's Step, Outcome and counts
// are kept; its bounds are filled in here. Nil-safe: on a nil receiver it reads no clock.
//
// A step does not claim time from the phases, and the phases recorded inside it are not subtracted
// from it: the two are separate views of the same wall time.
func (p *QueryPhases) AddStep(m PhaseMark, span StepSpan) {
	if p == nil {
		return
	}
	if p.NSteps >= MaxSteps {
		p.StepsDropped++
		return
	}
	now := phaseClock()
	if p.Start.IsZero() {
		p.Start = m.t
	}
	span.First, span.End = m.t.Sub(p.Start), now.Sub(p.Start)
	p.Steps[p.NSteps] = span
	p.NSteps++
}

// RecordedSteps is the steps recorded so far, in the order they ran. It aliases p's array; nil on a
// nil receiver.
func (p *QueryPhases) RecordedSteps() []StepSpan {
	if p == nil {
		return nil
	}
	return p.Steps[:p.NSteps]
}
