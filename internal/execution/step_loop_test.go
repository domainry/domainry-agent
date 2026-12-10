package execution

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

func TestStepLoopOwnsIterationOrderAndCompletion(t *testing.T) {
	loop, err := NewStepLoop(5)
	if err != nil {
		t.Fatal(err)
	}
	var visited []int
	completed, err := loop.Run(t.Context(), func(_ context.Context, number int) (bool, error) {
		visited = append(visited, number)
		return number == 2, nil
	})
	if err != nil || !completed || !reflect.DeepEqual(visited, []int{0, 1, 2}) {
		t.Fatalf("completed=%v visited=%v err=%v", completed, visited, err)
	}
}

func TestStepLoopReportsExhaustionWithoutInventingProductFailure(t *testing.T) {
	loop, err := NewStepLoop(2)
	if err != nil {
		t.Fatal(err)
	}
	visited := 0
	completed, err := loop.Run(t.Context(), func(context.Context, int) (bool, error) {
		visited++
		return false, nil
	})
	if err != nil || completed || visited != 2 {
		t.Fatalf("completed=%v visited=%d err=%v", completed, visited, err)
	}
}

func TestStepLoopStopsBeforeCallbackWhenContextIsCanceled(t *testing.T) {
	loop, err := NewStepLoop(2)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	called := false
	completed, err := loop.Run(ctx, func(context.Context, int) (bool, error) {
		called = true
		return false, nil
	})
	if completed || called || !errors.Is(err, context.Canceled) {
		t.Fatalf("completed=%v called=%v err=%v", completed, called, err)
	}
}

func TestStepLoopRejectsInvalidConstructionAndCallback(t *testing.T) {
	if _, err := NewStepLoop(0); !errors.Is(err, ErrStepLoopInvalid) {
		t.Fatal(err)
	}
	loop, err := NewStepLoop(1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = loop.Run(t.Context(), nil); !errors.Is(err, ErrStepLoopInvalid) {
		t.Fatal(err)
	}
}
