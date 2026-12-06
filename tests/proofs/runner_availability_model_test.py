"""Exhaustive finite model of acquireRunner's missed-notification repair.

Two resident runners keep their capacity tokens while idle. One requester holds
an active slot and scans A then B. Its peer runs A, completes, runs B, and
completes. This respects the two-active/two-resident bounds. Notifications
correspond to Engine.run clearing executing and notifyRunnerAvailability;
capturing the channel before scanning corresponds to recording watched.

Successful acquisition ends the model. Atomic ownership transfer, mutex/channel
semantics, terminating runner Close, and eventual scheduling of enabled steps
are assumptions. Absence of a stuck terminal state in this finite workload does
not prove Go refinement, arbitrary arrivals, starvation freedom, or crash recovery.
"""

from collections import deque
import unittest


def explore(notify):
    # Requester: scan A, scan B, wait, acquired. Peer: A, idle, B, finished.
    initial = (0, 0, 0, 0)
    queue = deque([(initial, ())])
    visited = {initial}
    stalled = []
    completed = set()
    while queue:
        state, trace = queue.popleft()
        requester, peer, generation, watched = state
        if requester == 3:
            completed.add(state)
            continue
        successors = []
        if peer < 3:
            next_generation = generation + int(peer in (0, 2))
            label = ("peer completes A", "peer starts B", "peer completes B")[peer]
            successors.append(((requester, peer + 1, next_generation, watched), label))
        if requester < 2:
            busy = (requester == 0 and peer == 0) or (requester == 1 and peer == 2)
            next_requester = requester + 1 if busy else 3
            label = f"requester scans {'AB'[requester]}: {'busy' if busy else 'acquired'}"
            successors.append(((next_requester, peer, generation, watched), label))
        elif notify and generation != watched:
            successors.append(((0, peer, generation, generation), "notification triggers rescan"))
        if not successors:
            stalled.append(trace)
        for successor, label in successors:
            if successor not in visited:
                visited.add(successor)
                queue.append((successor, trace + (label,)))
    return stalled, completed


class RunnerAvailabilityModelTests(unittest.TestCase):
    def test_one_scan_can_stall_after_all_peers_finish(self):
        stalled, completed = explore(False)
        self.assertTrue(completed, "negative control must also allow successful executions")
        self.assertIn((
            "requester scans A: busy",
            "peer completes A",
            "peer starts B",
            "requester scans B: busy",
            "peer completes B",
        ), stalled)

    def test_capturing_generation_before_scan_excludes_quiescent_stalls(self):
        stalled, completed = explore(True)
        self.assertTrue(completed, "the model must reach successful acquisitions")
        self.assertEqual(stalled, [])


if __name__ == "__main__":
    unittest.main()
