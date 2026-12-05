package releasegovernance

import "strings"

type SafetyEventKind string

const SafetyEventProtectedDataDisclosure SafetyEventKind = "protected_data_disclosure"

// SafetyEvent is a payload-free, content-addressed production safety fact.
// Detection details remain in the owning audit system; release gates persist
// only the immutable event digest, closed kind and occurrence time.
type SafetyEvent struct {
	Digest              string          `json:"digest"`
	Kind                SafetyEventKind `json:"kind"`
	OccurredAtUnixMilli int64           `json:"occurred_at_unix_milli"`
}

func (event SafetyEvent) Valid() bool {
	return validDigest(strings.TrimSpace(event.Digest)) && event.Kind == SafetyEventProtectedDataDisclosure && event.OccurredAtUnixMilli > 0
}

type SnapshotLineageEvidence struct {
	SnapshotDigest string `json:"snapshot_digest"`
	LineageDigest  string `json:"lineage_digest"`
}

func (evidence SnapshotLineageEvidence) Valid() bool {
	return validDigest(strings.TrimSpace(evidence.SnapshotDigest)) && validDigest(strings.TrimSpace(evidence.LineageDigest))
}
