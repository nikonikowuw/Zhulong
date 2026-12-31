package storage

import "context"

// AuditStatusSuccess matches audit.StatusSuccess without importing internal/audit.
const AuditStatusSuccess = "success"

// UsernameAnonymous matches audit.UsernameAnonymous without importing internal/audit.
const UsernameAnonymous = "anonymous"

// AuditEntry is the narrow event payload storage emits to its SystemEventRecorder.
type AuditEntry struct {
	Username string
	IP       string
	Action   string
	Target   string
	Detail   string
	Status   string
}

// SystemEventRecorder decouples storage from internal/modules/audit (directory-structure rule 8).
type SystemEventRecorder interface {
	Record(entry AuditEntry)
	RecordSystem(action, target, detail string, err error)
}

// ActorExtractor reads (username, ok) from the request context without importing internal/audit.
type ActorExtractor func(ctx context.Context) (string, bool)
