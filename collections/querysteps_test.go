package collections

import (
	"testing"
	"time"
)

// Steps are recorded in order with their bounds relative to Start, stop at MaxSteps with the rest
// counted, and cost a nil receiver no clock read.
func TestQuerySteps(t *testing.T) {
	var nilP *QueryPhases
	reads := 0
	saved := phaseClock
	t.Cleanup(func() { phaseClock = saved })
	base := time.Unix(1000, 0)
	now := base
	phaseClock = func() time.Time { reads++; return now }

	nilP.AddStep(nilP.Mark(), StepSpan{Step: StepEncode})
	if reads != 0 || nilP.RecordedSteps() != nil {
		t.Fatalf("a nil sink read the clock %d times", reads)
	}

	var p QueryPhases
	for i := range MaxSteps + 2 {
		m := p.Mark()
		now = now.Add(time.Millisecond)
		p.AddStep(m, StepSpan{Step: Step(i % int(NumSteps)), Rows: int32(i)})
	}
	got := p.RecordedSteps()
	if len(got) != MaxSteps || p.StepsDropped != 2 {
		t.Fatalf("%d steps recorded, %d dropped; want %d and 2", len(got), p.StepsDropped, MaxSteps)
	}
	for i, s := range got {
		if s.First != time.Duration(i)*time.Millisecond || s.Duration() != time.Millisecond || s.Rows != int32(i) {
			t.Errorf("step %d: %+v", i, s)
		}
	}
	if p.Accounted() != 0 {
		t.Errorf("steps claimed %v from the phases", p.Accounted())
	}
	if StepTopKCutoff.Name() != "topk.cutoff" || OutcomeDeclined.Name() != "declined" || NumSteps.Name() != "unknown" ||
		OutcomeNone.Name() != "" || StepOutcome(200).Name() != "unknown" {
		t.Error("step or outcome names changed")
	}
}
