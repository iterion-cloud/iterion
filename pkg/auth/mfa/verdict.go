package mfa

// Outcome distinguishes a pending challenge (no credential) from a
// credential that may only access the restricted set of operations.
type Outcome string

const (
	Refused           Outcome = "refused"
	ChallengeRequired Outcome = "challenge"
	StepUpRequired    Outcome = "step_up_required"
	Restricted        Outcome = "restricted"
	Full              Outcome = "full"
)

// Verdict binds a decision to a single consumer. It carries no authority
// when zero. Every accessor of mutable data returns a deep copy.
type Verdict struct {
	account, root string
	generation    int64
	act           Act
	use           Use
	scope         Scope
	category      Category
	restricted    bool
	only          Operation
	assurance     Assurance
	authority     Authority
	action        Action
}

func (v Verdict) ValidFor(accountID, root string, use Use, scope Scope) bool {
	return v.account != "" && v.account == accountID && v.root == root && v.use == use && v.scope == scope
}

// ValidAction additionally binds the exact operation and destination.
// Consumers also check the presenting account, root and generation.
func (v Verdict) ValidAction(a Action) bool {
	return v.account != "" && a.Operation != "" && a.Target != "" &&
		v.scope == a.Scope && v.category == a.Category && v.act == a.Act &&
		v.use == a.Use && v.action.Equal(a)
}

func (v Verdict) Restricted() bool     { return v.account == "" || v.restricted }
func (v Verdict) Assurance() Assurance { return v.assurance.Clone() }
func (v Verdict) Category() Category   { return v.category }

func (v Verdict) ValidGeneration(generation int64) bool {
	return v.account != "" && v.generation == generation
}
func (v Verdict) Act() Act { return v.act }
func (v Verdict) Authority() Authority {
	return Authority{Met: v.authority.Met, Proofs: cloneProofs(v.authority.Proofs)}
}

// Operation classifies the route reached through a restricted bearer.
type Operation string

const (
	ReadOwnProfile  Operation = "read_own_profile"
	ProveHeldFactor Operation = "prove_held_factor"
	EnrollFactor    Operation = "enroll_factor"
	RevokeAccess    Operation = "revoke_access"
	SignOutCurrent  Operation = "sign_out_current"
	RelinkIdentity  Operation = "relink_identity"
)

// Allows applies the restricted allow-list after binding validation. A
// general sign-out that also unlinks a provider is not RevokeAccess.
func (v Verdict) Allows(op Operation) bool {
	if v.account == "" || v.only != "" && v.only != op || op == RelinkIdentity && v.restricted {
		return false
	}
	if !v.restricted {
		return true
	}
	switch op {
	case ReadOwnProfile, ProveHeldFactor, EnrollFactor, RevokeAccess, SignOutCurrent:
		return true
	}
	return false
}

// RemovedIdentity comes from an unauthorized removal's retained record.
// The proof is of this exact issuer and subject, verified at this callback.
type RemovedIdentity struct {
	Provider string
	Subject  string
}

func (v Verdict) AllowsRelink(removed, proved RemovedIdentity, fresh bool) bool {
	return v.account != "" && fresh && removed.Provider != "" && removed.Subject != "" && removed == proved
}
