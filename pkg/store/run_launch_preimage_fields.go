package store

// runFieldPhase classifies a store.Run field by who writes it (ADR-181 D3).
type runFieldPhase uint8

const (
	// launchField is the immutable launch projection: the preimage sets it,
	// and no writer changes it after the birth. The engine's post-birth stamp
	// compares these fields only (P5).
	launchField runFieldPhase = iota + 1
	// executionField may change after the birth: the granular writers of
	// phase 3, the engine and the transitions write it. A preimage may carry
	// its birth value.
	executionField
	// mintedField is the store's: it mints the value at the insert, and a
	// launch leaves it zero (FreezeRunLaunch refuses it set).
	mintedField
	// splitField mixes phases: each of its sub-fields is classified.
	splitField
)

// runFieldPhases classifies every store.Run field, keyed by its Go name, and
// the sub-fields of a split field, keyed "Field.SubField".
// TestEveryRunFieldIsClassified holds it to the type both ways: a field
// added to Run, or to a split field, fails until it is classified here.
var runFieldPhases = map[string]runFieldPhase{
	// The store mints the birth identity, the epoch, the binding, the version
	// and the instants of the birth.
	"BirthID":             mintedField,
	"ExecutionEpoch":      mintedField,
	"FormatVersion":       mintedField,
	"DataProtocol":        mintedField,
	"CASVersion":          mintedField,
	"SchemaVersion":       mintedField,
	"CreatedAt":           mintedField,
	"UpdatedAt":           mintedField,
	"QueuedAt":            mintedField,
	"SubmissionAttemptAt": mintedField,

	// The launch: who, what and where, decided once.
	"ID":                     launchField,
	"ParentRunID":            launchField,
	"ParentNodeID":           launchField,
	"ShardIndex":             launchField,
	"ShardCount":             launchField,
	"ShardLabel":             launchField,
	"WarmHold":               executionField,
	"WorkflowName":           launchField,
	"PublicContract":         launchField,
	"FilePath":               launchField,
	"BotOrigin":              launchField,
	"Delegation":             launchField,
	"Preset":                 launchField,
	"ExtraSkills":            launchField,
	"PermissionOverride":     launchField,
	"CodemodeOverride":       launchField,
	"CodemodeBoundsOverride": launchField,
	"SandboxOverride":        launchField,
	"BranchName":             launchField,
	"LaunchModelOverrides":   launchField,
	"Fallback":               launchField,
	"RetryPolicy":            launchField,
	"LLMRoutePolicy":         launchField,
	"PoolAttachment":         launchField,
	"PinnedProviders":        launchField,
	"BundleHash":             launchField,
	"BundlePath":             launchField,
	"BundleName":             launchField,
	"BundleVersion":          launchField,
	"BundleWorkflow":         launchField,
	"BundleDisplayName":      launchField,
	"Inputs":                 launchField,
	"RoutingPolicy":          launchField,
	"RepoURL":                launchField,
	"RepoSHA":                launchField,
	"Trust":                  launchField,
	"RepoSHAExpected":        launchField,
	"ForkAuthorSubject":      launchField,
	"GitPush":                launchField,
	"CloneForgeProvider":     launchField,
	"ProjectPath":            launchField,
	"BotID":                  launchField,
	"BotSourceTenant":        launchField,
	"BotSourceTier":          launchField,
	"KeyOverrides":           launchField,
	"SecretOverrides":        launchField,
	"TenantID":               launchField,
	"OwnerID":                launchField,
	"RunnerPool":             launchField,
	"LaunchEnv":              launchField,
	"IterionVersion":         launchField,
	"ForkedFrom":             launchField,
	"ForkAnchor":             launchField,
	"SourceHash":             launchField,
	"ForkSuppliedInputs":     launchField,
	"Source":                 launchField,
	"CallbackURL":            launchField,
	"CallbackToken":          launchField,
	"CallbackAnswerNode":     launchField,

	// The execution context: the workspace is reconciled after the birth
	// (phase 3), the rest is the launch's.
	"ExecutionContext":                splitField,
	"ExecutionContext.Version":        launchField,
	"ExecutionContext.Policy":         launchField,
	"ExecutionContext.RunStore":       launchField,
	"ExecutionContext.BusinessStores": launchField,
	"ExecutionContext.Workspace":      executionField,
	"ExecutionContext.Workflow":       launchField,
	"ExecutionContext.Lineage":        launchField,
	"ExecutionContext.LaunchSurface":  launchField,

	// The effective budget: each start and resume writes the caps it
	// enforces (SetRunBudgetSnapshot), which a pod's ceiling clamps; the
	// warning threshold no ceiling touches is the launch's. The caps the
	// birth granted stay apart, the bound a start's caps are judged by.
	"Budget":                     splitField,
	"Budget.MaxCostUSD":          executionField,
	"Budget.MaxTokens":           executionField,
	"Budget.WarnTokens":          launchField,
	"Budget.MaxIterations":       executionField,
	"Budget.MaxDuration":         executionField,
	"Budget.MaxParallelBranches": executionField,
	"BirthBudget":                launchField,

	// Everything a writer after the birth may change.
	"InitialUsageReservations":      executionField,
	"UsageSessionMarks":             executionField,
	"Admission":                     executionField,
	"Name":                          executionField,
	"CredFingerprints":              executionField,
	"CapacitySubjects":              executionField,
	"CapacityStampedFor":            executionField,
	"CredentialTiers":               executionField,
	"SkippedCredReopensAt":          executionField,
	"LLMIdleSince":                  executionField,
	"CredAdmissionPending":          executionField,
	"SubbotChildren":                executionField,
	"AwaitAnswersWaits":             executionField,
	"Attempts":                      executionField,
	"WorkflowHash":                  executionField,
	"ArtifactCompatibilityRevision": executionField,
	"WorkflowSource":                executionField,
	"WorkflowSources":               executionField,
	"SourceOmitted":                 executionField,
	"PermissionMode":                executionField,
	"CodemodeQuotaClaimedAt":        executionField,
	"ResumePauseHandoff":            executionField,
	"SandboxDefaultImage":           executionField,
	"SandboxHostState":              executionField,
	"MergeInto":                     executionField,
	"MergeStrategy":                 executionField,
	"AutoMerge":                     executionField,
	"ModelOverrides":                executionField,
	"NodesServed":                   executionField,
	"BudgetOverrides":               executionField,
	"LoopOverrides":                 executionField,
	"BudgetRaises":                  executionField,
	"PermissionGrants":              executionField,
	"SpentToolApprovals":            executionField,
	"ToolApprovalClaim":             executionField,
	"UnresolvedToolApproval":        executionField,
	"RetryState":                    executionField,
	"RunPolicy":                     launchField,
	"OutputCorrections":             executionField,
	"OutputCorrectionHistory":       executionField,
	"WatcherCursors":                executionField,
	"DeletedAt":                     executionField,
	"Status":                        executionField,
	"FinishedAt":                    executionField,
	"Error":                         executionField,
	"FailureCode":                   executionField,
	"PreEngineRefusal":              executionField,
	"EndReason":                     executionField,
	"Checkpoint":                    executionField,
	"ArtifactIndex":                 executionField,
	"ResumeRequiresExplicit":        executionField,
	"WorkDir":                       executionField,
	"Worktree":                      executionField,
	"WorktreeReclaimed":             executionField,
	"LastRewindAt":                  executionField,
	"RepoRoot":                      executionField,
	"BaseCommit":                    executionField,
	"FinalCommit":                   executionField,
	"FinalBranch":                   executionField,
	"FinalBranchError":              executionField,
	"OutcomeSeq":                    executionField,
	"ContinuationState":             executionField,
	"ContinuationUntil":             executionField,
	"MergedInto":                    executionField,
	"MergeStatus":                   executionField,
	"MergeClaimedAt":                executionField,
	"MergedCommit":                  executionField,
	"PendingMergeMessage":           executionField,
	"PendingMergeInto":              executionField,
	"FrozenProgram":                 executionField,
	"StartedAt":                     executionField,
	"RunnerID":                      executionField,
	"QueueMsgID":                    executionField,
	"ContentBoundary":               executionField,
	"Attachments":                   executionField,
	"RunnerVersion":                 executionField,
	"WatchedIssueIDs":               executionField,
}
