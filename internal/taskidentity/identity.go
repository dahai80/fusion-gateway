package taskidentity

const (
    Schema = "task.identity.v1"
    SettlementSchema = "usage.settlement.v1"
)

type Identity struct {
    Schema         string `json:"schema,omitempty"`
    OrganizationID string `json:"organization_id,omitempty"`
    TaskID         string `json:"task_id,omitempty"`
    WorkItemID     string `json:"work_item_id"`
    WorkspaceID    string `json:"workspace_id,omitempty"`
    ProjectID      string `json:"project_id,omitempty"`
    AgentID        string `json:"agent_id,omitempty"`
    SessionID      string `json:"session_id,omitempty"`
    AttemptID      string `json:"attempt_id,omitempty"`
    IdempotencyKey string `json:"idempotency_key,omitempty"`
    RequestID      string `json:"request_id,omitempty"`
    TraceID        string `json:"trace_id,omitempty"`
    Arm            string `json:"arm,omitempty"`
}
