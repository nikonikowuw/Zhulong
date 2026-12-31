package storage

import "github.com/nikonikowuw/Zhulong/internal/modules/audit"

type testStorageAuditor struct {
	svc *audit.Service
}

func wrapTestAuditor(svc *audit.Service) SystemEventRecorder {
	if svc == nil {
		return nil
	}
	return testStorageAuditor{svc: svc}
}

func (a testStorageAuditor) Record(entry AuditEntry) {
	a.svc.Record(audit.Entry{
		Username: entry.Username,
		IP:       entry.IP,
		Action:   entry.Action,
		Target:   entry.Target,
		Detail:   entry.Detail,
		Status:   entry.Status,
	})
}

func (a testStorageAuditor) RecordSystem(action, target, detail string, err error) {
	a.svc.RecordSystem(action, target, detail, err)
}
