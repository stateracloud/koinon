// SPDX-License-Identifier: Apache-2.0

package egressclass

// Mark is a fact of the home mark that can be unknown. It maps to a nullable boolean column.
type Mark int8

// Marks.
const (
	MarkUnknown Mark = iota
	MarkNo
	MarkYes
)

// MarkOf maps a nullable boolean column to a Mark.
func MarkOf(valid, value bool) Mark {
	switch {
	case !valid:
		return MarkUnknown
	case value:
		return MarkYes
	}
	return MarkNo
}

// HomeMark is what the agent's home has held, stored with the home (the columns of agent_sandboxes that
// migration 00162 adds). The SQL of RecordAgentSandbox, SetSandboxRestore and the egress_class queries
// does what these methods do; the specs of the store check that they agree.
//
// The home is the lineage of agent_sandboxes.home_generation: a restore from a checkpoint and a database
// restore keep it, and only a sandbox made with no home to restore starts a new one (a new, empty home).
// A database restore does not keep a clean mark: the backup can be older than what the home read since
// (see DatabaseRestored).
type HomeMark struct {
	// Held: the present home has held private data. Unknown for a row from before the mark.
	Held Mark
	// HeldGeneration is the home generation that a Held of MarkNo is true for. A clean mark of another
	// generation says nothing.
	HeldGeneration string
	// Next: the home that is being made has had a source rendered into it. It becomes Held when the new
	// generation is recorded.
	Next Mark
}

// State is what the home of generation has held.
func (m HomeMark) State(generation string) HomeState {
	switch {
	case m.Held == MarkYes:
		return HomeHeld
	case m.Held == MarkNo && generation != "" && m.HeldGeneration == generation:
		return HomeClean
	case generation == "" && m.Next == MarkNo:
		// No sandbox of this lineage was observed yet, and the reconciler made the sandbox with no home to
		// restore and rendered no source into it: the first home of the agent, or the home of a new task of an
		// ephemeral agent (the sandbox of the old task is deleted first). It is empty.
		return HomeClean
	}
	return HomeUnknown
}

// Rendered is a reconciler pass that renders the agent's sources into its sandbox; listed says the agent
// has a source of private data. The mark is written before the sources reach the sandbox, and only goes up.
func (m HomeMark) Rendered(listed bool, generation string) HomeMark {
	if listed {
		m.Held, m.HeldGeneration, m.Next = MarkYes, generation, MarkYes
	}
	return m
}

// EmptyHomeStarts is the reconciler making a sandbox with no home to restore: the new home holds what this
// pass renders into it.
func (m HomeMark) EmptyHomeStarts(listed bool) HomeMark {
	m.Next = MarkNo
	if listed {
		m.Next = MarkYes
	}
	return m
}

// MakesSandbox is the reconciler making a sandbox (StartEmptyHomeMark). With a restore pending the new sandbox
// keeps the home, so the mark does not change: a mark never goes down inside one home. Otherwise the sandbox has
// a new, empty home (EmptyHomeStarts).
func (m HomeMark) MakesSandbox(listed, restorePending bool) HomeMark {
	if restorePending {
		return m
	}
	return m.EmptyHomeStarts(listed)
}

// Recorded is the observation of the sandbox: from generation old to generation now. A new generation is a
// new, empty home, which holds what was rendered into it since it started.
func (m HomeMark) Recorded(old, now string) HomeMark {
	if now == "" || now == old {
		return m
	}
	m.Held, m.HeldGeneration = m.Next, now
	return m
}

// RestoreFrom is a restore of a checkpoint of generation from into the home of generation now. A
// checkpoint of another home can hold what that home held, so the mark becomes unknown.
func (m HomeMark) RestoreFrom(from, now string) HomeMark {
	if m.Held == MarkNo && from != now {
		m.Held = MarkUnknown
	}
	return m
}

// DatabaseRestored is a restore of the database from a backup. The sandbox and its home live on outside the
// database and can have read private data after the backup was taken, so a clean mark (MarkNo) says nothing
// any more and becomes unknown. A held mark stays. koinon-api applies this to every row when it starts in
// restore hold (ADR 0107), which each restored install does before it is released.
func (m HomeMark) DatabaseRestored() HomeMark {
	if m.Held == MarkNo {
		m.Held = MarkUnknown
	}
	if m.Next == MarkNo {
		m.Next = MarkUnknown
	}
	return m
}
