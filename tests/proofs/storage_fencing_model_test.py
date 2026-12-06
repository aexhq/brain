"""Abstract safety of Storage's partition-local owner/epoch/revision operations.

The key/owner sorts are unbounded and counters use the implementation's uint64
arithmetic. Each transition assumes one atomic metadata mutation under the
owning partition's lock, with validation and no unmodeled writer. A failed disk
write may have committed; error outcomes and crash durability are not proved.

This is not a fleet lease: placement must fence the old partition, and external
publication additionally relies on the adapter's atomic version precondition.
The executable counterparts are metadata.Store.Put/Claim and fencing_test.go.
"""

from dataclasses import dataclass, replace
import unittest

from z3 import (
    And, Array, BitVec, BitVecSort, BitVecVal, Bool, BoolSort, Const,
    DeclareSort, If, Implies, K, Not, Solver, Store, UGT, sat, set_param, unsat,
)

set_param("memory_max_size", 256)
Key, Owner = DeclareSort("StorageKey"), DeclareSort("StorageOwner")
EMPTY = Const("empty_storage_owner", Owner)
Counter = BitVecSort(64)
ZERO, ONE = BitVecVal(0, 64), BitVecVal(1, 64)


@dataclass(frozen=True)
class State:
    present: object
    owner: object
    epoch: object
    revision: object
    deleted: object


def mutate(s, key, accepted, **fields):
    return replace(s, **{
        name: If(accepted, Store(getattr(s, name), key, value), getattr(s, name))
        for name, value in fields.items()
    })


def create(s, key, owner, epoch, deleted):
    accepted = And(Not(s.present[key]), owner != EMPTY, epoch != ZERO)
    return mutate(s, key, accepted, present=True, owner=owner, epoch=epoch,
                  revision=ONE, deleted=deleted), accepted


def claim(s, key, owner, epoch):
    accepted = And(s.present[key], Not(s.deleted[key]), owner != EMPTY,
                   UGT(epoch, s.epoch[key]))
    return mutate(s, key, accepted, owner=owner, epoch=epoch,
                  revision=s.revision[key] + ONE), accepted


def write(s, key, owner, epoch, expected, deleted):
    accepted = And(s.present[key], Not(s.deleted[key]), owner != EMPTY,
                   epoch != ZERO, expected != ZERO, s.owner[key] == owner,
                   s.epoch[key] == epoch, s.revision[key] == expected)
    return mutate(s, key, accepted, revision=expected + ONE, deleted=deleted), accepted


class StorageFencingModelTests(unittest.TestCase):
    def setUp(self):
        self.s = State(Array("present", Key, BoolSort()), Array("owner", Key, Owner),
                       Array("epoch", Key, Counter), Array("revision", Key, Counter),
                       Array("deleted", Key, BoolSort()))
        self.key, self.other = Const("key", Key), Const("other_key", Key)
        self.owner = Const("caller_owner", Owner)
        self.epoch, self.expected = BitVec("caller_epoch", 64), BitVec("expected", 64)
        self.deleted = Bool("next_deleted")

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

    def transitions(self):
        return [
            create(self.s, self.key, self.owner, self.epoch, self.deleted)[0],
            claim(self.s, self.key, self.owner, self.epoch)[0],
            write(self.s, self.key, self.owner, self.epoch, self.expected, self.deleted)[0],
        ]

    def test_tombstones_are_initially_absent_and_never_resurrect(self):
        initial = replace(self.s, present=K(Key, False), deleted=K(Key, False))
        self.prove(Not(And(initial.present[self.other], initial.deleted[self.other])))
        for after in self.transitions():
            self.prove(Implies(And(self.s.present[self.other], self.s.deleted[self.other]),
                               And(after.present[self.other], after.deleted[self.other])))

    def test_successful_claim_fences_prior_epoch_even_with_current_revision(self):
        after, accepted = claim(self.s, self.key, self.owner, self.epoch)
        _, stale = write(after, self.key, self.s.owner[self.key], self.s.epoch[self.key],
                         after.revision[self.key], False)
        self.prove(Not(stale), accepted)
        self.prove(UGT(after.epoch[self.key], self.s.epoch[self.key]), accepted)

    def test_one_expected_revision_cannot_admit_two_consecutive_writes(self):
        after, accepted = write(self.s, self.key, self.owner, self.epoch,
                                self.expected, False)
        _, duplicate = write(after, self.key, self.owner, self.epoch,
                             self.expected, self.deleted)
        self.prove(Not(duplicate), accepted)

    def test_mutations_preserve_other_session_keys(self):
        for after in self.transitions():
            self.prove(And(*[
                getattr(after, field)[self.other] == getattr(self.s, field)[self.other]
                for field in State.__dataclass_fields__
            ]), self.key != self.other)

    def test_ignoring_epoch_admits_a_stale_owner_counterexample(self):
        after, accepted = claim(self.s, self.key, self.owner, self.epoch)
        broken_write = And(after.present[self.key], Not(after.deleted[self.key]),
                           after.owner[self.key] == self.s.owner[self.key],
                           after.revision[self.key] != ZERO)
        solver = self.solver(accepted, self.s.owner[self.key] == self.owner,
                             self.s.epoch[self.key] != ZERO, broken_write)
        self.assertEqual(solver.check(), sat, "negative control must expose the stale epoch")

    def test_revision_monotonicity_is_not_claimed_across_uint64_wrap(self):
        after, accepted = write(self.s, self.key, self.owner, self.epoch,
                                self.expected, False)
        solver = self.solver(accepted, self.expected == BitVecVal(2**64 - 1, 64),
                             after.revision[self.key] == ZERO)
        self.assertEqual(solver.check(), sat, "counter arithmetic must match uint64")


if __name__ == "__main__":
    unittest.main()
