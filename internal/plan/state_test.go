package plan

import "testing"

func TestNext(t *testing.T) {
	cases := []struct {
		step Step
		out  Outcome
		last bool
		want Decision
	}{
		{StepSnapshot, OK, false, Decision{Continue, StateRunning}},
		{StepRecord, OK, true, Decision{Finish, StateSucceeded}},
		{StepSnapshot, Failed, false, Decision{Finish, StateFailed}},
		{StepCodeCheckout, Failed, false, Decision{Finish, StateFailed}},
		{StepComposer, Failed, false, Decision{Finish, StateFailed}},
		{StepRestore, Failed, false, Decision{Rollback, StateRolledBack}},
		{StepDBDrop, Failed, false, Decision{Rollback, StateRolledBack}},
		{StepDBImport, Failed, false, Decision{Rollback, StateRolledBack}},
		{StepMaintenanceOn, Failed, false, Decision{Rollback, StateRolledBack}},
		{StepSanitize, Failed, false, Decision{Rollback, StateRolledBack}},
		{StepDrushDeploy, Failed, false, Decision{HoldMaintenance, StateNeedsAttention}},
		{StepMaintenanceOff, Failed, false, Decision{HoldMaintenance, StateNeedsAttention}},
		{StepDBRecord, Failed, false, Decision{Finish, StateFailed}},
		{StepFiles, Failed, false, Decision{Finish, StateFailed}},
		{StepRecord, Failed, true, Decision{Finish, StateFailed}},
	}
	for _, c := range cases {
		if got := Next(StateRunning, c.step, c.out, c.last); got != c.want {
			t.Errorf("Next(running, %s, %s, last=%v) = %+v, want %+v", c.step, c.out, c.last, got, c.want)
		}
	}
}

// TestNextIsTotal: for every state, step (plus a bogus one), outcome (plus a
// bogus one) and position, Next returns a known action and either stays put
// or makes a legal transition. Terminal states never act; rollback happens
// only where unsanitized or half-imported rows could be left behind.
func TestNextIsTotal(t *testing.T) {
	steps := append(append([]Step(nil), Order...), Step("bogus"))
	states := append(States(), State("bogus"))
	outcomes := []Outcome{OK, Failed, Outcome("bogus")}

	for _, cur := range states {
		for _, s := range steps {
			for _, out := range outcomes {
				for _, last := range []bool{false, true} {
					d := Next(cur, s, out, last)
					switch d.Action {
					case Continue, Finish, Rollback, HoldMaintenance, Wait:
					default:
						t.Fatalf("Next(%s,%s,%s,%v): unknown action %q", cur, s, out, last, d.Action)
					}
					if d.Next != cur && !CanTransition(cur, d.Next) {
						t.Errorf("Next(%s,%s,%s,%v): illegal %s -> %s", cur, s, out, last, cur, d.Next)
					}
					if cur.Terminal() && (d.Action != Wait || d.Next != cur) {
						t.Errorf("Next(%s,...) acted on a terminal state: %+v", cur, d)
					}
					if d.Action == Continue && (out != OK || last || d.Next != StateRunning) {
						t.Errorf("Next(%s,%s,%s,%v): bad continue %+v", cur, s, out, last, d)
					}
					if (d.Action == Finish || d.Action == Rollback || d.Action == HoldMaintenance) && !d.Next.Terminal() {
						t.Errorf("Next(%s,%s,%s,%v): stops in non-terminal %s", cur, s, out, last, d.Next)
					}
					if d.Action == Rollback && !rollbackWindow(s) {
						t.Errorf("rollback outside the rollback window at %s", s)
					}
					if out == Failed && cur == StateRunning && s.Valid() && rollbackWindow(s) && d.Action != Rollback {
						t.Errorf("failure at %s left imported rows behind (%+v)", s, d)
					}
					if d.Next == StateSucceeded && cur != StateSucceeded && (out != OK || !last) {
						t.Errorf("succeeded without finishing the last step")
					}
				}
			}
		}
	}
}

func TestNextIsPure(t *testing.T) {
	for _, s := range Order {
		first := Next(StateRunning, s, Failed, false)
		second := Next(StateRunning, s, Failed, false)
		if first != second {
			t.Fatal("Next not deterministic")
		}
	}
}

func TestTransitions(t *testing.T) {
	for _, s := range States() {
		if CanTransition(s, s) {
			t.Errorf("self transition allowed for %s", s)
		}
		if s.Terminal() {
			for _, to := range States() {
				if CanTransition(s, to) {
					t.Errorf("terminal %s can move to %s", s, to)
				}
			}
		}
	}
}
