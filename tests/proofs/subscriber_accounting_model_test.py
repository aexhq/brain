"""Inductive safety of subscriber-local byte accounting and terminal outcomes.

Subscription.publish holds its mutex through enqueue/charge or overflow/Done.
Consumed and Err use that mutex; Log.remove retains the first terminal outcome
under the append and subscriber locks. Receive moves a queued event to its
consumer without releasing the charge. Consumption is valid exactly once per
received event, with its original payload; the API does not enforce that premise.

Queue availability is an input to publication, not a proof of channel capacity.
Event costs are positive, counters are mathematical integers, and refinement
requires no int64 overflow, Go mutex/channel semantics, and no unmodeled writer.
These checks do not prove Go refinement, scheduling, durability, or client delivery.
"""

from dataclasses import dataclass, replace
import unittest

from z3 import And, Bool, If, Implies, Int, Not, Solver, sat, set_param, unsat

set_param("memory_max_size", 256)


@dataclass(frozen=True)
class State:
    queued: object
    received: object
    charged: object
    active: object
    error: object


def invariant(s, limit):
    return And(s.queued >= 0, s.received >= 0,
               s.charged == s.queued + s.received, s.charged <= limit,
               s.error >= 0, s.error <= 3, Implies(s.active, s.error == 0))


def publish(s, cost, room, limit):
    accepted = And(s.active, room, s.charged + cost <= limit)
    overflow = And(s.active, Not(accepted))
    return replace(
        s, queued=If(accepted, s.queued + cost, s.queued),
        charged=If(accepted, s.charged + cost, s.charged),
        active=And(s.active, Not(overflow)),
        error=If(overflow, If(s.charged + cost > limit, 1, 2), s.error),
    ), accepted


def receive(s, cost):
    return replace(s, queued=s.queued - cost, received=s.received + cost)


def consume(s, cost):
    return replace(s, received=s.received - cost, charged=s.charged - cost)


def close(s, reason):
    return replace(s, active=False, error=If(s.active, reason, s.error))


class SubscriberAccountingModelTests(unittest.TestCase):
    def setUp(self):
        self.s = State(Int("queued_bytes"), Int("received_bytes"),
                       Int("charged_bytes"), Bool("active"), Int("error"))
        self.cost, self.limit = Int("event_cost"), Int("byte_limit")
        self.room, self.reason = Bool("queue_room"), Int("close_reason")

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
            (publish(self.s, self.cost, self.room, self.limit)[0], self.cost > 0),
            (receive(self.s, self.cost), And(self.cost > 0, self.cost <= self.s.queued)),
            (consume(self.s, self.cost), And(self.cost > 0, self.cost <= self.s.received)),
            (close(self.s, self.reason), And(self.reason >= 0, self.reason <= 3)),
        ]

    def test_initial_state_and_every_transition_preserve_accounting_and_bounds(self):
        self.prove(invariant(State(0, 0, 0, True, 0), self.limit), self.limit > 0)
        for after, enabled in self.transitions():
            self.prove(invariant(after, self.limit), self.limit > 0,
                       invariant(self.s, self.limit), enabled)

    def test_closed_subscriber_never_reopens_or_replaces_its_terminal_outcome(self):
        for after, enabled in self.transitions():
            self.prove(And(Not(after.active), after.error == self.s.error),
                       self.limit > 0, invariant(self.s, self.limit),
                       Not(self.s.active), enabled)

    def test_overflow_records_terminal_outcome_in_the_same_transition(self):
        after, accepted = publish(self.s, self.cost, self.room, self.limit)
        self.prove(And(Not(accepted), Not(after.active), after.error == 1),
                   self.limit > 0, invariant(self.s, self.limit), self.s.active,
                   self.cost > 0, self.s.charged + self.cost > self.limit)

    def test_two_publications_cannot_spend_the_same_remaining_budget(self):
        other_cost = Int("other_event_cost")
        after, first = publish(self.s, self.cost, self.room, self.limit)
        _, second = publish(after, other_cost, True, self.limit)
        self.prove(Not(second), self.limit > 0, invariant(self.s, self.limit),
                   self.cost > 0, other_cost > 0, first,
                   self.s.charged + self.cost + other_cost > self.limit)

    def test_send_without_reserved_charge_admits_negative_accounting(self):
        uncharged = State(self.cost, 0, 0, True, 0)
        after = consume(receive(uncharged, self.cost), self.cost)
        solver = self.solver(self.limit >= self.cost, self.cost > 0,
                             after.charged < 0, Not(invariant(after, self.limit)))
        self.assertEqual(solver.check(), sat, "negative control must expose the split charge")


if __name__ == "__main__":
    unittest.main()
