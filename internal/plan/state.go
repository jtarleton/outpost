package plan

// State is an operation's lifecycle state.
type State string

const (
	StatePending   State = "pending"
	StateRunning   State = "running"
	StateRefused   State = "refused" // never ran
	StateSucceeded State = "succeeded"
	StateFailed    State = "failed" // stopped; snapshot available for undo
	// StateNeedsAttention: drush deploy (or leaving maintenance) failed. The
	// site is left in maintenance mode on purpose, as Stagecoach's update
	// sequence does: half-applied updates shouldn't serve traffic.
	StateNeedsAttention State = "needs_attention"
	// StateRolledBack: a step between dropping the tables and sanitizing
	// failed, so the snapshot was restored automatically. No imported rows —
	// possibly unsanitized production data — are left behind.
	StateRolledBack State = "rolled_back"
	// StateInterrupted: found running at startup (the daemon died mid-op).
	StateInterrupted State = "interrupted"
)

// States lists every state.
func States() []State {
	return []State{StatePending, StateRunning, StateRefused, StateSucceeded, StateFailed,
		StateNeedsAttention, StateRolledBack, StateInterrupted}
}

// Terminal reports whether no further transition happens from s.
func (s State) Terminal() bool {
	switch s {
	case StateRefused, StateSucceeded, StateFailed, StateNeedsAttention, StateRolledBack, StateInterrupted:
		return true
	}
	return false
}

// CanTransition reports whether from -> to is legal.
func CanTransition(from, to State) bool {
	switch from {
	case StatePending:
		return to == StateRunning || to == StateRefused
	case StateRunning:
		return to == StateSucceeded || to == StateFailed || to == StateNeedsAttention ||
			to == StateRolledBack || to == StateInterrupted
	}
	return false
}

// Outcome is how a step ended.
type Outcome string

const (
	OK     Outcome = "ok"
	Failed Outcome = "failed"
)

// Action is what the executor does next.
type Action string

const (
	Continue Action = "continue" // run the next step
	Finish   Action = "finish"   // stop in Decision.Next
	// Rollback restores the pre-pull snapshot (or, without one, drops every
	// table) and then stops in rolled_back.
	Rollback Action = "rollback"
	// HoldMaintenance stops with maintenance mode left on.
	HoldMaintenance Action = "hold_maintenance"
	Wait            Action = "wait" // not running: nothing to do
)

// Decision is Next's answer.
type Decision struct {
	Action Action
	Next   State
}

// rollbackWindow is where a failure leaves imported-but-unsanitized rows (or
// a half-imported database) behind, so it is undone automatically. A failed
// undo restore is the same situation: half a snapshot is loaded.
func rollbackWindow(s Step) bool {
	switch s {
	case StepRestore, StepDBDrop, StepDBImport, StepMaintenanceOn, StepSanitize:
		return true
	}
	return false
}

// Next decides what follows a step. Pure.
func Next(cur State, step Step, out Outcome, last bool) Decision {
	if cur != StateRunning || !step.Valid() {
		return Decision{Wait, cur}
	}
	if out == OK {
		if last {
			return Decision{Finish, StateSucceeded}
		}
		return Decision{Continue, StateRunning}
	}
	if out != Failed {
		return Decision{Wait, cur}
	}
	switch {
	case rollbackWindow(step):
		return Decision{Rollback, StateRolledBack}
	case step == StepDrushDeploy || step == StepMaintenanceOff:
		return Decision{HoldMaintenance, StateNeedsAttention}
	default:
		return Decision{Finish, StateFailed}
	}
}
