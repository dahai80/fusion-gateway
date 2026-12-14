package router

// Guard-block gate (gateway#833): the #821 escalation channel must never
// steer a guard-blocked task onto a higher-capability cloud model — a
// security/permission interception (fusion-guard deny, HIGH_RISK
// confirm-deny) must not be bypassable by reporting consecutive failures.
//
// Provenance contract: the gateway has no fusion-guard UDS client (none
// exists in this repo; see fusion-guard#7 for the reserved IPC point), so
// block provenance is declared by the trusted caller in the
// X-Fusion-Escalation header:
//   - last_error_class: "security" | "operational" (absent = unproven)
//   - last_error_code: known guard/security codes count as security even
//     without the class declaration.
// Fail closed: only an explicit "operational" class clears the gate;
// "security", unproven, or unknown provenance is treated as
// security-classified (no escalation). Re-authorized (approved) retries
// proceed on the caller side with the escalation report withdrawn.

import (
    "strings"
)

// securityErrorCodes (#833): guard/security interception error codes that
// mark a failure non-escalatable regardless of the class declaration.
// "guard_" is also matched as a prefix (guard_deny, guard_blocked, ...).
var securityErrorCodes = map[string]bool{
    "guard_deny":             true,
    "guard_blocked":          true,
    "high_risk_confirm_deny": true,
    "permission_denied":      true,
    "policy_denied":          true,
    "sensitive_data_blocked": true,
}

// escalationGuardBlocked (#833): report whether the reported failure is
// security-classified (or of unproven provenance — fail closed) and must
// not escalate. Returns the receipt reason when blocked.
func escalationGuardBlocked(lastErrCode, lastErrClass string) (bool, string) {
    code := strings.ToLower(strings.TrimSpace(lastErrCode))
    if code != "" && (securityErrorCodes[code] || strings.HasPrefix(code, "guard_")) {
        // Known security/permission interception codes are hard-blocked —
        // a later "operational" class declaration cannot whitewash them.
        return true, "escalation_guard_blocked"
    }
    switch strings.ToLower(strings.TrimSpace(lastErrClass)) {
    case "operational":
        // Caller explicitly asserts the failure was operational infra
        // failure, not a guard interception.
        return false, ""
    case "security":
        return true, "escalation_guard_blocked"
    }
    // No class (or unknown class): provenance undeterminable — fail closed.
    return true, "escalation_guard_unproven"
}
