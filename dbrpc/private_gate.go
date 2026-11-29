package dbrpc

import (
	"errors"

	"github.com/PelicanPlatform/classad/collections"
	"github.com/PelicanPlatform/classad/db"
)

// Refusing a constraint that reads a secret.
//
// Redaction protects the VALUES an unprivileged connection is served; it does nothing about what a
// constraint may READ. Evaluation has no notion of privacy, so before this a read-only client could ask
// `ClaimId == "guess"` and learn the answer from whether the row came back -- and with `regexp("^abc",
// ClaimId)` or `substr(ClaimId,0,6) == "secret"` recover a claim capability in a number of queries linear
// in its length, rather than exponential. `count(*) where ClaimId == …` did the same through the
// aggregate, whose gate checked group columns, aggregate arguments and per-aggregate filters but never
// the WHERE clause.
//
// So an unprivileged connection may not reference a private attribute in a constraint at all: it is an
// error, not an empty result. An error says what happened, and matching-nothing would still be a signal
// if it were ever distinguishable from a genuine no-match.
//
// The check runs once per query, on the parsed expression, and costs nothing per record: a public
// constraint takes exactly the path it took before.

// refusePrivateConstraint reports whether a constraint must be refused for this connection, writing the
// error frame if so. A privileged (IncludePrivate) connection is never refused.
//
// It refuses two things: a reference to a private attribute anywhere in the expression, at any scope; and
// an expression that names attributes dynamically (eval of a non-constant), because a reference this
// cannot see is a reference it cannot check. eval("ClaimId") IS seen -- the constant is checked as if it
// had been written as a reference.
func refusePrivateConstraint(reqID uint64, constraint string, includePrivate bool, write func([]byte)) bool {
	return refusePrivateConstraintTimed(nil, reqID, constraint, includePrivate, write)
}

// refusePrivateConstraintTimed is refusePrivateConstraint with the check, which parses the
// constraint, timed as collections.PhaseParse into ph (nil: untimed).
func refusePrivateConstraintTimed(ph *collections.QueryPhases, reqID uint64, constraint string, includePrivate bool, write func([]byte)) bool {
	if includePrivate {
		return false
	}
	m := ph.Mark()
	defer ph.Record(collections.PhaseParse, m)
	if err := privateConstraintError(constraint, includePrivate); err != nil {
		write(respErr(reqID, err.Error()))
		return true
	}
	return false
}

// privateConstraintError IS the gate; refusePrivateConstraint is it plus an error frame.
//
// Split so the in-process reader applies the SAME rule rather than its own copy of it. An
// authorization check with two implementations is two checks, and the second one is the one that
// gets forgotten when the first is tightened -- which is how this one was reached in the first
// place (the aggregate gate checked group columns and filters and never the WHERE clause).
func privateConstraintError(constraint string, includePrivate bool) error {
	if includePrivate {
		return nil
	}
	attr, dynamic := db.PrivateConstraintRef(constraint)
	if attr != "" {
		return errors.New("cannot reference private attribute " + attr + " in a constraint")
	}
	if dynamic {
		return errors.New("cannot use a dynamic attribute reference in a constraint: " +
			"its target cannot be checked against the private-attribute rules")
	}
	return nil
}
