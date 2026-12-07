"""Inductive safety of bounded publication claims and generation acknowledgement.

Claim captures a generation and reserves one slot atomically. Dirty increments
the tracked generation. Successful completion retires the reference only when
that captured generation is still current; failure retains it. Cancellation
leaves unacknowledged references for rediscovery; joining the actual tasks is
covered by runtime tests, not this model.
These transitions map to Worker.claim/complete and metadata's running-key set
plus Flush's captured Revision/current SyncedRevision update.

Generations are mathematical integers. Refinement assumes no counter overflow,
one completion per claim, atomic mutex-protected transitions, and correct
backend acknowledgement. The model covers a tracked reference, not overflow
rediscovery, disk failure, object dependency order, placement, Go refinement,
or fairness and liveness under arbitrary arrivals.
"""

from dataclasses import dataclass, replace
import unittest

from z3 import And, Bool, If, Implies, Int, Not, Solver, sat, set_param, unsat

set_param("memory_max_size", 256)


@dataclass(frozen=True)
class State:
    generation: object
    acknowledged: object
    captured: object
    pending: object
    running: object


def invariant(s):
    return And(
        s.acknowledged >= 0, s.acknowledged <= s.generation,
        s.captured >= 0, s.captured <= s.generation,
        Implies(s.running, And(s.pending, s.captured >= s.acknowledged)),
        Implies(s.acknowledged < s.generation, s.pending),
    )


def dirty(s):
    return replace(s, generation=s.generation + 1, pending=True)


def claim(s):
    return replace(s, captured=s.generation, running=True)


def complete(s, success):
    return replace(
        s, acknowledged=If(success, s.captured, s.acknowledged),
        pending=If(success, s.generation != s.captured, True), running=False,
    )


class ReplicationGenerationModelTests(unittest.TestCase):
    def setUp(self):
        self.s = State(Int("generation"), Int("acknowledged"), Int("captured"),
                       Bool("pending"), Bool("running"))
        self.success = Bool("success")

    def solver(self, *premises):
        solver = Solver()
        solver.set(timeout=5000)
        solver.add(*premises)
        return solver

    def prove(self, proposition, *premises):
        solver = self.solver(*premises)
        self.assertEqual(solver.check(), sat, "inconsistent proof premises")
        solver.add(Not(proposition))
        self.assertEqual(solver.check(), unsat, "counterexample or inconclusive result")

    def test_initial_state_and_transitions_preserve_dirty_reference(self):
        self.prove(invariant(State(0, 0, 0, False, False)))
        for after, enabled in [
            (dirty(self.s), True),
            (claim(self.s), And(self.s.pending, Not(self.s.running))),
            (complete(self.s, self.success), self.s.running),
        ]:
            self.prove(invariant(after), invariant(self.s), enabled)

    def test_success_cannot_acknowledge_changes_after_its_capture(self):
        after = complete(dirty(claim(self.s)), True)
        self.prove(And(after.pending, after.acknowledged < after.generation),
                   invariant(self.s), self.s.pending, Not(self.s.running))

    def test_failure_retains_the_reference_and_previous_acknowledgement(self):
        after = complete(self.s, False)
        self.prove(And(after.pending, Not(after.running),
                       after.acknowledged == self.s.acknowledged),
                   invariant(self.s), self.s.running)

    def test_one_session_cannot_claim_two_concurrent_slots(self):
        after = claim(self.s)
        self.prove(Not(And(after.pending, Not(after.running))),
                   invariant(self.s), self.s.pending, Not(self.s.running))

    def test_claim_and_completion_preserve_global_slot_budget(self):
        others, limit = Int("other_active"), Int("slot_limit")
        for after, enabled in [
            (claim(self.s), And(self.s.pending, Not(self.s.running), others < limit)),
            (complete(self.s, self.success), self.s.running),
        ]:
            self.prove(others + If(after.running, 1, 0) <= limit,
                       invariant(self.s), others >= 0, limit > 0,
                       others + If(self.s.running, 1, 0) <= limit, enabled)

    def test_unconditional_retirement_loses_a_new_generation(self):
        after = replace(complete(self.s, True), pending=False)
        solver = self.solver(invariant(self.s), self.s.running,
                             self.s.generation > self.s.captured,
                             Not(invariant(after)))
        self.assertEqual(solver.check(), sat, "negative control must expose lost dirty work")


if __name__ == "__main__":
    unittest.main()
