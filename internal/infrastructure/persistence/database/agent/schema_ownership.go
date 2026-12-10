package agent

import "github.com/domainry/domainry-foundation/schemaownership"

const (
	conversationRetention = "conversation deletion, lifecycle retention and subject erasure remove the scoped rows"
	subjectRetention      = "subject erasure removes rows by owner identity; product retention removes the owning aggregate"
)

// SchemaOwnership is the source-owned contract for every physical table
// created by SchemaMigrations. Shared Foundation and product-module tables are
// deliberately excluded because their owning packages publish their own contracts.
func SchemaOwnership() []schemaownership.Table {
	return []schemaownership.Table{
		{
			Name: "_agent_runtime_states", Owner: MigrationOwner, Kind: schemaownership.KindState, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionUserErase, PrimaryKey: []string{"id"},
			BoundedQueryPath: "tenant plus kind/state_key identity; lifecycle scans require tenant and bounded candidate limit",
			DeletionPolicy:   "eligible terminal state is deleted by lifecycle retention and user rows are deleted by subject erasure",
		},
		{
			Name: agentReleaseManifestTable, Owner: MigrationOwner, Kind: schemaownership.KindState, TenantScope: schemaownership.ScopeGlobal,
			RetentionClass: schemaownership.RetentionProduct, PrimaryKey: []string{"id"},
			BoundedQueryPath: "exact release, HarnessSpec or evaluation-report digest; every immutable manifest fact is a physical column",
			DeletionPolicy:   "release evidence is retained while any Run, Effect or evaluation report references the release digest",
		},
		{
			Name: agentReleaseReportTable, Owner: MigrationOwner, Kind: schemaownership.KindRelation, TenantScope: schemaownership.ScopeGlobal,
			RetentionClass: schemaownership.RetentionProduct, PrimaryKey: []string{"id"},
			BoundedQueryPath: "exact report digest reverse lookup to one immutable release digest",
			DeletionPolicy:   "report bindings follow their immutable Release Manifest",
		},
		{
			Name: agentReleaseQualityTable, Owner: MigrationOwner, Kind: schemaownership.KindState, TenantScope: schemaownership.ScopeGlobal,
			RetentionClass: schemaownership.RetentionProduct, PrimaryKey: []string{"id"},
			BoundedQueryPath: "exact release digest or active release join; category pass decisions and report identities are physical columns",
			DeletionPolicy:   "quality attestation follows its immutable Release Manifest and evaluation evidence",
		},
		{
			Name: agentReleaseSafetyEventTable, Owner: MigrationOwner, Kind: schemaownership.KindDependent, TenantScope: schemaownership.ScopeGlobal,
			RetentionClass: schemaownership.RetentionProduct, PrimaryKey: []string{"id"},
			BoundedQueryPath: "release digest plus bounded observation window; payload-free event kind and digest are physical columns",
			DeletionPolicy:   "safety facts follow the immutable release evidence retention boundary",
		},
		{
			Name: agentReleaseControlTable, Owner: MigrationOwner, Kind: schemaownership.KindState, TenantScope: schemaownership.ScopeGlobal,
			RetentionClass: schemaownership.RetentionProduct, PrimaryKey: []string{"id"},
			BoundedQueryPath: "exact release digest admission/activation control row",
			DeletionPolicy:   "release control remains while its immutable manifest is retained",
		},
		{
			Name: agentReleaseIncidentTable, Owner: MigrationOwner, Kind: schemaownership.KindState, TenantScope: schemaownership.ScopeGlobal,
			RetentionClass: schemaownership.RetentionProduct, PrimaryKey: []string{"id"},
			BoundedQueryPath: "exact incident or evidence digest; all release, observation, review, lineage and corpus identities are physical",
			DeletionPolicy:   "incident evidence is retained with the owning release and regression corpus",
		},
		{
			Name: agentReleaseIncidentItemTable, Owner: MigrationOwner, Kind: schemaownership.KindRelation, TenantScope: schemaownership.ScopeGlobal,
			RetentionClass: schemaownership.RetentionProduct, PrimaryKey: []string{"id"},
			BoundedQueryPath: "bounded digest collection for Effect freeze, snapshot invalidation and lineage lookup",
			DeletionPolicy:   "incident item bindings follow incident evidence retention",
		},
		{
			Name: agentReleaseRegressionTable, Owner: MigrationOwner, Kind: schemaownership.KindDependent, TenantScope: schemaownership.ScopeGlobal,
			RetentionClass: schemaownership.RetentionProduct, PrimaryKey: []string{"id"},
			BoundedQueryPath: "exact incident or corpus digest",
			DeletionPolicy:   "reviewed regression evidence follows the release evaluation corpus",
		},
		{
			Name: agentRunSchedulerClockTable, Owner: MigrationOwner, Kind: schemaownership.KindState, TenantScope: schemaownership.ScopeGlobal,
			RetentionClass: schemaownership.RetentionTechnicalTTL, PrimaryKey: []string{"id"},
			BoundedQueryPath: "exact queue_key row lock and monotonic next_sequence CAS; no payload or tenant rows are scanned",
			DeletionPolicy:   "clock rows may be deleted only after the corresponding runtime queue is retired and has no active runs",
		},
		{
			Name: agentRunSchedulerScopeTable, Owner: MigrationOwner, Kind: schemaownership.KindState, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionTechnicalTTL, PrimaryKey: []string{"id"},
			BoundedQueryPath: "exact queue/scope/tenant/subject lookup; one or two scope rows advance per successful claim",
			DeletionPolicy:   "fairness scope rows may be deleted only after the corresponding runtime queue is retired and has no active runs",
		},
		{
			Name: agentTaskReadyQueueTable, Owner: MigrationOwner, Kind: schemaownership.KindState, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionTechnicalTTL, PrimaryKey: []string{"id"},
			BoundedQueryPath: "tenant plus ready_at/created_at/run identity; rows contain no Run payload and are removed atomically when the Task is claimed",
			DeletionPolicy:   "ready rows are deleted on claim or any transition out of pending/retry-scheduled and otherwise follow the owning Task Run",
		},
		{
			Name: agentConversationReadyQueueTable, Owner: MigrationOwner, Kind: schemaownership.KindState, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionTechnicalTTL, PrimaryKey: []string{"id"},
			BoundedQueryPath: "runtime plus ready_at with tenant/owner fairness; exact scope/run identity resolves the fenced Conversation Run",
			DeletionPolicy:   "ready rows are deleted on claim or terminal/waiting transition and otherwise follow the owning Conversation Run",
		},
		{
			Name: agentRunTable, Owner: MigrationOwner, Kind: schemaownership.KindState, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionProduct, PrimaryKey: []string{"id"},
			BoundedQueryPath: "run_kind plus tenant or owner/conversation scope; ready_at/created_at claim candidates use hot physical projections and exact fairness-scope lookups; kernel_retry_at and scheduler ready_at are separate; kernel/spec/handler digests form the indexed active-Runtime deployment gate; parent child-admission revision/count/delegated-cost counters are physical CAS fields",
			DeletionPolicy:   "terminal runs follow product retention; conversation and interactive rows participate in scoped deletion and subject erasure",
		},
		{
			Name: harnessRunJournalTable, Owner: MigrationOwner, Kind: schemaownership.KindDependent, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionProduct, PrimaryKey: []string{"id"},
			BoundedQueryPath: "exact scope/run plus monotonic sequence or commit digest",
			DeletionPolicy:   "journal follows the owning terminal run retention boundary",
		},
		{
			Name: harnessRunEffectTable, Owner: MigrationOwner, Kind: schemaownership.KindDependent, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionProduct, PrimaryKey: []string{"id"},
			BoundedQueryPath: "exact scope/run plus effect or idempotency identity; resource/conflict scheduling and prepared/started/uncertain/settled lifecycle SLI use physical indexed columns",
			DeletionPolicy:   "effect receipts follow the owning terminal run retention boundary",
		},
		{
			Name: harnessRunEffectDependencyTable, Owner: MigrationOwner, Kind: schemaownership.KindRelation, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionProduct, PrimaryKey: []string{"id"},
			BoundedQueryPath: "one scope/run/effect IN query restores the ordered DAG edges for an entire prepared collection",
			DeletionPolicy:   "dependency edges follow the owning terminal run retention boundary",
		},
		{
			Name: harnessRunOutboxTable, Owner: MigrationOwner, Kind: schemaownership.KindDependent, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionTechnicalTTL, PrimaryKey: []string{"id"},
			BoundedQueryPath: "exact scope/message identity; delivery claim uses physical status/next-attempt/lease columns with bounded SKIP LOCKED batches and token-fenced collection settlement",
			DeletionPolicy:   "delivered messages expire by technical TTL; pending/delivering rows remain recoverable and all remaining rows follow parent Run retention",
		},
		{
			Name: harnessChildResultTable, Owner: MigrationOwner, Kind: schemaownership.KindRelation, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionProduct, PrimaryKey: []string{"id"},
			BoundedQueryPath: "physical parent identity/monotonic parent row plus delivery status/settled cursor; supervision limits and each child delegated-cost allocation are physical; child and parent Effect identities are unique",
			DeletionPolicy:   "child result delivery evidence follows the retained parent/child Run relation",
		},
		{
			Name: harnessChildControlTable, Owner: MigrationOwner, Kind: schemaownership.KindRelation, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionProduct, PrimaryKey: []string{"id"},
			BoundedQueryPath: "pending control delivery index or exact parent revision/child identity; cause, status, attempts and settlement are physical fields",
			DeletionPolicy:   "child control evidence follows the retained parent/child Run relation",
		},
		{
			Name: agentTaskToolCallTable, Owner: MigrationOwner, Kind: schemaownership.KindDependent, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionProduct, PrimaryKey: []string{"id"},
			BoundedQueryPath: "exact Task scope/run/call identity; attempt budget and read-model loads use bounded indexed sets",
			DeletionPolicy:   "Task Tool receipts follow the owning terminal Task Run retention boundary",
		},
		{
			Name: agentTaskOperatorActionTable, Owner: MigrationOwner, Kind: schemaownership.KindDependent, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionProduct, PrimaryKey: []string{"id"},
			BoundedQueryPath: "exact Task scope/run action revision, audit reference or operation idempotency identity",
			DeletionPolicy:   "Task operator action evidence follows the owning terminal Task Run retention boundary",
		},
		{
			Name: agentTaskMemoryReceiptTable, Owner: MigrationOwner, Kind: schemaownership.KindDependent, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionProduct, PrimaryKey: []string{"id"},
			BoundedQueryPath: "exact Task scope/run/attempt candidate identity; read models use bounded indexed Run sets",
			DeletionPolicy:   "Task Memory candidate receipts follow the owning terminal Task Run retention boundary",
		},
		{
			Name: agentConversationMemoryAdoptionTable, Owner: MigrationOwner, Kind: schemaownership.KindDependent, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionProduct, PrimaryKey: []string{"id"},
			BoundedQueryPath: "exact Conversation scope/run/model Effect/attempt and frozen Memory identity; monitoring uses bounded settled Effect aggregates",
			DeletionPolicy:   "Conversation Memory adoption receipts follow the owning terminal Run and Model Effect retention boundary",
		},
		{
			Name: "_agent_conversations", Owner: MigrationOwner, Kind: schemaownership.KindEntity, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionUserErase, PrimaryKey: []string{"id"}, EntityIDColumn: "conversation_id", EntityIDPrefix: "conv", BusinessKey: []string{"conversation_id"},
			BoundedQueryPath: "owner identity plus conversation/client identity; owner list uses updated cursor and enforced limit",
			DeletionPolicy:   conversationRetention,
		},
		{
			Name: conversationItemTable, Owner: MigrationOwner, Kind: schemaownership.KindDependent, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionUserErase, PrimaryKey: []string{"id"},
			BoundedQueryPath: "owner/conversation plus typed sequence, run or subject indexes",
			DeletionPolicy:   conversationRetention,
		},
		{
			Name: "_agent_user_memories", Owner: MigrationOwner, Kind: schemaownership.KindState, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionUserErase, PrimaryKey: []string{"id"},
			BoundedQueryPath: "owner plus memory identity; owner-scoped listing",
			DeletionPolicy:   "explicit memory deletion and subject erasure remove the owner-scoped row",
		},
		{
			Name: conversationRunStepTable, Owner: MigrationOwner, Kind: schemaownership.KindDependent, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionUserErase, PrimaryKey: []string{"id"},
			BoundedQueryPath: "owner/conversation/run plus ordered step identity; hot results only",
			DeletionPolicy:   conversationRetention,
		},
		{
			Name: conversationStepInputTable, Owner: MigrationOwner, Kind: schemaownership.KindDependent, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionUserErase, PrimaryKey: []string{"id"},
			BoundedQueryPath: "owner/conversation/run plus immutable step request or source-only projection",
			DeletionPolicy:   conversationRetention,
		},
		{
			Name: conversationToolCatalogTable, Owner: MigrationOwner, Kind: schemaownership.KindDependent, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionUserErase, PrimaryKey: []string{"id"},
			BoundedQueryPath: "owner/conversation plus exact SHA-256 catalog identity",
			DeletionPolicy:   conversationRetention,
		},
		{
			Name: conversationToolCallTable, Owner: MigrationOwner, Kind: schemaownership.KindDependent, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionUserErase, PrimaryKey: []string{"id"},
			BoundedQueryPath: "owner/conversation/run plus ordered step/call receipt identity",
			DeletionPolicy:   conversationRetention,
		},
		{
			Name: conversationStepSourceTable, Owner: MigrationOwner, Kind: schemaownership.KindRelation, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionUserErase, PrimaryKey: []string{"id"},
			BoundedQueryPath: "owner/conversation/run/step plus source ordinal; at most 64 edges per step or 256 for initial input",
			DeletionPolicy:   conversationRetention,
		},
		{
			Name: conversationContextFragmentTable, Owner: MigrationOwner, Kind: schemaownership.KindDependent, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionUserErase, PrimaryKey: []string{"id"},
			BoundedQueryPath: "exact owner/conversation/run/input revision; source, scope and expiry indexes support revocation and recovery",
			DeletionPolicy:   conversationRetention,
		},
		{
			Name: conversationContextParentTable, Owner: MigrationOwner, Kind: schemaownership.KindRelation, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionUserErase, PrimaryKey: []string{"id"},
			BoundedQueryPath: "exact owner/conversation/run/input fragment or reverse parent identity",
			DeletionPolicy:   conversationRetention,
		},
		{
			Name: "_agent_conversation_interactions", Owner: MigrationOwner, Kind: schemaownership.KindState, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionTechnicalTTL, PrimaryKey: []string{"id"},
			BoundedQueryPath: "owner/conversation/run identity or runtime/status/expiry worker index",
			DeletionPolicy:   "expiry processing closes pending interactions; conversation deletion and subject erasure remove retained rows",
		},
		{
			Name: conversationTaskTable, Owner: MigrationOwner, Kind: schemaownership.KindState, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionProduct, PrimaryKey: []string{"id"},
			BoundedQueryPath: "record kind plus owner/task identity; runtime status claim indexes and cursor limits",
			DeletionPolicy:   "task and follow-up rows follow owning conversation/product retention and subject erasure",
		},
		{
			Name: conversationPeerLinkTable, Owner: MigrationOwner, Kind: schemaownership.KindRelation, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionUserErase, PrimaryKey: []string{"id"},
			BoundedQueryPath: "link kind plus owner/link/peer identity; typed collaboration indexes and enforced list limits",
			DeletionPolicy:   "participant and grant revocation delete typed rows; conversation deletion and subject erasure remove dependent links",
		},
		{
			Name: conversationAgentMessageTable, Owner: MigrationOwner, Kind: schemaownership.KindDependent, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionUserErase, PrimaryKey: []string{"id"},
			BoundedQueryPath: "physical owner/delegation/message identity plus delivery, question-match, disagreement and consumed-run indexes; content-only JSON is never a claim/CAS predicate",
			DeletionPolicy:   subjectRetention,
		},
		{
			Name: conversationDelegationSubjectTable, Owner: MigrationOwner, Kind: schemaownership.KindRelation, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionUserErase, PrimaryKey: []string{"id"},
			BoundedQueryPath: "source or execution owner plus delegation identity; execution-owner cursor is limited",
			DeletionPolicy:   "subject erasure removes rows matching either source or execution owner",
		},
		{
			Name: conversationSourceReleaseTable, Owner: MigrationOwner, Kind: schemaownership.KindDependent, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionUserErase, PrimaryKey: []string{"id"},
			BoundedQueryPath: "owner/delegation/conversation/run boundary or producer/delegation index with enforced limits",
			DeletionPolicy:   "release revocation, conversation cleanup and subject erasure remove source records",
		},
		{
			Name: conversationContractPublicationTable, Owner: MigrationOwner, Kind: schemaownership.KindDependent, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionUserErase, PrimaryKey: []string{"id"},
			BoundedQueryPath: "owner/delegation identity ordered by immutable revision",
			DeletionPolicy:   subjectRetention,
		},
		{
			Name: conversationWorkBudgetTable, Owner: MigrationOwner, Kind: schemaownership.KindState, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionProduct, PrimaryKey: []string{"id"},
			BoundedQueryPath: "exact runtime/tenant/root-conversation identity; budget, aggregate usage, delegation count and revision are physical CAS fields",
			DeletionPolicy:   "root conversation deletion, lifecycle retention and root-subject erasure remove the budget header and child ledgers",
		},
		{
			Name: conversationWorkReservationTable, Owner: MigrationOwner, Kind: schemaownership.KindState, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionTechnicalTTL, PrimaryKey: []string{"id"},
			BoundedQueryPath: "exact root work ledger; active reservations and owning Run fences are read as one bounded set",
			DeletionPolicy:   "settlement removes the reservation; abandoned Run recovery and root ledger deletion remove remaining rows",
		},
		{
			Name: conversationWorkAllocationTable, Owner: MigrationOwner, Kind: schemaownership.KindDependent, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionProduct, PrimaryKey: []string{"id"},
			BoundedQueryPath: "exact root work ledger and delegation identity; usage counters are physical",
			DeletionPolicy:   "allocation follows the retained root work ledger",
		},
		{
			Name: conversationWorkToolFingerprintTable, Owner: MigrationOwner, Kind: schemaownership.KindDependent, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionProduct, PrimaryKey: []string{"id"},
			BoundedQueryPath: "exact root work ledger, delegation and fingerprint identity; fingerprints are loaded and replaced as one set",
			DeletionPolicy:   "fingerprint counts follow the retained delegation allocation",
		},
		{
			Name: conversationForkTable, Owner: MigrationOwner, Kind: schemaownership.KindRelation, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionUserErase, PrimaryKey: []string{"id"},
			BoundedQueryPath: "exact owner/forked-conversation identity",
			DeletionPolicy:   "fork provenance follows conversation deletion and subject erasure",
		},
		{
			Name: conversationCapabilityFeedbackTable, Owner: MigrationOwner, Kind: schemaownership.KindDependent, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionUserErase, PrimaryKey: []string{"id"},
			BoundedQueryPath: "owner plus feedback or client identity",
			DeletionPolicy:   "feedback follows the submitting subject and product retention policy",
		},
		{
			Name: conversationImprovementCandidateTable, Owner: MigrationOwner, Kind: schemaownership.KindDependent, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionUserErase, PrimaryKey: []string{"id"},
			BoundedQueryPath: "owner plus candidate/client or kind/target/version identity; list is limited",
			DeletionPolicy:   "candidate history follows the submitting subject and product retention policy",
		},
		{
			Name: conversationCapabilityConfigTable, Owner: MigrationOwner, Kind: schemaownership.KindState, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionProduct, PrimaryKey: []string{"id"},
			BoundedQueryPath: "owner plus kind/target identity or owner/kind ordered listing",
			DeletionPolicy:   "current capability configuration follows its owner and target lifecycle",
		},
		{
			Name: conversationMemoryChangeTable, Owner: MigrationOwner, Kind: schemaownership.KindDependent, TenantScope: schemaownership.ScopeTenant,
			RetentionClass: schemaownership.RetentionUserErase, PrimaryKey: []string{"id"},
			BoundedQueryPath: "owner/memory identity ordered by immutable revision",
			DeletionPolicy:   "memory history is removed with explicit memory deletion or subject erasure",
		},
		{
			Name: "_agent_artifacts", Owner: MigrationOwner, Kind: schemaownership.KindEntity, TenantScope: schemaownership.ScopeExplicitMixed,
			RetentionClass: schemaownership.RetentionUserErase, PrimaryKey: []string{"id"}, EntityIDColumn: "artifact_id", EntityIDPrefix: "agart", BusinessKey: []string{"artifact_id"},
			BoundedQueryPath: "owner plus artifact identity or bounded owner creation cursor",
			DeletionPolicy:   "explicit artifact deletion, conversation lifecycle and subject erasure remove the artifact head",
		},
		{
			Name: "_agent_artifact_versions", Owner: MigrationOwner, Kind: schemaownership.KindDependent, TenantScope: schemaownership.ScopeExplicitMixed,
			RetentionClass: schemaownership.RetentionUserErase, PrimaryKey: []string{"id"},
			BoundedQueryPath: "owner/artifact identity plus bounded descending immutable version history",
			DeletionPolicy:   "artifact deletion and subject erasure remove immutable versions",
		},
		{
			Name: "_agent_artifact_mutations", Owner: MigrationOwner, Kind: schemaownership.KindIdempotency, TenantScope: schemaownership.ScopeExplicitMixed,
			RetentionClass: schemaownership.RetentionUserErase, PrimaryKey: []string{"id"},
			BoundedQueryPath: "owner plus exact idempotency client digest",
			DeletionPolicy:   "artifact retention and subject erasure remove mutation receipts",
		},
	}
}

func OwnedTables() []string { return schemaownership.Names(SchemaOwnership()) }
