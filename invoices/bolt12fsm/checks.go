package bolt12fsm

// Violation names the first shape rule a state breaks. ViolationNone means the
// state keeps every rule.
type Violation uint64

const (
	// ViolationNone means no rule is broken.
	ViolationNone Violation = 0

	// ViolationAbsentRecords is a set without a memory set that has
	// records.
	ViolationAbsentRecords Violation = 1

	// ViolationEmptyMemory is a memory set without records.
	ViolationEmptyMemory Violation = 2

	// ViolationNoAccepted is an idle memory set without an accepted
	// record: a set that holds nothing must go.
	ViolationNoAccepted Violation = 3
)

// WellFormed checks the shape of a state: a memory set has records and an
// idle one holds an accepted HTLC, and a set without a memory set has none.
func WellFormed(s State) Violation {
	switch st := s.(type) {
	case *Holding:
		if len(st.Htlcs) == 0 {
			return ViolationEmptyMemory
		}
		if !anyAccepted(st.Htlcs) {
			return ViolationNoAccepted
		}

		return ViolationNone

	case *AwaitingArrival:
		return setShape(st.HtlcSet)

	case *AwaitingRebuild:
		return setShape(st.HtlcSet)

	case *AwaitingRow:
		return setShape(st.HtlcSet)

	case *AwaitingEvaluation:
		return setShape(st.HtlcSet)

	case *AwaitingWrite:
		return setShape(st.HtlcSet)
	}

	return ViolationNone
}

// setShape checks the shape of the set of a waiting state.
func setShape(set Set) Violation {
	switch {
	case !set.Held && len(set.Htlcs) > 0:
		return ViolationAbsentRecords

	case set.Held && len(set.Htlcs) == 0:
		return ViolationEmptyMemory
	}

	return ViolationNone
}
