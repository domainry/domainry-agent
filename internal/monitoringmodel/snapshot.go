// Package monitoringmodel contains the low-cardinality operational facts
// shared by Agent's source owners and its Monitoring Provider. It deliberately
// contains no identifiers, payloads, prompts, tool arguments or error text.
package monitoringmodel

import "time"

const CompletionWindow = 5 * time.Minute

type PersistenceSnapshot struct {
	ObservedAt time.Time
	Window     time.Duration

	QueueDepth           int
	OldestQueuedAge      time.Duration
	ArrivalRate          float64
	CompletionRate       float64
	WaitingByReason      map[string]int
	LiveRunning          int
	PeakWorkspaceQueue   int
	PeakWorkspaceRunning int

	WorkspaceQueueLimit   int
	WorkspaceRunningLimit int
	CapacityConfigured    bool

	ModelBudgetConfigured bool
	ModelBudgetKnown      bool
	ModelBudgetCurrent    float64
	ModelBudgetLimit      float64

	CompletionTotal int
	CompletionGood  int
	CompletionBad   int
}

type RuntimeSnapshot struct {
	WorkerSlots     int
	WorkerRunning   bool
	ModelConfigured bool
	ModelReady      bool
	ToolsConfigured bool
	ToolsReady      bool
}

func MergeRuntime(snapshots ...RuntimeSnapshot) RuntimeSnapshot {
	var out RuntimeSnapshot
	for _, snapshot := range snapshots {
		out.WorkerSlots += snapshot.WorkerSlots
		out.WorkerRunning = out.WorkerRunning || snapshot.WorkerRunning
		out.ModelConfigured = out.ModelConfigured || snapshot.ModelConfigured
		out.ModelReady = out.ModelReady || snapshot.ModelReady
		out.ToolsConfigured = out.ToolsConfigured || snapshot.ToolsConfigured
		out.ToolsReady = out.ToolsReady || snapshot.ToolsReady
	}
	return out
}
