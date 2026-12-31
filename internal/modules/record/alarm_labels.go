package record

// Detection label classification rules for alarm and scene-wide events.

import (
	"slices"
	"strings"
)

// 标签判定表：定长数组而不是可变 slice，包级状态不会被 append 悄悄改写。
var (
	// nonAlarmSubstrings 是消防设备的反向关键词：它们是正常设备，不是告警。
	nonAlarmSubstrings = [...]string{"hydrant", "extinguisher"}
	// nonAlarmExactLabels 是正常佩戴安全帽的检测标签；只有违规（no_helmet）才告警。
	nonAlarmExactLabels = [...]string{"helmet", "safety_helmet", "wearing_helmet"}
	// alarmKeywords 是告警动作关键词。
	alarmKeywords = [...]string{
		"alarm",
		"no_helmet",
		"without_helmet",
		"smoke",
		"fire",
		"flame",
		"intrusion",
		"fall",
		"danger",
	}
	// sceneWideAlarmKeywords 是无目标裁剪框、只能出全幅图的场景级告警。
	sceneWideAlarmKeywords = [...]string{"smoke", "fire", "flame"}
)

func isNormalizedAlarmLabel(lowered string) bool {
	if matchesNonAlarmMarker(lowered) || slices.Contains(nonAlarmExactLabels[:], lowered) {
		return false
	}
	return slices.ContainsFunc(alarmKeywords[:], func(kw string) bool {
		return strings.Contains(lowered, kw)
	})
}

func isNormalizedSceneWideAlarm(lowered string) bool {
	if matchesNonAlarmMarker(lowered) {
		return false
	}
	return slices.ContainsFunc(sceneWideAlarmKeywords[:], func(kw string) bool {
		return strings.Contains(lowered, kw)
	})
}

func isAlarmLabel(label string) bool {
	return isNormalizedAlarmLabel(strings.ToLower(label))
}

func isSceneWideAlarm(label string) bool {
	return isNormalizedSceneWideAlarm(strings.ToLower(label))
}

// matchesNonAlarmMarker 报告已小写的标签是否命中「正常设备」反向关键词。
func matchesNonAlarmMarker(l string) bool {
	return slices.ContainsFunc(nonAlarmSubstrings[:], func(sub string) bool {
		return strings.Contains(l, sub)
	})
}
