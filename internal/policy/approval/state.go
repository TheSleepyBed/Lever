package approval

import (
	"errors"
	"fmt"
)

// Approval state machine (ADR-0008), owned by Policy & Approval
// exactly as the task state machine is owned by the Task Engine
// (ADR-0004): the transition table lives here, Engine.transition
// is the only mutation entry, and an illegal move is a hard error,
// never a silent write.
//
//	pending -> approved | rejected | expired | cancelled
//
// Every decided state is terminal and irreversible: a decided card
// is never resurrected, re-decided or re-opened — a genuine re-run
// asks again on a fresh card. Identity is legal only for pending
// (Create refreshing a still-pending card's blast radius).
var transitions = map[Status]map[Status]bool{
	StatusPending: {
		StatusApproved: true, StatusRejected: true,
		StatusExpired: true, StatusCancelled: true,
	},
	StatusApproved:  {},
	StatusRejected:  {},
	StatusExpired:   {},
	StatusCancelled: {},
}

// ValidTransition reports whether from->to is legal. Unknown status
// names never transition, in either direction.
func ValidTransition(from, to Status) bool {
	next, ok := transitions[from]
	if !ok {
		return false
	}
	if _, ok := transitions[to]; !ok {
		return false
	}
	return (from == StatusPending && from == to) || next[to]
}

// Terminal reports whether the request is decided for good.
func (s Status) Terminal() bool {
	next, ok := transitions[s]
	return ok && len(next) == 0
}

// ErrIllegalTransition is returned for a move the state machine
// forbids. Callers that asked for the move must surface it.
var ErrIllegalTransition = errors.New("approval: illegal state transition")

// CheckTransition validates from->to against the table.
func CheckTransition(from, to Status) error {
	if !ValidTransition(from, to) {
		return fmt.Errorf("%w: %s -> %s", ErrIllegalTransition, from, to)
	}
	return nil
}
