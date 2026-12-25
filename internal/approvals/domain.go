package approvals

import "time"

const (
	StatusPending   = "PENDING"
	StatusApproved  = "APPROVED"
	StatusRejected  = "REJECTED"
	DecisionApprove = "APPROVE"
	DecisionReject  = "REJECT"
)

type Policy struct {
	ID           int64
	Name, Module string
	CompanyID    *int64
	MinAmount    float64
	MaxAmount    *float64
	Active       bool
	// AllowRequester lets whoever asks for the approval also give it.
	AllowRequester bool
	Steps          []PolicyStep
}

type PolicyStep struct {
	ID, PolicyID                   int64
	Order                          int
	Name                           string
	ApproverUserID, ApproverRoleID *int64
	ApproverManager                bool
	RequiredApprovals              int
	EscalationHours                *int
}

type Submission struct {
	Module                  string
	DocumentID, RequesterID int64
	CompanyID               *int64
	Amount                  float64
	ManagerID               int64
}

type Request struct {
	ID, PolicyID, DocumentID, RequesterID int64
	Module, Status                        string
	CompanyID                             *int64
	Amount                                float64
	CurrentStep                           int
	SubmittedAt                           time.Time
	// DecidedBy and Note are those of the last decision, for a request that has
	// been decided; Applied says whether its document knows.
	DecidedBy int64
	Note      string
	Applied   bool
	// AskedAgain is when somebody was asked who had been asked before.
	AskedAgain time.Time
}

type Assignment struct {
	ID, RequestID, StepID, ApproverID    int64
	DelegatedFrom                        *int64
	StepOrder                            int
	Status, Module, PolicyName, StepName string
	DocumentID                           int64
	Amount                               float64
	DueAt                                *time.Time
	// Unapplied is the decision this user has taken that did not reach the document.
	Unapplied string
	CreatedAt time.Time
}

type DecisionResult struct {
	Request             Request
	Finalized, Advanced bool
	AssignedTo          []int64
}

type CreatePolicyInput struct {
	Name, Module   string
	CompanyID      *int64
	MinAmount      float64
	MaxAmount      *float64
	CreatedBy      int64
	AllowRequester bool
	Steps          []PolicyStep
}

// PolicyChange is what may change on a policy that has requests; nil keeps it.
type PolicyChange struct {
	PolicyID               int64
	Active, AllowRequester *bool
}

// Person is somebody a policy can name, or a role.
type Person struct {
	ID   int64
	Name string
}

type DelegationInput struct {
	DelegatorID, DelegateID int64
	Module                  string
	StartsAt, EndsAt        time.Time
	CompanyID               int64 // where it is recorded; it holds in all of them
}

// Delegation is somebody else who decides for a while.
type Delegation struct {
	ID     int64
	To     string
	Module string // empty for all
	EndsAt time.Time
}
