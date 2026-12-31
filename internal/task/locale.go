package task

import "github.com/nikonikowuw/Zhulong/internal/platform/httputil"

func init() {
	httputil.RegisterMessages(map[string]map[string]string{
		"TASK_NOT_FOUND": {
			"en":      "Analysis task not found",
			"zh-Hans": "视频分析任务不存在",
			"zh-Hant": "視訊分析任務不存在",
		},
		"TASK_ALREADY_EXISTS": {
			"en":      "Analysis task for this camera and algorithm already exists",
			"zh-Hans": "该摄像头和算法的分析任务已存在",
			"zh-Hant": "該攝影機與演算法的分析任務已存在",
		},
		"TASK_CREATE_FAILED": {
			"en":      "Failed to create analysis task",
			"zh-Hans": "创建分析任务失败",
			"zh-Hant": "建立分析任務失敗",
		},
		"TASK_UPDATE_FAILED": {
			"en":      "Failed to update analysis task",
			"zh-Hans": "更新分析任务失败",
			"zh-Hant": "更新分析任務失敗",
		},
		"TASK_DELETE_FAILED": {
			"en":      "Failed to delete analysis task",
			"zh-Hans": "删除分析任务失败",
			"zh-Hant": "刪除分析任務失敗",
		},
		"TASK_SAVE_FAILED": {
			"en":      "Failed to save analysis task",
			"zh-Hans": "保存分析任务失败",
			"zh-Hant": "儲存分析任務失敗",
		},
		"DUPLICATE_ALGORITHM": {
			"en":      "Duplicate algorithm in analysis task",
			"zh-Hans": "分析任务中存在重复算法",
			"zh-Hant": "分析任務中存在重複演算法",
		},
		"TASK_ALGORITHM_REQUIRED": {
			"en":      "An analysis task must bind at least one algorithm; delete the task to clear the channel",
			"zh-Hans": "分析任务至少需要绑定一个算法，清空通道请直接删除该任务",
			"zh-Hant": "分析任務至少需要綁定一個演算法，清空通道請直接刪除該任務",
		},
		// INVALID_REQUEST 用于请求体绑定失败（400）、nil 更新载荷或扁平字段与多算法任务冲突（422）；
		// algorithm 包注册了同名 key，两处文案必须保持一致以免受 init 顺序影响。
		"INVALID_REQUEST": {
			"en":      "Invalid analysis task request payload",
			"zh-Hans": "分析任务请求内容无效",
			"zh-Hant": "分析任務請求內容無效",
		},
		"INVALID_TASK_CONFIG": {
			"en":      "Analysis task config does not match algorithm schema",
			"zh-Hans": "分析任务配置不符合算法参数规范",
			"zh-Hant": "分析任務設定不符合演算法參數規範",
		},
		"INVALID_CROP_CONFIG": {
			"en":      "Invalid crop region configuration",
			"zh-Hans": "无效的裁剪区域配置",
			"zh-Hant": "無效的裁剪區域設定",
		},
		"INVALID_REGION_CONFIG": {
			"en":      "Invalid region configuration",
			"zh-Hans": "无效的区域策略配置",
			"zh-Hant": "無效的區域策略設定",
		},
		"INVALID_SCHEDULE_CONFIG": {
			"en":      "Invalid time schedule configuration",
			"zh-Hans": "无效的时间计划配置",
			"zh-Hant": "無效的時間計劃設定",
		},
		"INVALID_CLIP_CONFIG": {
			"en":      "Invalid event clip recording configuration",
			"zh-Hans": "无效的事件录像配置",
			"zh-Hant": "無效的事件錄影設定",
		},
		"COMPUTE_BUDGET_EXCEEDED": {
			"en":      "Total compute budget (1,000 points) exceeded",
			"zh-Hans": "摄像头算法算力总配额超过 1000 点基准上限",
			"zh-Hant": "攝影機演算法算力總配額超過 1000 點基準上限",
		},
		// ALGORITHM_NOT_FOUND 与 algorithm 包共享同名 key（本包单测独立运行不加载 algorithm），
		// 三语文案必须与 internal/algo/catalog/locale.go 逐字一致，避免全局字典随 init 顺序漂移。
		"ALGORITHM_NOT_FOUND": {
			"en":      "Algorithm not found",
			"zh-Hans": "算法不存在",
			"zh-Hant": "演算法不存在",
		},
	})
}
