package record

import (
	"strings"
	"time"

	"github.com/nikonikowuw/Zhulong/internal/platform/httputil"
)

// ListRecognitionsQuery defines query parameters for listing recognitions.
type ListRecognitionsQuery struct {
	httputil.PaginationQuery
	CameraID string `form:"cameraId"`
	// PersonID 按内部 persons.id 过滤；personExternalId 按对外业务键快照过滤。
	// 对接业务系统时用后者，界面上按人员档案点进去时用前者。
	PersonID         string `form:"personId"`
	PersonExternalID string `form:"personExternalId"`
	// Search 按姓名或工号模糊过滤识别记录的人员快照。界面上用户只知道姓名和
	// 工号，内部 persons.id 不应成为唯一的检索入口。
	Search  string `form:"search"`
	Matched *bool  `form:"matched"`
	// Dedup 为 true 时把当前筛选结果按同相机同人员折叠为一条，只影响展示。
	Dedup     bool   `form:"dedup"`
	StartTime string `form:"startTime"`
	EndTime   string `form:"endTime"`
}

// ToFilter converts query parameters into a validated RecognitionFilter.
func (q *ListRecognitionsQuery) ToFilter() (RecognitionFilter, error) {
	window := q.Normalize()
	start, err := parseTime(q.StartTime, "startTime")
	if err != nil {
		return RecognitionFilter{}, err
	}
	end, err := parseTime(q.EndTime, "endTime")
	if err != nil {
		return RecognitionFilter{}, err
	}
	return RecognitionFilter{
		CameraID:         q.CameraID,
		PersonID:         q.PersonID,
		PersonExternalID: q.PersonExternalID,
		Search:           strings.TrimSpace(q.Search),
		Matched:          q.Matched,
		Dedup:            q.Dedup,
		StartTime:        start,
		EndTime:          end,
		Window:           window,
	}, nil
}

// ListAlarmsQuery defines query parameters for listing alarms.
type ListAlarmsQuery struct {
	httputil.PaginationQuery
	CameraID  string `form:"cameraId"`
	AlarmType string `form:"alarmType"`
	StartTime string `form:"startTime"`
	EndTime   string `form:"endTime"`
}

// ToFilter converts query parameters into a validated AlarmFilter.
func (q *ListAlarmsQuery) ToFilter() (AlarmFilter, error) {
	window := q.Normalize()
	start, err := parseTime(q.StartTime, "startTime")
	if err != nil {
		return AlarmFilter{}, err
	}
	end, err := parseTime(q.EndTime, "endTime")
	if err != nil {
		return AlarmFilter{}, err
	}
	return AlarmFilter{
		CameraID:  q.CameraID,
		AlarmType: q.AlarmType,
		StartTime: start,
		EndTime:   end,
		Window:    window,
	}, nil
}

// ListCapturesQuery defines query parameters for listing captures.
type ListCapturesQuery struct {
	httputil.PaginationQuery
	CameraID   string `form:"cameraId"`
	TargetType string `form:"targetType"`
	StartTime  string `form:"startTime"`
	EndTime    string `form:"endTime"`
}

// ToFilter converts query parameters into a validated CaptureFilter.
func (q *ListCapturesQuery) ToFilter() (CaptureFilter, error) {
	window := q.Normalize()
	start, err := parseTime(q.StartTime, "startTime")
	if err != nil {
		return CaptureFilter{}, err
	}
	end, err := parseTime(q.EndTime, "endTime")
	if err != nil {
		return CaptureFilter{}, err
	}
	return CaptureFilter{
		CameraID:   q.CameraID,
		TargetType: q.TargetType,
		StartTime:  start,
		EndTime:    end,
		Window:     window,
	}, nil
}

func parseTime(raw, fieldName string) (*time.Time, error) {
	if raw == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return nil, httputil.NewValidationError("Validation failed", []httputil.FieldDetail{
			{Field: fieldName, Code: "INVALID_TIME_FORMAT", Message: fieldName + " must be in RFC3339 format"},
		})
	}
	utc := t.UTC()
	return &utc, nil
}
