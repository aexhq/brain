package session

import (
	"context"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	core "github.com/aexhq/brain/services/brain/api"
	"github.com/anishathalye/porcupine"
)

type admissionCall struct {
	close bool
	text  string
}

type admissionReply struct {
	receipt   string
	code      string
	uncertain bool
}

type admissionState struct {
	closed        bool
	text, receipt string
}

// One key, one available queue slot, and a blocked earlier turn. Acceptance
// precedes duplicate/conflict replies; close forbids new inputs, not receipt
// recovery. Pending calls may have taken effect or may be omitted.
func admissionModel(history []porcupine.Operation) porcupine.Model {
	receipts := map[string]bool{"unobserved-receipt": true}
	for _, op := range history {
		if receipt := op.Output.(admissionReply).receipt; receipt != "" {
			receipts[receipt] = true
		}
	}
	model := porcupine.NondeterministicModel{
		Init:  func() []any { return []any{admissionState{}} },
		Equal: func(a, b any) bool { return a.(admissionState) == b.(admissionState) },
		Step: func(state, input, output any) []any {
			s, in, out := state.(admissionState), input.(admissionCall), output.(admissionReply)
			if out.uncertain {
				next := []any{s}
				if in.close {
					s.closed = true
					return append(next, s)
				}
				if !s.closed && s.receipt == "" {
					for receipt := range receipts {
						next = append(next, admissionState{text: in.text, receipt: receipt})
					}
				}
				return next
			}
			if in.close {
				if out.code != "" || out.receipt != "" {
					return nil
				}
				s.closed = true
				return []any{s}
			}
			if s.receipt != "" && s.text == in.text {
				if out.code == "" && out.receipt == s.receipt {
					return []any{s}
				}
				return nil
			}
			if s.closed || s.receipt != "" {
				if out.code == string(core.Conflict) && out.receipt == "" {
					return []any{s}
				}
				return nil
			}
			if out.code != "" || out.receipt == "" {
				return nil
			}
			return []any{admissionState{text: in.text, receipt: out.receipt}}
		},
	}
	return model.ToModel()
}

func TestAdmissionHistoryOracleRejectsImpossibleHistories(t *testing.T) {
	conflict := admissionReply{code: string(core.Conflict)}
	accepted := admissionReply{receipt: "one"}
	submit := admissionCall{text: "value"}
	closeCall := admissionCall{close: true}
	cases := []struct {
		name    string
		history []porcupine.Operation
		want    porcupine.CheckResult
	}{
		{"two_receipts", []porcupine.Operation{
			{Input: submit, Call: 1, Output: accepted, Return: 4},
			{Input: submit, Call: 2, Output: admissionReply{receipt: "two"}, Return: 3},
		}, porcupine.Illegal},
		{"new_input_after_close", []porcupine.Operation{
			{Input: closeCall, Call: 1, Output: admissionReply{}, Return: 2},
			{Input: submit, Call: 3, Output: accepted, Return: 4},
		}, porcupine.Illegal},
		{"conflict_before_acceptance", []porcupine.Operation{
			{Input: admissionCall{text: "other"}, Call: 1, Output: conflict, Return: 2},
			{Input: submit, Call: 3, Output: accepted, Return: 4},
		}, porcupine.Illegal},
		{"lost_acknowledgement", []porcupine.Operation{
			{Input: submit, Call: 1, Output: admissionReply{uncertain: true}, Return: math.MaxInt64},
			{Input: closeCall, Call: 2, Output: admissionReply{}, Return: 3},
			{Input: submit, Call: 4, Output: accepted, Return: 5},
		}, porcupine.Ok},
		{"omitted_pending_call", []porcupine.Operation{
			{Input: submit, Call: 1, Output: admissionReply{uncertain: true}, Return: math.MaxInt64},
			{Input: admissionCall{text: "other"}, Call: 2, Output: accepted, Return: 3},
		}, porcupine.Ok},
		{"receipt_survives_close", []porcupine.Operation{
			{Input: submit, Call: 1, Output: accepted, Return: 2},
			{Input: closeCall, Call: 3, Output: admissionReply{}, Return: 4},
			{Input: submit, Call: 5, Output: accepted, Return: 6},
		}, porcupine.Ok},
		{"receipt_not_rejected_after_close", []porcupine.Operation{
			{Input: submit, Call: 1, Output: accepted, Return: 2},
			{Input: closeCall, Call: 3, Output: admissionReply{}, Return: 4},
			{Input: submit, Call: 5, Output: conflict, Return: 6},
		}, porcupine.Illegal},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := porcupine.CheckOperationsTimeout(admissionModel(tc.history), tc.history, time.Second); got != tc.want {
				t.Fatalf("checker returned %s, want %s", got, tc.want)
			}
		})
	}
}

func TestConcurrentAdmissionCloseAndLostAcknowledgementHistories(t *testing.T) {
	for round := range 8 {
		t.Run(fmt.Sprint(round), func(t *testing.T) {
			e, factory, grant := setup(t)
			s := create(t, e, grant)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if _, err := e.Submit(ctx, grant, s.ID, core.Input{Type: "user.message", Text: "block"}); err != nil {
				t.Fatal(err)
			}
			select {
			case <-factory.started:
			case <-ctx.Done():
				t.Fatal("blocking turn did not start")
			}

			var clock atomic.Int64
			record := func(client int, in admissionCall) porcupine.Operation {
				call := clock.Add(1)
				var out admissionReply
				var err error
				if in.close {
					err = e.CloseSession(ctx, grant, s.ID)
				} else {
					var event core.Event
					event, err = e.Submit(ctx, grant, s.ID, core.Input{Type: "user.message", Text: in.text, Key: "contended"})
					out.receipt = event.ID
				}
				if err != nil {
					out.code = string(core.ErrorCode(err))
				}
				return porcupine.Operation{ClientId: client, Input: in, Call: call, Output: out, Return: clock.Add(1)}
			}
			var history []porcupine.Operation
			if round%2 == 1 {
				unknown := record(0, admissionCall{text: "value-0"})
				if unknown.Output.(admissionReply).code != "" {
					t.Fatal("lost-acknowledgement fixture did not accept the input")
				}
				// Hide the actual reply; the model must explain later observations
				// without assuming that a client timeout rejected the operation.
				unknown.Output = admissionReply{uncertain: true}
				unknown.Return = math.MaxInt64
				history = append(history, unknown)
			}
			for wave := range 2 {
				const clients = 32
				results := make([]porcupine.Operation, clients)
				start := make(chan struct{})
				var wg sync.WaitGroup
				for client := range clients {
					wg.Go(func() {
						<-start
						in := admissionCall{text: fmt.Sprintf("value-%d", client%2)}
						if wave == 1 && client == round {
							in = admissionCall{close: true}
						}
						results[client] = record(1+wave*clients+client, in)
					})
				}
				close(start)
				wg.Wait()
				history = append(history, results...)
			}
			for i := range 2 {
				history = append(history, record(65+i, admissionCall{text: fmt.Sprintf("value-%d", i)}))
			}
			if got := porcupine.CheckOperationsTimeout(admissionModel(history), history, 2*time.Second); got != porcupine.Ok {
				t.Fatalf("non-linearizable or inconclusive history (%s): %+v", got, history)
			}
			waitStatus(t, e, grant, s.ID, "closed")
		})
	}
}
