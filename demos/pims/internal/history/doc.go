// Package history writes five years of a clinic group's past to MySQL, so that the
// demo has something to compare today with. It is what the Initialise step runs.
//
// A Generator is deterministic: the same Config always gives the same rows, with the same ids,
// so a load that stopped half way is finished by generating again and writing from the month
// where it left off. Rows are never updated or deleted, only inserted (INSERT IGNORE on fixed
// ids), so Debezium and Tableflow carry them like the simulator's, and a month written twice
// adds nothing. The history ends the day before the simulator's start date, on the
// simulator's clock (UTC), never on the wall clock, so the simulator carries on from the
// day it ends.
//
// This is not a simulation: it starts no simulator, claims nothing of the simulator's state
// and counts nothing in its stats. A person starts it, once.
package history
