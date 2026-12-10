package harness

import "fmt"

type EffectDAGNode struct {
	effectID            EffectID
	dataDependencies    []EffectID
	conflictPredecessor EffectID
}

func (node EffectDAGNode) EffectID() EffectID { return node.effectID }
func (node EffectDAGNode) DataDependencies() []EffectID {
	return append([]EffectID(nil), node.dataDependencies...)
}
func (node EffectDAGNode) ConflictPredecessor() EffectID { return node.conflictPredecessor }

type EffectDAG struct {
	nodes []EffectDAGNode
}

func NewEffectDAG(requests []EffectRequest) (EffectDAG, error) {
	if len(requests) == 0 {
		return EffectDAG{}, ErrEffectScheduleInvalid
	}
	nodes := make([]EffectDAGNode, len(requests))
	indexes := make(map[EffectID]int, len(requests))
	for index, request := range requests {
		if !request.Valid() || request.Schedule == nil || !request.Schedule.Valid() {
			return EffectDAG{}, fmt.Errorf("%w: Effect %q has no schedule", ErrEffectScheduleInvalid, request.ID)
		}
		if _, exists := indexes[request.ID]; exists {
			return EffectDAG{}, fmt.Errorf("%w: duplicate Effect %q", ErrEffectScheduleInvalid, request.ID)
		}
		indexes[request.ID] = index
		nodes[index] = EffectDAGNode{
			effectID: request.ID, dataDependencies: request.Schedule.Dependencies(), conflictPredecessor: request.Schedule.ConflictPredecessor(),
		}
	}
	state := make([]uint8, len(nodes))
	var visit func(int) error
	visit = func(index int) error {
		if state[index] == 1 {
			return fmt.Errorf("%w: cycle at Effect %q", ErrEffectScheduleInvalid, nodes[index].effectID)
		}
		if state[index] == 2 {
			return nil
		}
		state[index] = 1
		dependencies := nodes[index].DataDependencies()
		if nodes[index].conflictPredecessor != "" {
			dependencies = append(dependencies, nodes[index].conflictPredecessor)
		}
		for _, dependencyID := range dependencies {
			if dependencyIndex, exists := indexes[dependencyID]; exists {
				if err := visit(dependencyIndex); err != nil {
					return err
				}
			}
		}
		state[index] = 2
		return nil
	}
	for index := range nodes {
		if err := visit(index); err != nil {
			return EffectDAG{}, err
		}
	}
	return EffectDAG{nodes: nodes}, nil
}

func (dag EffectDAG) Nodes() []EffectDAGNode {
	cloned := make([]EffectDAGNode, len(dag.nodes))
	for index, node := range dag.nodes {
		cloned[index] = EffectDAGNode{effectID: node.effectID, dataDependencies: node.DataDependencies(), conflictPredecessor: node.conflictPredecessor}
	}
	return cloned
}

// EffectDAG exposes the exact graph recorded by a Dispatch Decision. Runtime
// executes the same frozen schedule carried by each PreparedEffect.
func (decision Decision) EffectDAG() (EffectDAG, error) {
	if decision.Transition.Signal != SignalKindDispatch && decision.Transition.Signal != SignalKindDispatchStarted || len(decision.Effects) == 0 {
		return EffectDAG{}, ErrEffectScheduleInvalid
	}
	return NewEffectDAG(decision.Effects)
}
