"""SMT-checked safety of Bridge's creation ownership and rollback transitions.

The sorts and executor map are unbounded. Atomic lock-protected transitions,
fresh executor/admission identities, scope validation and exclusive map ownership
are refinement assumptions, not facts established by this model. Resolve without
a creation admission is a read, not a new claim. CloseSession intentionally removes
all owners of a session and is not a rollback.

These are abstract invariants, not a proof of Go synchronization, network delivery,
storage creation, crash durability, liveness, or the whole creation protocol.
The executable counterparts are services/tools/registry/bridge.go and its tests.
"""

from dataclasses import dataclass, replace
import unittest

from z3 import (
    And, Array, BoolSort, Const, Consts, DeclareSort, If, Implies, K,
    Lambda, Not, Or, Solver, Store, sat, set_param, unsat,
)

set_param("memory_max_size", 256)
Executor, Tenant, Session, Admission = (
    DeclareSort(name) for name in ("Executor", "Tenant", "Session", "Admission")
)
EMPTY_SESSION, EMPTY_ADMISSION = Const("empty_session", Session), Const("empty_admission", Admission)


@dataclass(frozen=True)
class State:
    active: object
    connected: object
    tenant: object
    session: object
    admission: object


def bind(s, executor, tenant, session, admission):
    accepted = And(s.active[executor], s.connected[executor], s.tenant[executor] == tenant,
                   session != EMPTY_SESSION, admission != EMPTY_ADMISSION,
                   Or(s.session[executor] == EMPTY_SESSION,
                      And(s.session[executor] == session, s.admission[executor] == admission)))
    return replace(s, session=If(accepted, Store(s.session, executor, session), s.session),
                   admission=If(accepted, Store(s.admission, executor, admission), s.admission)), accepted


def rollback(s, tenant, session, admission):
    row = Const("rollback_row", Executor)
    remove = And(admission != EMPTY_ADMISSION, s.tenant[row] == tenant,
                 s.session[row] == session, s.admission[row] == admission)
    return replace(s, active=Lambda(row, And(s.active[row], Not(remove))),
                   connected=Lambda(row, And(s.connected[row], Not(remove))))


class CreationOwnershipModelTests(unittest.TestCase):
    def setUp(self):
        self.s = State(Array("active", Executor, BoolSort()), Array("connected", Executor, BoolSort()),
                       Array("tenant", Executor, Tenant), Array("session", Executor, Session),
                       Array("admission", Executor, Admission))
        self.e = Const("executor", Executor)
        self.t, self.other_t = Consts("tenant_a tenant_b", Tenant)
        self.id, self.other_id = Consts("session_a session_b", Session)
        self.a, self.b = Consts("admission_a admission_b", Admission)

    def solver(self, *assumptions):
        solver = Solver()
        solver.set(timeout=5000)
        solver.add(*assumptions)
        return solver

    def prove(self, proposition, *assumptions):
        solver = self.solver(*assumptions)
        self.assertEqual(solver.check(), sat, "inconsistent proof premises")
        solver.add(Not(proposition))
        self.assertEqual(solver.check(), unsat, "counterexample or inconclusive solver result")

    def test_initial_and_inductive_connection_ownership(self):
        initial = replace(self.s, active=K(Executor, False), connected=K(Executor, False))
        self.prove(Implies(initial.connected[self.e], initial.active[self.e]))
        for new in (bind(self.s, self.e, self.t, self.id, self.a)[0],
                    rollback(self.s, self.t, self.id, self.a)):
            self.prove(Implies(new.connected[self.e], new.active[self.e]),
                       Implies(self.s.connected[self.e], self.s.active[self.e]))

    def test_competing_bindings_cannot_replace_the_first_owner(self):
        first, accepted_first = bind(self.s, self.e, self.t, self.id, self.a)
        _, accepted_second = bind(first, self.e, self.t, self.other_id, self.b)
        self.prove(Implies(And(accepted_first, accepted_second),
                           And(self.id == self.other_id, self.a == self.b)))

    def test_rollback_preserves_every_other_tenant_session_or_attempt(self):
        after = rollback(self.s, self.t, self.id, self.a)
        self.prove(And(after.active[self.e] == self.s.active[self.e],
                       after.connected[self.e] == self.s.connected[self.e]),
                   Or(self.s.tenant[self.e] != self.t, self.s.session[self.e] != self.id,
                      self.s.admission[self.e] != self.a))

    def test_empty_rollback_cannot_revoke_an_executor(self):
        after = rollback(self.s, self.t, self.id, EMPTY_ADMISSION)
        self.prove(And(after.active[self.e] == self.s.active[self.e],
                       after.connected[self.e] == self.s.connected[self.e]))

    def test_losing_creation_cannot_disconnect_the_winner(self):
        winner, accepted = bind(self.s, self.e, self.t, self.id, self.a)
        after = rollback(winner, self.t, self.id, self.b)
        self.prove(And(after.active[self.e], after.connected[self.e],
                       after.admission[self.e] == self.a), accepted, self.a != self.b)

    def test_owner_rollback_releases_its_own_executor(self):
        owned, accepted = bind(self.s, self.e, self.t, self.id, self.a)
        after = rollback(owned, self.t, self.id, self.a)
        self.prove(And(Not(after.active[self.e]), Not(after.connected[self.e])), accepted)

    def test_session_wide_rollback_has_a_counterexample(self):
        row = Const("broken_row", Executor)
        remove = And(self.s.tenant[row] == self.t, self.s.session[row] == self.id)
        broken = replace(self.s, active=Lambda(row, And(self.s.active[row], Not(remove))))
        solver = self.solver(self.s.active[self.e], self.s.tenant[self.e] == self.t,
                             self.s.session[self.e] == self.id, self.s.admission[self.e] != self.a,
                             Not(broken.active[self.e]))
        self.assertEqual(solver.check(), sat, "negative control must expose session-wide rollback")


if __name__ == "__main__":
    unittest.main()
